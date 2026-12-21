// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPreflightInitialRootPasswordConflict(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: example, namespace: doris}
spec:
  feSpec:
    image: doris:fe
    initialRootPasswordSecretProviderClass: root-init
    configMapInfo: {configMapName: fe-config}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: fe-config}
data:
  fe.conf: "initial_root_password = do-not-print"
`))
	if err != nil {
		t.Fatal(err)
	}
	api := testTemplateClient(t)
	api.manifests = m.configMaps("doris")
	components, _, err := buildComponents(context.Background(), api, m.object)
	if err != nil || len(components) != 1 || components[0].renderErr == nil {
		t.Fatalf("expected an FE render error, got %v", err)
	}
	var results report
	results.renderFailure(components[0].name, components[0].renderErr)
	if len(results) != 1 || results[0].Status != blocked || !strings.Contains(results[0].Message, "initial_root_password") ||
		strings.Contains(results[0].Message, "do-not-print") {
		t.Fatal("expected a blocking conflict without the configured value")
	}
}

func TestPreflightRenderIntegratedAndDisaggregatedInit(t *testing.T) {
	for _, tc := range []struct {
		name, yaml     string
		wantComponents int
	}{
		{"integrated", `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  name: integrated
  namespace: doris
spec:
  feSpec:
    image: doris:fe
  beSpec:
    image: doris:be
    skipDefaultSystemInit: true
    securityContext:
      runAsUser: 10001
      runAsGroup: 10001
      runAsNonRoot: true
    persistentVolumes:
    - name: data
      mountPath: /opt/apache-doris/be/storage
      persistentVolumeClaimSpec:
        storageClassName: test
`, 2},
		{"disaggregated", `apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata:
  name: disaggregated
  namespace: doris
spec:
  metaService:
    image: doris:ms
    fdb:
      address: desc:id@127.0.0.1:4500
  feSpec:
    image: doris:fe
  computeGroups:
  - uniqueId: compute-1
    image: doris:be
    skipDefaultSystemInit: true
    securityContext:
      runAsUser: 10001
      runAsGroup: 10001
      runAsNonRoot: true
    persistentVolumes:
    - persistentVolumeClaimSpec:
        storageClassName: test
