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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// startAPIServer starts a test API server with the Doris CRDs of this
// repository. edit can change a CRD before the server installs it.
func startAPIServer(t *testing.T, edit func(file string, crd map[string]interface{})) (client.Client, *rest.Config) {
	t.Helper()
	dir := t.TempDir()
	for _, file := range []string{"doris.selectdb.com_dorisclusters.yaml", "disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml"} {
		raw, err := os.Open(filepath.Join("..", "..", "..", "..", "config", "crd", "bases", file))
		if err != nil {
			t.Fatal(err)
		}
		crd := map[string]interface{}{}
		err = yaml.NewYAMLOrJSONDecoder(raw, 4096).Decode(&crd)
		raw.Close()
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(file, crd)
		}
		data, err := json.Marshal(crd)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strings.TrimSuffix(file, ".yaml")+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{dir}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return api, cfg
}

func createNamespace(t *testing.T, api client.Client, name string, labels map[string]string) {
	t.Helper()
	if err := api.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
		t.Fatal(err)
	}
}

// A new Operator can run with the CRDs of an earlier release, because Helm
// does not upgrade CRDs. The dry-run then rejects the fields that the
// installed CRD does not declare instead of dropping them.
func TestDryRunRejectsFieldsThatTheInstalledCRDDoesNotDeclare(t *testing.T) {
	api, _ := startAPIServer(t, func(file string, crd map[string]interface{}) {
		if file != "doris.selectdb.com_dorisclusters.yaml" {
			return
		}
		versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
		for _, version := range versions {
			unstructured.RemoveNestedField(version.(map[string]interface{}),
				"schema", "openAPIV3Schema", "properties", "spec", "properties", "beSpec", "properties", "systemInitMode")
		}
		if err := unstructured.SetNestedSlice(crd, versions, "spec", "versions"); err != nil {
			t.Fatal(err)
		}
	})
	createNamespace(t, api, "test", nil)
	ctx := context.Background()
	const cluster = `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe, replicas: 1}
  beSpec: {image: example/be, replicas: 1, systemInitMode: NodePrepared}
`
	for _, existing := range []bool{false, true} {
		if existing {
			old, err := decodeManifest(strings.NewReader(strings.Replace(cluster, ", systemInitMode: NodePrepared", "", 1)))
			if err != nil {
				t.Fatal(err)
			}
			if err := api.Create(ctx, old.object); err != nil {
				t.Fatal(err)
			}
		}
		m, err := decodeManifest(strings.NewReader(cluster))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = dryRunCluster(ctx, api, m.object)
		var results report
		if err != nil {
			results.manifestRejected(m.object.GetKind(), err)
		}
		want := "the installed DorisCluster CRD does not declare spec.beSpec.systemInitMode; correct the field names, or upgrade the Doris CRDs to the Operator's release first (Helm does not upgrade CRDs)"
		if len(results) != 1 || results[0].Status != blocked || results[0].Message != want {
			t.Fatalf("existing=%v: %+v (%v)", existing, results, err)
		}
	}
	// Without strict validation the API server accepts the manifest and
	// drops the field.
	m, err := decodeManifest(strings.NewReader(strings.Replace(cluster, "name: demo", "name: other", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Create(ctx, m.object, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedString(m.object.Object, "spec", "beSpec", "systemInitMode"); found {
		t.Fatal("the test CRD declares systemInitMode")
	}
}

// The API server's own messages for Pod Security, ResourceQuota and RBAC
// rejections, and the identity probes of the Operator's code.
func TestPreflightNamesWhyTheAPIServerForbidsARequest(t *testing.T) {
	api, cfg := startAPIServer(t, nil)
	ctx := context.Background()
	createNamespace(t, api, "restricted", map[string]string{"pod-security.kubernetes.io/enforce": "restricted"})
	createNamespace(t, api, "quota", nil)
	createNamespace(t, api, "limits", nil)
	for namespace, hard := range map[string]corev1.ResourceList{
		"quota":  {corev1.ResourceRequestsCPU: resource.MustParse("1")},
		"limits": {corev1.ResourceLimitsMemory: resource.MustParse("1Gi")},
	} {
		quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: namespace}, Spec: corev1.ResourceQuotaSpec{Hard: hard}}
		if err := api.Create(ctx, quota); err != nil {
			t.Fatal(err)
		}
		// No quota controller runs: record the usage that admission reads.
		quota.Status = corev1.ResourceQuotaStatus{Hard: hard, Used: corev1.ResourceList{}}
		for name := range hard {
			quota.Status.Used[name] = resource.MustParse("0")
		}
		if err := api.Status().Update(ctx, quota); err != nil {
			t.Fatal(err)
		}
	}
	// The shape of the Operator's image identity probe.
	probe := func(namespace string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: namespace}, Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{Name: "identity", Image: "example/fe", SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}}}}}}
	}
	user := rest.CopyConfig(cfg)
	user.Impersonate = rest.ImpersonationConfig{UserName: "preflight-user"}
	unprivileged, err := client.New(user, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		api       client.Client
		namespace string
		want      string
	}{
		{api, "restricted", `Forbidden: violates Pod Security "restricted:latest": runAsNonRoot != true`},
		{api, "quota", "Forbidden: exceeded ResourceQuota compute: requests.cpu"},
		{api, "limits", "Forbidden: ResourceQuota compute requires limits.memory"},
		{unprivileged, "quota", "Forbidden: the CLI user cannot create pods"},
	} {
		err := tc.api.Create(ctx, probe(tc.namespace))
		if got := apiReason(err); got != tc.want {
			t.Errorf("%s: apiReason = %q, want %q (%v)", tc.namespace, got, tc.want, err)
		}
	}

	// render previews a manifest with live probes, as --probe does.
	render := func(manifest string) (report, []component) {
		t.Helper()
		m, err := decodeManifest(strings.NewReader(manifest))
		if err != nil {
			t.Fatal(err)
		}
		var results report
		if _, _, err := dryRunCluster(ctx, api, m.object); err != nil {
			t.Fatal(err)
		}
		preview := &templateClient{Client: api, probes: probeRunner{api: api, timeout: 10 * time.Second}, live: true}
		components, _, err := buildComponents(ctx, preview, m.object)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range components {
			if c.renderErr != nil {
				results.renderFailure(c.name+" template preparation", c.renderErr)
			}
		}
		return results, components
	}
	// A new cluster without an explicit identity: Pod Security rejects the
	// identity probe of the image.
	results, _ := render("apiVersion: doris.selectdb.com/v1\nkind: DorisCluster\nmetadata: {name: fresh, namespace: restricted}\nspec:\n  feSpec: {image: example/fe, replicas: 1}\n")
	want := `the image identity probe violates Pod Security "restricted:latest" (runAsNonRoot != true), and so does the Operator's probe; ` +
		"for a non-root image, set Pod-level runAsNonRoot: true or declare runAsUser and runAsGroup; a root image cannot run where Pod Security enforces restricted"
	if len(results) != 1 || results[0].Status != blocked || results[0].Message != want {
		t.Errorf("new cluster: %+v", results)
	}

	// An existing FE that ran its image's root user moves to a non-root
	// image: Pod Security rejects the identity probe of the previous image.
	live := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "restricted"},
		Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Image: "example/fe", Replicas: ptr.To(int32(1))}}}}
	if err := api.Create(ctx, live); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": "demo-fe"}
	old := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: v1.GenerateComponentStatefulSetName(live, v1.Component_FE), Namespace: "restricted",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: v1.GroupVersion.String(), Kind: "DorisCluster", Name: live.Name, UID: live.UID, Controller: ptr.To(true)}}},
		Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, ServiceName: "demo-fe", Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "example/fe@sha256:" + strings.Repeat("a", 64)}}}}}}
	if err := api.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	ran := probe("restricted")
	ran.Name, ran.Labels = old.Name+"-0", labels
	ran.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(old, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	ran.Spec.Containers[0].Name, ran.Spec.Containers[0].SecurityContext.RunAsNonRoot = "fe", ptr.To(true)
	if err := api.Create(ctx, ran); err != nil {
		t.Fatal(err)
	}
	ran.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "fe", Image: "example/fe", ImageID: old.Spec.Template.Spec.Containers[0].Image}}
	if err := api.Status().Update(ctx, ran); err != nil {
		t.Fatal(err)
	}
	results, _ = render(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: restricted}
