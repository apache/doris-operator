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

package be

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testSharedBE(t *testing.T) (*Controller, *v1.DorisCluster, *core.PersistentVolumeClaim) {
	t.Helper()
	sc := runtime.NewScheme()
	if err := scheme.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	dc := &v1.DorisCluster{TypeMeta: metav1.TypeMeta{APIVersion: v1.GroupVersion.String(), Kind: "DorisCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "db", UID: "cluster"}, Spec: v1.DorisClusterSpec{
			FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Replicas: ptr.To(int32(1)), Image: "test:fe"}},
			BeSpec: &v1.BeSpec{BaseSpec: v1.BaseSpec{Replicas: ptr.To(int32(3)), Image: "test:be",
				ConfigMapInfo:            v1.ConfigMapInfo{ConfigMapName: "conf"},
				ContainerSecurityContext: &core.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}}},
			SharedPersistentVolumeClaims: []v1.SharedPersistentVolumeClaim{{PersistentVolumeClaimName: "drivers", MountPath: "/jars"}},
		}}
	ep := &core.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: v1.GenerateExternalServiceName(dc, v1.Component_FE), Namespace: dc.Namespace}, Subsets: []core.EndpointSubset{{Addresses: []core.EndpointAddress{{IP: "192.0.2.1"}}}}}
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: dc.Namespace}, Data: map[string]string{"be.conf": "storage_root_path=/data\n"}}
	api := fake.NewClientBuilder().WithScheme(sc).WithObjects(ep, cm).Build()
	external := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "drivers", Namespace: dc.Namespace, UID: "shared"},
		Spec: core.PersistentVolumeClaimSpec{AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteMany}}, Status: core.PersistentVolumeClaimStatus{Phase: core.ClaimPending}}
	return New(api, record.NewFakeRecorder(32)), dc, external
}

func storageTemplate() v1.PersistentVolume {
	return v1.PersistentVolume{Name: "store", PVCProvisioner: v1.PVCProvisionerOperator,
		PersistentVolumeClaimSpec: core.PersistentVolumeClaimSpec{AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: quantity.MustParse("5Gi")}}}}
}

func TestSharedStorageReconcile(t *testing.T) {
	ctx := context.Background()
	be, dc, external := testSharedBE(t)
	api := be.K8sclient
	key := client.ObjectKey{Namespace: dc.Namespace, Name: "test-be"}
	sync := func(reason string) {
		t.Helper()
		err := be.Sync(ctx, dc, nil)
		if reason == "" && err == nil {
			return
		}
		if e, ok := condition.From(err); !ok || e.Reason != reason || reason == "" {
			t.Fatalf("got %v, want %q", err, reason)
		}
	}
	sync("WaitSharedPVC")
	if err := api.Get(ctx, key, &apps.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("missing external claim: %v", err)
	}
	if err := api.Create(ctx, external); err != nil {
		t.Fatal(err)
	}
	sync("")
	var before apps.StatefulSet
	if err := api.Get(ctx, key, &before); err != nil {
		t.Fatal(err)
	}
	serviceKey := client.ObjectKey{Namespace: dc.Namespace, Name: v1.GenerateExternalServiceName(dc, v1.Component_BE)}
	var svc core.Service
	if err := api.Get(ctx, serviceKey, &svc); err != nil {
		t.Fatal(err)
	}
	source := client.ObjectKey{Namespace: dc.Namespace, Name: "conf"}
	var snapshot client.ObjectKey
	for _, v := range before.Spec.Template.Spec.Volumes {
		if v.Name == source.Name && v.ConfigMap != nil {
			snapshot = client.ObjectKey{Namespace: dc.Namespace, Name: v.ConfigMap.Name}
		}
	}
	if !strings.HasPrefix(snapshot.Name, "doris-storage-config-") {
		t.Fatalf("missing validated copy: %v", snapshot)
	}
	edit := func(content string) {
		t.Helper()
		var cm core.ConfigMap
		if err := api.Get(ctx, source, &cm); err != nil {
			t.Fatal(err)
		}
		cm.Data["be.conf"] = content
		if err := api.Update(ctx, &cm); err != nil {
			t.Fatal(err)
		}
	}
	// An old driver mount is not evidence that it already held data.
	edit("storage_root_path=/jars\nwebserver_port=8888\n")
	sync(condition.ReasonInvalidConfiguration)
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{storageTemplate()}
	sync(condition.ReasonInvalidConfiguration)
	var after apps.StatefulSet
	if err := api.Get(ctx, key, &after); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(before.Spec, after.Spec) {
		t.Fatal("rejected edit changed StatefulSet")
	}
	var unchanged core.Service
	if err := api.Get(ctx, serviceKey, &unchanged); err != nil || !equality.Semantic.DeepEqual(svc.Spec, unchanged.Spec) {
		t.Fatalf("changed service: %v", err)
	}
	var copy core.ConfigMap
	if err := api.Get(ctx, snapshot, &copy); err != nil || copy.Data["be.conf"] != "storage_root_path=/data\n" {
		t.Fatalf("rejected config reached the old Pods: %v", err)
	}
	var claims core.PersistentVolumeClaimList
	if err := api.List(ctx, &claims); err != nil || len(claims.Items) != 1 || claims.Items[0].UID != external.UID {
		t.Fatalf("changed claims: %v %+v", err, claims.Items)
	}
	dc.Spec.BeSpec.PersistentVolumes = nil
	edit("storage_root_path=/data\nsys_log_level=INFO\n")
	sync("")
	if err := api.Get(ctx, key, &after); err != nil || !equality.Semantic.DeepEqual(before.Spec.Template, after.Spec.Template) {
		t.Fatalf("unexpected rollout: %v", err)
	}
	if err := api.Get(ctx, snapshot, &copy); err != nil || !strings.Contains(copy.Data["be.conf"], "INFO") {
		t.Fatalf("correction not published: %v", err)
	}
}

