// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// readTakeover returns a cluster that an earlier release left behind and a
// client that reads its other objects. pkg/controller/takeover_test.go
// describes the files.
func readTakeover(t *testing.T, file string) (*unstructured.Unstructured, *templateClient) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	namespace := strings.TrimSuffix(filepath.Base(file), ".json")
	decoder := serializer.NewCodecFactory(scheme).UniversalDeserializer()
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, len(raw)+1)
	var cluster *unstructured.Unstructured
	var objects []client.Object
	for lines.Scan() {
		decoded, kind, err := decoder.Decode(lines.Bytes(), nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if strings.HasSuffix(kind.Kind, "Cluster") {
			cluster = &unstructured.Unstructured{}
			if err := json.Unmarshal(lines.Bytes(), cluster); err != nil {
				t.Fatal(err)
			}
			cluster.SetNamespace(namespace)
			cluster.SetUID("cluster")
			continue
		}
		obj := decoded.(client.Object)
		obj.SetNamespace(namespace)
		if st, ok := obj.(*appsv1.StatefulSet); ok {
			st.UID = "live-" + st.UID
			for i := range st.OwnerReferences {
				st.OwnerReferences[i].UID = "cluster"
			}
		}
		objects = append(objects, obj)
	}
	return cluster, &templateClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
}