spec:
  feSpec:
    image: example/fe:nonroot
    replicas: 1
    securityContext: {runAsUser: 10001, runAsGroup: 10001, runAsNonRoot: true}
`)
	want = `the identity probe of the previous image violates Pod Security "restricted:latest" (runAsNonRoot != true), and so does the Operator's probe; ` +
		"declare the previous identity as volumePermissionMigration.source with mode VerifyOnly, or use a less strict Pod Security level"
	if len(results) != 1 || results[0].Status != blocked || results[0].Message != want {
		t.Errorf("previous image: %+v", results)
	}

	// A new cluster whose representative Pod exceeds the quota.
	results, components := render(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: sized, namespace: quota}
spec:
  feSpec:
    image: example/fe
    replicas: 1
    requests: {cpu: "2"}
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
`)
	if len(results) != 0 {
		t.Fatalf("explicit identity needs no probe: %+v", results)
	}
	results.checkComponent(ctx, probeRunner{api: api}, components[0], false, true, false, "the administrator")
	want = "API dry-run using the CLI identity failed (Forbidden: exceeded ResourceQuota compute: requests.cpu)"
	if len(results) == 0 || results[0].Status != blocked || results[0].Message != want {
		t.Errorf("quota: %+v", results)
	}

	// A policy that rejects Pods without an owner, as some clusters have:
	// every probe Pod is such a Pod.
	createNamespace(t, api, "owned", map[string]string{"pods": "owned"})
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "deny-bare-pods"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}}}}}},
			Validations: []admissionregistrationv1.Validation{{Expression: "has(object.metadata.ownerReferences)", Message: "secret-ish policy text"}},
		}}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "deny-bare-pods"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: policy.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchResources:    &admissionregistrationv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pods": "owned"}}}}}
	// ValidatingAdmissionPolicy is GA in Kubernetes 1.30; the unit tests
	// cover the message on older API servers.
	if err := api.Create(ctx, policy); meta.IsNoMatchError(err) {
		t.Logf("skipping the policy case: %v", err)
	} else if err != nil {
		t.Fatal(err)
	} else {
		if err := api.Create(ctx, binding); err != nil {
			t.Fatal(err)
		}
		// The API server loads a new policy within a few seconds.
		var denied error
		for deadline := time.Now().Add(30 * time.Second); denied == nil && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			pod := probe("owned")
			pod.GenerateName, pod.Name = "probe-", ""
			denied = api.Create(ctx, pod)
		}
		if got := apiReason(denied); got != `Invalid: denied by ValidatingAdmissionPolicy "deny-bare-pods"` {
			t.Errorf("policy: apiReason = %q (%v)", got, denied)
		}
		// The probes of a run are owned by its ConfigMap.
		owner := &probeOwner{api: api, namespace: "owned"}
		probes := probeRunner{api: api, timeout: 10 * time.Second, owner: owner}
		pod := probe("owned")
		if err := probes.create(ctx, pod, time.Now().Add(time.Minute)); err != nil {
			t.Errorf("policy: the policy rejected an owned probe: %v", err)
		} else if err := probes.cleanup(ctx, pod); err != nil {
			t.Error(err)
		}
		var removed report
		if removed.removeProbeOwner(ctx, owner); len(removed) != 0 {
			t.Errorf("policy: %+v", removed)
		}
		// The representative Pod names the controller of the real Pods.
		results, components := render(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: owned, namespace: owned}
spec:
  feSpec: {image: example/fe, replicas: 1, securityContext: {runAsUser: 10001, runAsGroup: 10001}}
`)
		results.checkComponent(ctx, probeRunner{api: api}, components[0], false, true, false, "the administrator")
		if results[0].Check != "spec.feSpec Pod admission" || results[0].Status != passed {
			t.Errorf("policy: the policy rejected the representative Pod: %+v", results[0])
		}
	}
}