`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := decodeManifest(strings.NewReader(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
			if err != nil {
				t.Fatal(err)
			}
			if len(components) != tc.wantComponents {
				t.Fatalf("got %d components", len(components))
			}
			be := components[len(components)-1]
			if be.renderErr != nil {
				t.Fatal(be.renderErr)
			}
			if !be.systemInit.LegacySkip || len(be.claims) == 0 {
				t.Fatal("lost configured skip or persistent volume")
			}
			withoutInit := be.admissionPod()
			if nodeInit(withoutInit.Spec) != nil || *withoutInit.Spec.SecurityContext.RunAsUser != 10001 {
				t.Fatal("manual mode changed the main identity or left the default init")
			}
			env := withoutInit.Spec.Containers[0].Env
			if !slices.Contains(env, corev1.EnvVar{Name: "SKIP_CHECK_ULIMIT", Value: "true"}) {
				t.Fatal("manual mode lost the startup-check opt-out")
			}

			probe := be.probePod(nodeProbe)
			if len(probe.Spec.Volumes)+len(probe.Spec.Containers[0].VolumeMounts)+len(probe.Spec.InitContainers) != 0 ||
				!ptr.Deref(probe.Spec.SecurityContext.RunAsNonRoot, false) ||
				ptr.Deref(probe.Spec.AutomountServiceAccountToken, true) {
				t.Fatalf("probe inherited unnecessary cluster access: %+v", probe.Spec)
			}
			for _, mode := range []string{resource.SystemInitOperator, resource.SystemInitNodePrepared} {
				input := strings.Replace(tc.yaml, "skipDefaultSystemInit: true", "systemInitMode: "+mode, 1)
				m, err := decodeManifest(strings.NewReader(input))
				if err != nil {
					t.Fatal(err)
				}
				components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
				if err != nil {
					t.Fatal(err)
				}
				be := components[len(components)-1]
				if be.renderErr != nil {
					t.Fatal(be.renderErr)
				}
				spec := be.admissionPod().Spec
				if be.systemInit.Mode != mode || be.systemInit.LegacySkip {
					t.Fatalf("unexpected system init policy: %+v", be.systemInit)
				}
				for _, env := range spec.Containers[0].Env {
					if env.Name == "SKIP_CHECK_ULIMIT" {
						t.Fatal("explicit system init mode disabled startup checks")
					}
				}
				if mode == resource.SystemInitNodePrepared {
					if nodeInit(spec) != nil {
						t.Fatal("NodePrepared injected an init container")
					}
					continue
				}
				init := nodeInit(spec)
				if init == nil || init.Name != resource.DefaultSystemInitContainerName || init.Image != "doris:be" ||
					ptr.Deref(init.SecurityContext.RunAsUser, int64(-1)) != 0 ||
					ptr.Deref(init.SecurityContext.RunAsGroup, int64(-1)) != 0 ||
					!ptr.Deref(init.SecurityContext.Privileged, false) {
					t.Fatalf("unexpected init configuration: %+v", init)
				}
			}
		})
	}
}

func testTemplateClient(t *testing.T) *templateClient {
	t.Helper()
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	return &templateClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
}

func nodeInit(spec corev1.PodSpec) *corev1.Container {
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == resource.DefaultSystemInitContainerName {
			return &spec.InitContainers[i]
		}
	}
	return nil
}

func TestPreflightBENofile(t *testing.T) {
	for _, tc := range []struct {
		limit string
		ok    bool
	}{{"59999", false}, {"60000", true}, {"1048576", true}, {"unlimited", false}} {
		t.Run(tc.limit, func(t *testing.T) {
			var results report
			spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "be", Image: "apache/doris:be-4.1.5"}}}
			c := component{template: corev1.PodTemplateSpec{Spec: spec}}
			settings := nodeSettings{uid: 10001, gid: 0, mapCount: resource.MinBEMapCount, nofile: tc.limit}
			results.checkBENodeSettings(c, "be node", settings, false, "admin")
			want := blocked
			if tc.ok {
				want = passed
			}
			if len(results) != 1 || results[0].Status != want || !strings.Contains(results[0].Message, "nofile="+tc.limit) {
				t.Fatalf("unexpected result: %+v", results)
			}
		})
	}
}

// skipDefaultSystemInit sets SKIP_CHECK_ULIMIT=true, and the BE then starts
// without checking the node, so a node below the requirements is advice.
func TestPreflightNodeSettingsWithSkippedStartupChecks(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe, securityContext: {runAsUser: 10001, runAsGroup: 10001}}
  beSpec:
    image: apache/doris:be-4.1.5
    skipDefaultSystemInit: true
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
`))
	if err != nil {
		t.Fatal(err)
	}
	components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
	if err != nil {
		t.Fatal(err)
	}
	skipped := components[1]
	if skipped.renderErr != nil || skipped.startupChecks != "skipped" || nodeInit(skipped.template.Spec) != nil {
		t.Fatalf("skipDefaultSystemInit did not render a BE without startup checks: %+v", skipped)
	}
	enabled := skipped
	enabled.startupChecks = "enabled"
	prepared := nodeSettings{uid: 10001, gid: 10001, mapCount: resource.MinBEMapCount, nofile: "1048576"}
	for _, tc := range []struct {
		name      string
		c         component
		automatic bool
		change    func(*nodeSettings)
		want      string
		message   string
	}{
		{"low map count", skipped, false, func(s *nodeSettings) { s.mapCount-- }, advice,
			"BE startup checks are skipped, so the BE starts with vm.max_map_count=1999999 (below 2000000); it can fail or slow down under load until the administrator prepares the node"},
		{"swap", skipped, false, func(s *nodeSettings) { s.swap = true }, advice, "starts with active swap;"},
		{"low nofile", skipped, false, func(s *nodeSettings) { s.nofile = "1024" }, advice, "starts with BE soft nofile=1024 (below 60000);"},
		{"all three", skipped, false, func(s *nodeSettings) { s.mapCount, s.swap, s.nofile = 65530, true, "1024" }, advice,
			"starts with vm.max_map_count=65530 (below 2000000), active swap, BE soft nofile=1024 (below 60000);"},
		{"unlimited nofile", skipped, false, func(s *nodeSettings) { s.nofile = "unlimited" }, passed, "nofile=unlimited"},
		{"prepared node", skipped, false, func(*nodeSettings) {}, passed, "swap=off"},
		{"other identity", skipped, false, func(s *nodeSettings) { s.mapCount--; s.uid = 0 }, blocked, "the image ran as 0:10001, expected 10001:10001"},
		{"default-init and swap", skipped, true, func(s *nodeSettings) { s.swap = true }, pending, "verify default-init can disable it"},
		{"default-init and map count", skipped, true, func(s *nodeSettings) { s.mapCount = 65530 }, advice, "root default-init needs to raise it"},
		{"default-init and nofile", skipped, true, func(s *nodeSettings) { s.mapCount, s.nofile = 65530, "1024" }, advice, "starts with BE soft nofile=1024 (below 60000);"},
		{"startup checks enabled", enabled, false, func(s *nodeSettings) { s.mapCount-- }, blocked, "vm.max_map_count=1999999, swap active=false; ask"},
		{"startup checks enabled and nofile", enabled, false, func(s *nodeSettings) { s.nofile = "unlimited" }, blocked, "BE soft nofile=unlimited; ask"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := prepared
			tc.change(&settings)
			var results report
			results.checkBENodeSettings(tc.c, "be node", settings, tc.automatic, "the administrator")
			if len(results) != 1 || results[0].Status != tc.want || !strings.Contains(results[0].Message, tc.message) {
				t.Fatalf("got %+v, want %s containing %q", results, tc.want, tc.message)
			}
		})
	}
}