// The Operator keeps the Pod templates of these clusters, except for settings
// that were removed from the cluster. The pre-check must not block them, whether
// the Operator is already upgraded or not, and names what the next image change
// brings.
func TestPreflightAcceptsClustersOfEarlierReleases(t *testing.T) {
	want := map[string][]string{
		"dcr-colocated.json":  nil,
		"dcr-copies.json":     nil,
		"dcr-default.json":    nil,
		"dcr-diskless.json":   nil,
		"dcr-dropped.json":    nil,
		"dcr-elsewhere.json":  nil,
		"dcr-disks.json":      nil,
		"dcr-held.json":       nil,
		"dcr-ownerless.json":  nil,
		"ddc-diskless.json":   nil,
		"ddc-disks.json":      nil,
		"ddc-ownerless.json":  nil,
		"dcr-init.json":       {"d-fe still runs its systemInitialization command", "d-cn still runs its systemInitialization command"},
		"dcr-nonroot.json":    {"d-be keeps the template"},
		"dcr-paused.json":     {"d-fe keeps an update that was halted", "d-be keeps an update that was halted", "d-cn keeps an update that was halted"},
		"dcr-grace.json":      nil,
		"dcr-removed.json":    nil,
		"dcr-restart.json":    nil,
		"dcr-shared.json":     nil,
		"dcr-slashes.json":    nil,
		"dcr-tls.json":        nil,
		"dcr-unreadable.json": nil,
		"ddc.json":            {"d-ms still runs its systemInitialization command", "d-limit keeps the template"},
		"ddc-grace.json":      {"d-variable finds no number for grace_shutdown_wait_seconds in be.conf"},
		"ddc-paused.json":     {"d-ms keeps an update that was halted", "d-fe keeps an update that was halted", "d-cg1 keeps an update that was halted"},
		"ddc-removed.json":    nil,
		"ddc-unreadable.json": {"d-template keeps its volumes at /opt/apache-doris/be/log, /opt/apache-doris/be/file_cache"},
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1", "*.json"))
	if err != nil || len(files) != len(want) {
		t.Fatalf("found %q, %v", files, err)
	}
	ctx := context.Background()
	for _, file := range files {
		switch filepath.Base(file) {
		case "dcr-dropped.json":
			continue // Preflight needs a feSpec.
		case "dcr-held.json":
			continue // TestPreflightReportsMisplacedVolumes checks it.
		}
		for _, oldOperator := range []bool{true, false} {
			cluster, api := readTakeover(t, file)
			components, _, err := buildComponents(ctx, api, cluster)
			if err != nil {
				t.Fatal(err)
			}
			var results report
			for _, c := range components {
				if c.renderErr != nil {
					t.Fatalf("%s: %s: %v", file, c.name, c.renderErr)
				}
				results.checkComponent(ctx, probeRunner{api: api}, c, false, true, oldOperator, "the administrator")
			}
			var reminders []string
			for _, result := range results {
				if result.Status == blocked {
					t.Errorf("%s, installed Operator is old: %t: %+v", file, oldOperator, result)
				}
				if strings.HasSuffix(result.Check, " reminder") {
					reminders = append(reminders, result.Message)
				}
			}
			if !slices.EqualFunc(reminders, want[filepath.Base(file)], strings.HasPrefix) {
				t.Errorf("%s: got reminders %q, want %q", file, reminders, want[filepath.Base(file)])
			}
		}
	}
}

// The earlier Operator mounted these volumes where the first copy of the
// configuration file says, while Doris reads the second one. The CN of dcr-held
// has a copy in the conf directory, which both use.
func TestPreflightReportsMisplacedVolumes(t *testing.T) {
	samples := filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1")
	raw, err := os.ReadFile(filepath.Join(samples, "dcr-copies.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Without this role, the CN stores tablets.
	tablets := filepath.Join(t.TempDir(), "dcr-tablets.json")
	if err := os.WriteFile(tablets, bytes.ReplaceAll(raw, []byte(`be_node_role = computation\n`), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]map[string][]string{
		filepath.Join(samples, "dcr-held.json"): {
			"spec.feSpec": {"fe.conf", `"fe-other" (/opt/other)`, `"fe-conf" (/etc/doris)`, "/data/meta", "/old/meta", `remove "fe-other"`},
			"spec.beSpec": {"be.conf", `"be-other" (/opt/other)`, `"be-conf" (/etc/doris)`, "/data/be", "/old/be", `remove "be-other"`},
		},
		tablets: {"spec.cnSpec": {"be.conf", `"cn-other" (/opt/other)`, `"cn-conf" (/etc/doris)`, "/data/cn", "/old/cn", `remove "cn-other"`}},
	} {
		cluster, api := readTakeover(t, file)
		components, _, err := buildComponents(context.Background(), api, cluster)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range components {
			var results report
			results.checkComponents(context.Background(), probeRunner{api: api}, []component{c}, nil, nil, options{}, true, true, "the administrator")
			var message string
			for _, result := range results {
				if result.Status == blocked {
					message += result.Message
				}
			}
			if (message != "") != (want[c.name] != nil) {
				t.Errorf("%s, %s: blocked by %q, want %q", filepath.Base(file), c.name, message, want[c.name])
			}
			for _, text := range want[c.name] {
				if !strings.Contains(message, text) {
					t.Errorf("%s, %s: the report does not name %s: %s", filepath.Base(file), c.name, text, message)
				}
			}
		}
	}
}

// The Operator stops a component whose volumes in the cluster spec are not the
// existing ones. The report says so before the upgrade, and still checks the rest.
func TestPreflightComparesVolumes(t *testing.T) {
	type object = map[string]interface{}
	component := func(cluster object, section string) object {
		spec := cluster["spec"].(object)
		if section == "computeGroups" {
			return spec[section].([]interface{})[0].(object)
		}
		return spec[section].(object)
	}
	claimSpec := func(cluster object, section string) object {
		c := component(cluster, section)
		if volumes, ok := c["persistentVolumes"].([]interface{}); ok {
			c = volumes[0].(object)
		} else {
			c = c["persistentVolume"].(object)
		}
		return c["persistentVolumeClaimSpec"].(object)
	}
	class := func(section string) func(object) {
		return func(cluster object) { claimSpec(cluster, section)["storageClassName"] = "disk-next" }
	}
	size := func(section, size string) func(object) {
		return func(cluster object) {
			claimSpec(cluster, section)["resources"] = object{"requests": object{"storage": size}}
		}
	}
	const differs, correct = "the cluster spec does not match the existing claims of StatefulSet ", " instead of \"disk-next\". Kubernetes cannot change these settings. Restore them in the cluster spec"
	const larger = "PVC broker-log-d-broker-0 already requests 20Gi, above the configured 10Gi. Storage will not be shrunk. Set the size of volume broker-log in the cluster spec to the size of its claims"
	forbidden := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
			return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "", errors.New("no access"))
		}
		return c.List(ctx, list, opts...)
	}}
	for name, tc := range map[string]struct {
		sample, component string
		edit              func(object)
		funcs             interceptor.Funcs
		status, want      string
	}{
		"FE":            {sample: "dcr-disks", component: "spec.feSpec", edit: class("feSpec"), status: blocked, want: differs + `d-fe: volume fe-meta has storage class "standard"` + correct},
		"BE":            {sample: "dcr-disks", component: "spec.beSpec", edit: class("beSpec"), status: blocked, want: differs + `d-be: volume be-storage has storage class "disk-new"` + correct},
		"CN":            {sample: "dcr-disks", component: "spec.cnSpec", edit: class("cnSpec"), status: blocked, want: differs + `d-cn: volume cn-storage has storage class "disk-new"` + correct},
		"broker":        {sample: "dcr-disks", component: "spec.brokerSpec", edit: class("brokerSpec"), status: blocked, want: differs + `d-broker: volume broker-log has storage class "disk-old"` + correct},
		"MS":            {sample: "ddc-disks", component: "spec.metaService", edit: class("metaService"), status: blocked, want: differs + `d-ms: volume ms-log has storage class "standard"` + correct},
		"FE of a DDC":   {sample: "ddc-disks", component: "spec.feSpec", edit: class("feSpec"), status: blocked, want: differs + `d-fe: volumes fe-log, fe-meta have storage class "disk-new"` + correct},
		"compute group": {sample: "ddc-disks", component: "spec.computeGroups[cg1]", edit: class("computeGroups"), status: blocked, want: differs + `d-cg1: volumes be-log, be-storage0 have storage class "disk-old"` + correct},
		"unreadable file": {sample: "ddc-unreadable", component: "spec.computeGroups[template]", status: blocked, want: differs + `d-template: volumes file-cache, log have no storage class` + correct,
			edit: func(cluster object) {
				group := cluster["spec"].(object)["computeGroups"].([]interface{})[1].(object)
				group["persistentVolumes"].([]interface{})[0].(object)["persistentVolumeClaimSpec"].(object)["storageClassName"] = "disk-next"
			}},
		"removed volume": {sample: "dcr-disks", component: "spec.beSpec", edit: func(cluster object) { delete(component(cluster, "beSpec"), "persistentVolumes") }, status: blocked,
			want: "StatefulSet d-be has volume be-storage, but the cluster spec and the configuration file describe no volumes. Kubernetes cannot add, rename or remove volumes of a StatefulSet. Restore the volumes in the cluster spec or the data directories in the configuration file"},
		"size": {sample: "dcr-disks", component: "spec.brokerSpec", edit: size("brokerSpec", "10Gi"), status: advice, want: larger},
		"size of a new member": {sample: "dcr-disks", component: "spec.brokerSpec", status: blocked, want: larger, edit: func(cluster object) {
			size("brokerSpec", "10Gi")(cluster)
			component(cluster, "brokerSpec")["replicas"] = int64(3)
		}},
		"no access to the claims": {sample: "dcr-disks", component: "spec.beSpec", edit: func(object) {}, funcs: forbidden, status: pending, want: "cannot read the existing claims (Forbidden)"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster, api := readTakeover(t, filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1", tc.sample+".json"))
			// Some samples have no claims. Create them like Kubernetes.
			var workloads appsv1.StatefulSetList
			if err := api.List(context.Background(), &workloads); err != nil {
				t.Fatal(err)
			}
			for _, st := range workloads.Items {
				for _, claim := range st.Spec.VolumeClaimTemplates {
					claim.Name, claim.Namespace, claim.Labels = resource.BuildPVCName(st.Name, "0", claim.Name), st.Namespace, st.Spec.Selector.MatchLabels
					claim.Status.Phase = corev1.ClaimBound
					if err := api.Client.Create(context.Background(), &claim); err != nil && !apierrors.IsAlreadyExists(err) {
						t.Fatal(err)
					}
				}
			}
			tc.edit(cluster.Object)
			api.Client = interceptor.NewClient(api.Client.(client.WithWatch), tc.funcs)
			components, _, err := buildComponents(context.Background(), api, cluster)
			if err != nil {
				t.Fatal(err)
			}
			var results report
			results.checkComponents(context.Background(), probeRunner{api: api}, components, nil, nil, options{}, true, true, "the administrator")
			found := map[string]finding{}
			for _, result := range results {
				found[result.Check] = result
				if name, ok := strings.CutSuffix(result.Check, " existing claims"); ok && name != tc.component && tc.status != pending {
					t.Errorf("unexpected %+v", result)
				}
			}
			if got := found[tc.component+" existing claims"]; got.Status != tc.status || got.Message != tc.want {
				t.Errorf("got  %+v\nwant %s %s", got, tc.status, tc.want)
			}
			if _, checked := found[tc.component+" Pod admission"]; !checked {
				t.Errorf("the other checks of %s are missing: %+v", tc.component, results)
			}
		})
	}
}