func TestSharedStorageFreshClaims(t *testing.T) {
	ctx := context.Background()
	be, dc, external := testSharedBE(t)
	api := be.K8sclient
	if err := api.Create(ctx, external); err != nil {
		t.Fatal(err)
	}
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{storageTemplate()}
	dc.Spec.SharedPersistentVolumeClaims[0].MountPath = "/data/"
	if err := be.Sync(ctx, dc, nil); err == nil || !strings.Contains(err.Error(), "/data") {
		t.Fatalf("expected rejected overlap, got %v", err)
	}
	var sts apps.StatefulSetList
	var claims core.PersistentVolumeClaimList
	if err := api.List(ctx, &sts); err != nil || len(sts.Items) != 0 {
		t.Fatalf("created a StatefulSet: %v", err)
	}
	if err := api.List(ctx, &claims); err != nil || len(claims.Items) != 1 {
		t.Fatalf("wrote claims: %v", err)
	}
	dc.Spec.SharedPersistentVolumeClaims[0].MountPath = "/data2"
	if err := be.Sync(ctx, dc, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.List(ctx, &sts); err != nil || len(sts.Items) != 1 || len(sts.Items[0].Spec.VolumeClaimTemplates) != 1 {
		t.Fatalf("missing claim template: %v", err)
	}
	if err := api.List(ctx, &claims); err != nil || len(claims.Items) != 4 {
		t.Fatalf("expected shared and three managed claims, got %d (%v)", len(claims.Items), err)
	}
	for _, claim := range claims.Items {
		if claim.Name == "drivers" && (claim.UID != external.UID || claim.Annotations[resource.PVCCreatedForCluster] != "") {
			t.Fatal("adopted shared PVC")
		}
	}
}

func TestSharedStorageRejectsBlockAndPreservesLegacy(t *testing.T) {
	ctx := context.Background()
	be, dc, external := testSharedBE(t)
	external.Spec.VolumeMode = ptr.To(core.PersistentVolumeBlock)
	if err := be.K8sclient.Create(ctx, external); err != nil {
		t.Fatal(err)
	}
	if err := be.Sync(ctx, dc, nil); err == nil || !strings.Contains(err.Error(), "Block") {
		t.Fatalf("expected Block rejection, got %v", err)
	}

	be, dc, _ = testSharedBE(t)
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{{Name: "store", MountPath: "/data"}}
	dc.Spec.SharedPersistentVolumeClaims[0].MountPath = "/data/plugins"
	legacy, err := be.buildBEStatefulSet(dc, map[string]interface{}{"storage_root_path": "/data"})
	if err != nil {
		t.Fatal(err)
	}
	if err = be.K8sclient.Create(ctx, &legacy); err != nil {
		t.Fatal(err)
	}
	if e, ok := condition.From(be.Sync(ctx, dc, nil)); !ok || e.Reason != "SharedStorageMigrationRequired" {
		t.Fatalf("expected legacy migration: %v", e)
	}
	dc.Spec.SharedPersistentVolumeClaims[0].MountPath = "/data/new"
	if e, ok := condition.From(be.Sync(ctx, dc, nil)); !ok || e.Reason != condition.ReasonInvalidConfiguration {
		t.Fatalf("expected new conflict: %v", e)
	}
}

// Of a shared PVC and a volume at one directory, only one can stay. Kubernetes
// cannot add volumes to a StatefulSet or remove them, so its volumes decide.
func TestSharedStorageConflictNamesTheCorrection(t *testing.T) {
	const logs, data = "/opt/apache-doris/be/log", "/data"
	const overlap = `test-be: shared PVC "drivers" at "/opt/apache-doris/be/log" overlaps volume "log" at "/opt/apache-doris/be/log". `
	const protected = `test-be: shared PVC "drivers" at "/data" overlaps protected be directory "/data". `
	const restore = "estore the previous data paths and ConfigMap and move shared files to a separate directory"
	volume := func(name, dir string) v1.PersistentVolume {
		v := storageTemplate()
		v.Name, v.MountPath = name, dir
		return v
	}
	share := func(dc *v1.DorisCluster, dir string) { dc.Spec.SharedPersistentVolumeClaims[0].MountPath = dir }
	own := func(dc *v1.DorisCluster, volumes ...v1.PersistentVolume) { dc.Spec.BeSpec.PersistentVolumes = volumes }
	for name, tc := range map[string]struct {
		before, now, correct func(*v1.DorisCluster)
		want                 string
	}{
		// 26.0.1 leaves out a volume at the directory of a shared PVC.
		"the shared PVC has the logs": {
			before:  func(dc *v1.DorisCluster) { share(dc, logs); own(dc, volume("data", data)) },
			now:     func(dc *v1.DorisCluster) { own(dc, volume("data", data), volume("log", logs)) },
			correct: func(dc *v1.DorisCluster) { own(dc, volume("data", data)) },
			want:    overlap + `StatefulSet test-be was created without volume "log", and Kubernetes cannot add volumes to a StatefulSet. Remove this volume from the cluster spec`,
		},
		"the volume has the logs": {
			before:  func(dc *v1.DorisCluster) { own(dc, volume("data", data), volume("log", logs)) },
			now:     func(dc *v1.DorisCluster) { share(dc, logs) },
			correct: func(dc *v1.DorisCluster) { share(dc, "/jars") },
			want:    overlap + `StatefulSet test-be already has volume "log", and Kubernetes cannot remove volumes from a StatefulSet. Mount the shared PVC at another directory`,
		},
		"the shared PVC may have the data": {
			before: func(dc *v1.DorisCluster) { share(dc, data) },
			now:    func(dc *v1.DorisCluster) { own(dc, volume("data", data)) },
			want:   protected + "If Doris already keeps data on the shared PVC, do not move it: back up the data, create a cluster with a volume for each replica, and restore the data. Otherwise r" + restore,
		},
		"the volume has the data": {
			before:  func(dc *v1.DorisCluster) { own(dc, volume("data", data)) },
			now:     func(dc *v1.DorisCluster) { share(dc, data) },
			correct: func(dc *v1.DorisCluster) { share(dc, "/jars") },
			want:    protected + "R" + restore,
		},
		"new cluster": {
			now:     func(dc *v1.DorisCluster) { share(dc, logs); own(dc, volume("data", data), volume("log", logs)) },
			correct: func(dc *v1.DorisCluster) { share(dc, "/jars") },
			want:    overlap + "R" + restore,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			be, dc, external := testSharedBE(t)
			if err := be.K8sclient.Create(ctx, external); err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				tc.before(dc)
				live, err := be.buildBEStatefulSet(dc, map[string]interface{}{"storage_root_path": data})
				if err != nil {
					t.Fatal(err)
				}
				if err := be.K8sclient.Create(ctx, &live); err != nil {
					t.Fatal(err)
				}
			}
			tc.now(dc)
			err := be.Sync(ctx, dc, nil)
			if e, ok := condition.From(err); !ok || e.Reason != condition.ReasonInvalidConfiguration || err.Error() != tc.want+". No workload changes applied" {
				t.Fatalf("got  %v\nwant %s", err, tc.want)
			}
			if tc.correct == nil {
				return
			}
			tc.correct(dc)
			if err := be.Sync(ctx, dc, nil); err != nil {
				t.Fatalf("the Operator refuses the corrected cluster: %v", err)
			}
		})
	}
}