func TestPreflightRecognizesReleasedOperatorTag(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "doris-operator", Namespace: "test"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "operator", Image: "registry.example:5000/apache/doris:operator-26.0.1"},
			}},
		}},
	}
	var results report
	api := fake.NewClientBuilder().WithObjects(deployment).Build()
	if !checkOperator(context.Background(), api, "test", &results) {
		t.Fatalf("release tag was not identified: %+v", results)
	}
}

func TestPreflightNodeSettingsAndAffinity(t *testing.T) {
	settings, err := parseNodeSettings("10001\n10001\n2000000\nunlimited\n0\nv2-cpu\n")
	if err != nil || settings.swap || settings.nofile != "unlimited" || settings.mapCount != resource.MinBEMapCount || settings.cgroup != "v2-cpu" {
		t.Fatalf("unexpected parse result %+v, %v", settings, err)
	}
	for _, output := range []string{"10001 10001 2000000 60000 0", "10001 10001 2000000 bad 0 v2", "10001 10001 2000000 60000 bad v2", "10001 10001 2000000 60000 0 hybrid"} {
		if _, err := parseNodeSettings(output); err == nil {
			t.Fatalf("accepted incomplete node evidence %q", output)
		}
	}
	spec := corev1.PodSpec{NodeSelector: map[string]string{"pool": "be"}}
	pinNode(&spec, "worker")
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"pool": "be"}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	if !eligibleNode(spec, node) {
		t.Fatal("eligible node did not match")
	}
	node.Name = "other"
	if eligibleNode(spec, node) {
		t.Fatal("node outside required affinity matched")
	}
}

func TestPreflightJSONAndUnknownResults(t *testing.T) {
	var results report
	results.add(pending, "node", "missing API access")
	var output bytes.Buffer
	if err := results.write(&output, "json", true); err == nil || !strings.Contains(output.String(), `"status":"PENDING"`) {
		t.Fatalf("strict preflight did not report unverified node: %s, %v", output.String(), err)
	}
	if endpoint, err := normalizedEndpoint("https://example.net/my/path"); err != nil || endpoint != "example.net:443" {
		t.Fatalf("unexpected storage endpoint: %s, %v", endpoint, err)
	}
}