// The same holds for a shared PVC at the directory of a volume.
func TestPreflightReportsSharedPVCConflicts(t *testing.T) {
	type object = map[string]interface{}
	ctx := context.Background()
	for _, tc := range []struct {
		shared, own, want string
		live              bool
	}{
		{shared: "/opt/apache-doris/apache_hdfs_broker/log", own: "/opt/apache-doris/apache_hdfs_broker/log",
			want: `d-broker: shared PVC "shared" at "/opt/apache-doris/apache_hdfs_broker/log" overlaps volume "broker-log" at "/opt/apache-doris/apache_hdfs_broker/log". ` +
				`StatefulSet d-broker already has volume "broker-log", and Kubernetes cannot remove volumes from a StatefulSet. Mount the shared PVC at another directory. No workload changes applied`},
		// Earlier releases started Pods with these mounts.
		{shared: "/files", own: "/files/log", live: true,
			want: `d-broker: existing mount conflict: shared PVC "shared" at "/files" overlaps volume "broker-log" at "/files/log". ` +
				`Workload held. Back up the data and migrate shared files to a separate directory before rolling or scaling`},
	} {
		cluster, api := readTakeover(t, filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1", "dcr-disks.json"))
		spec := cluster.Object["spec"].(object)
		spec["sharedPersistentVolumeClaims"] = []interface{}{object{
			"persistentVolumeClaimName": "shared", "mountPath": tc.shared, "supportComponents": []interface{}{"broker"}}}
		spec["brokerSpec"].(object)["persistentVolumes"].([]interface{})[0].(object)["mountPath"] = tc.own
		if tc.live {
			var st appsv1.StatefulSet
			if err := api.Get(ctx, client.ObjectKey{Namespace: cluster.GetNamespace(), Name: "d-broker"}, &st); err != nil {
				t.Fatal(err)
			}
			pod := &st.Spec.Template.Spec
			mounts := pod.Containers[0].VolumeMounts
			for i := range mounts {
				if mounts[i].Name == "broker-log" {
					mounts[i].MountPath = tc.own
				}
			}
			pod.Containers[0].VolumeMounts = append(mounts, corev1.VolumeMount{Name: "shared", MountPath: tc.shared})
			pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "shared", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}})
			if err := api.Client.Update(ctx, &st); err != nil {
				t.Fatal(err)
			}
		}
		components, _, err := buildComponents(ctx, api, cluster)
		if err != nil {
			t.Fatal(err)
		}
		var results report
		results.checkComponents(ctx, probeRunner{api: api}, components, nil, nil, options{}, true, true, "the administrator")
		if !slices.ContainsFunc(results, func(f finding) bool { return f.Status == blocked && f.Message == tc.want }) {
			t.Errorf("missing %q in %+v", tc.want, results)
		}
	}
}