// The conflict is in the StatefulSet already, even if another setting of the
// volumes is wrong too.
func TestSharedStorageMigrationWithAnotherStorageClass(t *testing.T) {
	ctx := context.Background()
	be, dc, external := testSharedBE(t)
	if err := be.K8sclient.Create(ctx, external); err != nil {
		t.Fatal(err)
	}
	logs := storageTemplate()
	logs.Name, logs.MountPath = "log", "/opt/apache-doris/be/log"
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{logs}
	dc.Spec.SharedPersistentVolumeClaims[0].MountPath = logs.MountPath + "/jars"
	live, err := be.buildBEStatefulSet(dc, map[string]interface{}{"storage_root_path": "/data"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.K8sclient.Create(ctx, &live); err != nil {
		t.Fatal(err)
	}
	dc.Spec.BeSpec.PersistentVolumes[0].PersistentVolumeClaimSpec.StorageClassName = ptr.To("other")
	if e, ok := condition.From(be.Sync(ctx, dc, nil)); !ok || e.Reason != "SharedStorageMigrationRequired" {
		t.Fatalf("got %v", e)
	}
}

func TestDottedStorageRequiresMigration(t *testing.T) {
	ctx := context.Background()
	be, dc, _ := testSharedBE(t)
	dc.Spec.SharedPersistentVolumeClaims = nil
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{storageTemplate()}
	old, err := be.buildBEStatefulSet(dc, map[string]interface{}{"storage_root_path": "/data"})
	if err != nil {
		t.Fatal(err)
	}
	if err = be.K8sclient.Create(ctx, &old); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/data.v1/store", "/data.SSD,100"} {
		_, err = be.RenderStatefulSet(ctx, dc, map[string]interface{}{"storage_root_path": dir})
		if e, ok := condition.From(err); !ok || e.Reason != "StorageMigrationRequired" {
			t.Fatalf("%s: %v", dir, err)
		}
	}
}

func TestSharedStorageLegacyConfigAdoption(t *testing.T) {
	ctx := context.Background()
	be, dc, external := testSharedBE(t)
	external.Spec.AccessModes = []core.PersistentVolumeAccessMode{core.ReadWriteOnce}
	if err := be.K8sclient.Create(ctx, external); err != nil {
		t.Fatal(err)
	}
	conf := &core.ConfigMap{}
	if err := be.K8sclient.Get(ctx, client.ObjectKey{Namespace: dc.Namespace, Name: "conf"}, conf); err != nil {
		t.Fatal(err)
	}
	old, err := be.RenderStatefulSet(ctx, dc, map[string]interface{}{"storage_root_path": "/data"})
	if err != nil {
		t.Fatal(err)
	}
	scale := old.DeepCopy()
	// Pre-649 Pods have the unscoped generated spread rule. The two
	// compatibility checks must not trigger each other on scale-up.
	old.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
	// Repairing a label or strategy that was edited by hand must not replace Pods either.
	old.Labels[v1.ComponentLabelKey] = "edited"
	old.Spec.UpdateStrategy.RollingUpdate = &apps.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(1))}
	if err = be.K8sclient.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = ptr.To(int32(4))
	if err = be.PublishSharedConfig(ctx, dc, scale, v1.Component_BE, conf); err != nil {
		t.Fatal(err)
	}
	be.RestrictConditionsEqual(scale, old)
	if !equality.Semantic.DeepEqual(old.Spec.Template, scale.Spec.Template) {
		t.Fatal("adoption on scale-only update")
	}
	scale.Spec.Template.Spec.Containers[0].Image = "test:new"
	if err = be.PublishSharedConfig(ctx, dc, scale, v1.Component_BE, conf); err != nil {
		t.Fatal(err)
	}
	var copies core.ConfigMapList
	if err = be.K8sclient.List(ctx, &copies); err != nil || len(copies.Items) != 2 {
		t.Fatalf("expected one owned configuration copy: %v", err)
	}
	for _, v := range scale.Spec.Template.Spec.Volumes {
		if v.Name != "conf" {
			continue
		}
		if !strings.HasPrefix(v.ConfigMap.Name, "doris-storage-config-") {
			t.Fatal("planned update did not adopt validated config")
		}
		return
	}
	t.Fatal("core config volume missing")
}

func TestSharedStorageRejectsComponentClaim(t *testing.T) {
	be, dc, external := testSharedBE(t)
	external.Labels = v1.GenerateStatefulSetSelector(dc, v1.Component_FE)
	if err := be.K8sclient.Create(context.Background(), external); err != nil {
		t.Fatal(err)
	}
	if err := be.Sync(context.Background(), dc, nil); err == nil || !strings.Contains(err.Error(), "component claim") {
		t.Fatalf("reused FE claim: %v", err)
	}
}