func TestPreflightHelperNodeCgroup(t *testing.T) {
	node := corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
		OperatingSystem: "linux", ContainerRuntimeVersion: "containerd://1.7.24", KubeletVersion: "v1.30.4"}}}
	for cgroup, want := range map[string]string{"v1": blocked, "v2": blocked, "v2-cpu": pending, "": pending} {
		var results report
		results.checkHelperNode("node helper", node, cgroup)
		if len(results) != 1 || results[0].Status != want {
			t.Fatalf("cgroup %q: %+v", cgroup, results)
		}
	}
}

func TestPreflightReportsWorkloadGroupHelperForNonRootCN(t *testing.T) {
	ctx := context.Background()
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec:
    image: example/fe
    securityContext: {runAsUser: 0, runAsGroup: 0}
  cnSpec:
    image: example/be:nonroot
    replicas: 1
    enableWorkloadGroup: true
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
`))
	if err != nil {
		t.Fatal(err)
	}
	api := testTemplateClient(t)
	components, _, err := buildComponents(ctx, api, m.object)
	if err != nil {
		t.Fatal(err)
	}
	cn := components[len(components)-1]
	if cn.renderErr != nil {
		t.Fatal(cn.renderErr)
	}
	main := cn.template.Spec.Containers[0]
	if !hasHelper(cn.template.Spec) || ptr.Deref(main.SecurityContext.Privileged, false) ||
		!slices.Contains(main.Env, corev1.EnvVar{Name: resource.ENABLE_WORKLOAD_GROUP, Value: "false"}) {
		t.Fatalf("non-root CN Workload Group did not use the helper: %+v", cn.template.Spec)
	}
	var results report
	results.checkComponent(ctx, probeRunner{api: api}, cn, false, false, false, "the administrator")
	var helper, nodes bool
	for _, result := range results {
		helper = helper || result.Status == advice && result.Check == "spec.cnSpec Workload Group" && strings.Contains(result.Message, "cgroup v2")
		nodes = nodes || result.Status == pending && result.Check == "spec.cnSpec BE nodes" && strings.Contains(result.Message, "cgroup v2 and the CPU controller")
	}
	if !helper || !nodes {
		t.Fatalf("missing helper requirements: %+v", results)
	}
}

func TestPreflightAdvisesWhenSystemInitializationRunsAsNonRoot(t *testing.T) {
	ctx := context.Background()
	for _, uid := range []string{"0", "10001"} {
		m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec:
    image: example/fe
    securityContext: {runAsUser: ` + uid + `, runAsGroup: ` + uid + `}
    systemInitialization: {command: ["/sbin/sysctl", "-w", "net.core.somaxconn=1024"]}
  beSpec:
    image: example/be
    securityContext: {runAsUser: ` + uid + `, runAsGroup: ` + uid + `}
    systemInitialization: {command: ["/sbin/sysctl", "-w", "vm.max_map_count=2000000"]}
`))
		if err != nil {
			t.Fatal(err)
		}
		api := testTemplateClient(t)
		components, _, err := buildComponents(ctx, api, m.object)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, c := range components {
			if c.renderErr != nil {
				t.Fatal(c.renderErr)
			}
			var results report
			results.checkComponent(ctx, probeRunner{api: api}, c, false, true, false, "the administrator")
			for _, result := range results {
				if strings.HasSuffix(result.Check, " systemInitialization") {
					got[result.Check] = result.Status + ": " + result.Message
				}
			}
		}
		want := map[string]string{}
		if uid != "0" {
			want = map[string]string{
				"spec.feSpec systemInitialization": advice + ": the custom init container runs as non-root UID 10001, so commands that need root, such as sysctl, fail or are ignored; prepare the node settings in advance instead",
				"spec.beSpec systemInitialization": advice + ": the custom init container runs as non-root UID 10001, so commands that need root, such as sysctl, fail or are ignored; use systemInitMode for vm.max_map_count and swap, and prepare other node settings in advance",
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uid %s: got %q, want %q", uid, got, want)
		}
	}
}