func TestPreflightNamesWhatAnImageChangeBrings(t *testing.T) {
	ctx := context.Background()
	cluster, api := readTakeover(t, filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1", "ddc.json"))
	groups, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "computeGroups")
	for _, group := range groups {
		group.(map[string]interface{})["image"] = "apache/doris:be-3.0.9"
	}
	if err := unstructured.SetNestedSlice(cluster.Object, groups, "spec", "computeGroups"); err != nil {
		t.Fatal(err)
	}
	components, _, err := buildComponents(ctx, api, cluster)
	if err != nil {
		t.Fatal(err)
	}
	c := components[len(components)-1]
	if c.name != "spec.computeGroups[limit]" || c.renderErr != nil {
		t.Fatalf("%s: %v", c.name, c.renderErr)
	}
	var results report
	results.checkComponent(ctx, probeRunner{api: api}, c, false, true, false, "the administrator")
	for _, want := range []string{"needs Kubernetes 1.29 or later", "set systemInitMode: NodePrepared", "privileged: true is ignored"} {
		if !slices.ContainsFunc(results, func(f finding) bool { return f.Status == advice && strings.Contains(f.Message, want) }) {
			t.Errorf("missing %q in %+v", want, results)
		}
	}
	if slices.ContainsFunc(results, func(f finding) bool { return f.Status == blocked }) {
		t.Errorf("the image change is blocked: %+v", results)
	}
}

// The Operator adopts the StatefulSets first, so it finds an old cluster and
// keeps its FE heap and runtime configuration. The pre-check has to agree.
func TestPreflightPoliciesOfOwnerlessClusters(t *testing.T) {
	for name, cluster := range map[string]client.Object{"dcr-ownerless.json": &v1.DorisCluster{}, "ddc-ownerless.json": &dv1.DorisDisaggregatedCluster{}} {
		object, api := readTakeover(t, filepath.Join("..", "..", "..", "controller", "testdata", "takeover", "26.0.1", name))
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, cluster); err != nil {
			t.Fatal(err)
		}
		api.cluster = cluster
		if err := prepareClusterPolicies(context.Background(), api, cluster); err != nil {
			t.Fatal(err)
		}
		for _, policy := range []string{feheap.PolicyAnnotation, runtimeconfig.PolicyAnnotation} {
			if got := cluster.GetAnnotations()[policy]; got != "legacy" {
				t.Errorf("%s: %s=%q", name, policy, got)
			}
		}
	}
}