func TestPreflightBEShutdownSettings(t *testing.T) {
	ctx := context.Background()
	for _, manifest := range []string{
		`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe}
  beSpec:
    image: example/be
    configMapInfo: {configMapName: shutdown}
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
  cnSpec:
    image: example/be
    configMapInfo: {configMapName: shutdown}
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
`,
		`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: demo, namespace: test}
spec:
  metaService: {image: example/ms, fdb: {address: "desc:id@127.0.0.1:4500"}}
  feSpec: {image: example/fe}
  computeGroups:
  - uniqueId: cg1
    image: example/be
    configMaps: [{name: shutdown, mountPath: /etc/doris}]
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
`,
	} {
		m, err := decodeManifest(strings.NewReader(manifest))
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			conf   string
			want   int64
			badKey string
		}{
			{"", 200, ""},
			{"grace_shutdown_wait_seconds=0\ngrace_shutdown_post_delay_seconds=180   \n", 230, ""},
			{"grace_shutdown_wait_seconds=2147483648", 0, resource.GRACE_SHUTDOWN_WAIT_SECONDS},
			{"grace_shutdown_post_delay_seconds=-1", 0, resource.GRACE_SHUTDOWN_POST_DELAY_SECONDS},
		} {
			api := testTemplateClient(t)
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "shutdown", Namespace: "test"}, Data: map[string]string{"be.conf": tc.conf}}
			if err := api.Client.Create(ctx, cm); err != nil {
				t.Fatal(err)
			}
			components, _, err := buildComponents(ctx, api, m.object)
			if err != nil {
				t.Fatal(err)
			}
			if len(components) != 3 {
				t.Fatalf("expected three components, got %d", len(components))
			}
			backends := components[1:] // BE and CN follow the FE.
			if m.object.GetKind() == "DorisDisaggregatedCluster" {
				backends = components[2:] // The compute group follows the MS and FE.
			}
			for _, c := range backends {
				if tc.badKey == "" {
					if got := ptr.Deref(c.template.Spec.TerminationGracePeriodSeconds, -1); c.renderErr != nil || got != tc.want {
						t.Errorf("%s: expected %d seconds, got %d, %v", c.name, tc.want, got, c.renderErr)
					}
					continue
				}
				if e, ok := condition.From(c.renderErr); !ok || e.Reason != condition.ReasonInvalidConfiguration || c.statefulSet != nil {
					t.Fatalf("%s: expected to reject %s, got %v", c.name, tc.badKey, c.renderErr)
				}
				var results report
				results.renderFailure(c.name, c.renderErr)
				if len(results) != 1 || results[0].Status != blocked || !strings.Contains(results[0].Message, tc.badKey) {
					t.Fatalf("%s: expected BLOCKED naming %s, got %+v", c.name, tc.badKey, results)
				}
			}
		}
	}
}

func TestManagementCSIConsumers(t *testing.T) {
	for _, tc := range []struct {
		name, manifest string
		count          int
	}{
		{"integrated", `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: warehouse, namespace: analytics}
spec:
  authSecretProviderClass: node-login
  feSpec:
    image: doris:fe
    securityContext: &user {runAsUser: 10001, runAsGroup: 10001}
    initialRootPasswordSecretProviderClass: root-init
    initContainers: [{name: custom, image: custom:test}]
  beSpec:
    image: doris:be
    enableWorkloadGroup: true
    securityContext: *user
  cnSpec: {image: doris:cn, securityContext: *user}
  brokerSpec: {image: doris:broker, securityContext: *user}
`, 4},
		{"disaggregated", `apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: warehouse, namespace: analytics}
spec:
  authSecretProviderClass: node-login
  metaService:
    image: doris:ms
    securityContext: &user {runAsUser: 10001, runAsGroup: 10001}
    fdb: {address: "desc:id@127.0.0.1:4500"}
  feSpec: {image: doris:fe, securityContext: *user}
  computeGroups:
  - {uniqueId: group-a, image: doris:be, securityContext: *user}
  - {uniqueId: group-b, image: doris:be, securityContext: *user}
`, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := decodeManifest(strings.NewReader(tc.manifest))
			if err != nil {
				t.Fatal(err)
			}
			components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
			if err != nil || len(components) != tc.count {
				t.Fatalf("rendered %d components: %v", len(components), err)
			}
			for _, c := range components {
				if c.renderErr != nil {
					t.Fatalf("%s: %v", c.name, c.renderErr)
				}
				pod := c.admissionPod().Spec
				main := pod.Containers[0]
				vol := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == "basic-auth" })
				if c.name == "spec.metaService" {
					if vol != -1 {
						t.Fatal("MetaService must not receive node credentials")
					}
					continue
				}
				if vol < 0 {
					t.Fatalf("%s: missing management credentials", c.name)
				}
				csi := pod.Volumes[vol].CSI
				if csi == nil || csi.Driver != "secrets-store.csi.k8s.io" || !ptr.Deref(csi.ReadOnly, false) ||
					csi.VolumeAttributes["secretProviderClass"] != "node-login" ||
					!slices.Contains(main.VolumeMounts, corev1.VolumeMount{Name: "basic-auth", MountPath: "/etc/basic_auth", ReadOnly: true}) {
					t.Fatalf("%s: missing read-only node mount", c.name)
				}
				if !slices.Contains(main.Command, "check-management-credentials") ||
					!strings.Contains(strings.Join(slices.Concat(main.Command, main.Args), " "), "_entrypoint.sh $(ENV_FE_ADDR)") {
					t.Fatalf("%s: missing check or lost entrypoint", c.name)
				}
				for _, env := range main.Env {
					if env.Name == "USER" || env.Name == "PASSWD" {
						t.Fatalf("%s: competing login environment", c.name)
					}
				}
				for _, container := range slices.Concat(pod.InitContainers, pod.Containers[1:]) {
					for _, mount := range container.VolumeMounts {
						if mount.Name == "basic-auth" {
							t.Fatalf("%s: leaked login to %s", c.name, container.Name)
						}
					}
				}
				if len(c.probePod("true").Spec.Volumes) != 0 {
					t.Fatalf("%s: probe inherited credentials", c.name)
				}
			}
			conflict, err := decodeManifest(strings.NewReader(strings.Replace(tc.manifest, "spec:", "spec:\n  authSecret: existing", 1)))
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = buildComponents(context.Background(), testTemplateClient(t), conflict.object)
			if err == nil || !strings.Contains(err.Error(), "authSecretProviderClass") {
				t.Fatalf("expected conflicting management sources to stop preflight, got %v", err)
			}
		})
	}
}

func TestPreflightServiceNameConflict(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: demo, namespace: doris}
spec:
  computeGroups:
  - uniqueId: cg1
  - uniqueId: cg1_external`))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = buildComponents(context.Background(), testTemplateClient(t), m.object)
	if err == nil {
		t.Fatal("accepted ambiguous Service")
	}
	var results report
	results.renderFailure("cluster configuration", err)
	if len(results) != 1 || !strings.Contains(results[0].Message, "demo-cg1-external") {
		t.Fatalf("missing Service name: %+v", results)
	}
}

func TestPreflightSharedVolumeSelection(t *testing.T) {
	const manifest = `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: example, namespace: doris}
spec:
  feSpec: {image: "doris:fe"}
  brokerSpec: {image: "doris:broker"}
  sharedPersistentVolumeClaims:
    - persistentVolumeClaimName: drivers
      mountPath: /etc/doris
      supportComponents: `
	for _, tc := range []struct {
		roles string
		n     int
	}{{"[fe]", 1}, {"[]", 2}} {
		m, err := decodeManifest(strings.NewReader(manifest + tc.roles))
		if err != nil {
			t.Fatal(err)
		}
		parts, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
		if err != nil || len(parts) != tc.n {
			t.Fatalf("%s: got %d components, err=%v", tc.roles, len(parts), err)
		}
		for _, part := range parts {
			classified, ok := condition.From(part.renderErr)
			if !ok || classified.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(classified.Error(), "drivers") {
				t.Fatalf("%s: got %v", part.name, part.renderErr)
			}
		}
	}
}
