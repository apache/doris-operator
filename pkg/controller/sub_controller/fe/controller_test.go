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
package fe

import (
	"context"
	"testing"
	"time"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	kr "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newFeController(t *testing.T, objects ...client.Object) (*Controller, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add appsv1 to scheme failed, err=%s", err.Error())
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme failed, err=%s", err.Error())
	}
	k8sclient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return New(k8sclient, record.NewFakeRecorder(10)), k8sclient
}

// buildFePVC builds a pvc as the fe statefulset would name and label it.
func buildFePVC(name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				v1.OwnerReference:    "test-fe",
				v1.ComponentLabelKey: "fe",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{"ReadWriteOnce"},
			Resources: corev1.VolumeResourceRequirements{
				Requests: map[corev1.ResourceName]kr.Quantity{
					"storage": kr.MustParse("500Gi"),
				},
			},
		},
	}
}

// Scaling fe down leaves pvcs above the new replica count behind, so ClearResources recycles them.
func Test_ClearResources(t *testing.T) {
	retiring := buildFePVC("test-fe-2")
	retiring.Annotations = map[string]string{resource.PVCExpansionOwner: "cluster"}
	live := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-fe", Namespace: "default", OwnerReferences: []metav1.OwnerReference{{Name: "test", UID: "cluster"}}}, Spec: appv1.StatefulSetSpec{Replicas: resource.GetInt32Pointer(2)}}
	fc, k8sclient := newFeController(t, buildFePVC("test-fe-0"), buildFePVC("test-fe-1"), retiring, live)
	cluster := &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test", UID: "cluster",
			Namespace: "default",
		},
		Spec: v1.DorisClusterSpec{
			FeSpec: &v1.FeSpec{
				BaseSpec: v1.BaseSpec{
					Replicas: resource.GetInt32Pointer(2),
					PersistentVolumes: []v1.PersistentVolume{
						{
							MountPath: "/opt/apache-doris/fe/doris-meta",
							PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{"ReadWriteOnce"},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										"storage": kr.MustParse("500Gi"),
									},
								},
							},
						},
					},
				},
			},
		},
		Status: v1.DorisClusterStatus{
			FEStatus: &v1.ComponentStatus{
				ComponentCondition: v1.ComponentCondition{
					Phase: v1.Available,
				},
			},
		},
	}

	cleared, err := fc.ClearResources(context.Background(), cluster)
	if err != nil {
		t.Errorf("Test_ClearResources clear resources failed, err=%s", err.Error())
	}
	if !cleared {
		t.Error("Test_ClearResources expected resources to be cleared")
	}

	for _, name := range []string{"test-fe-0", "test-fe-1"} {
		if err := k8sclient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &corev1.PersistentVolumeClaim{}); err != nil {
			t.Errorf("Test_ClearResources the pvc %s should be kept, err=%s", name, err.Error())
		}
	}
	err = k8sclient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-fe-2"}, &corev1.PersistentVolumeClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("Test_ClearResources the pvc test-fe-2 is not deleted, err=%v", err)
	}
}

// A backend wait must not prevent repair of the FE Service used by BE startup.
func TestFrontendUpgradeWaitRepairsServices(t *testing.T) {
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster"}, Spec: v1.DorisClusterSpec{
		FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Image: "fe:new", Replicas: resource.GetInt32Pointer(1)}},
		BeSpec: &v1.BeSpec{BaseSpec: v1.BaseSpec{Image: "be:new", Replicas: resource.GetInt32Pointer(1)}},
	}}
	fe := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-fe", Namespace: "default"}, Spec: appv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "fe:old"}}}}}}
	fc, c := newFeController(t, fe)
	if err := fc.Sync(context.Background(), cluster, nil); !sc.IsBackendUpgradePending(err) {
		t.Fatalf("expected backend wait, got %v", err)
	}
	for _, name := range []string{v1.GenerateExternalServiceName(cluster, v1.Component_FE), v1.GenerateInternalCommunicateServiceName(cluster, v1.Component_FE)} {
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &corev1.Service{}); err != nil {
			t.Fatalf("Service repair blocked: %v", err)
		}
	}
	var actual appv1.StatefulSet
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: fe.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	if actual.Spec.Template.Spec.Containers[0].Image != "fe:old" {
		t.Fatal("FE upgraded before BE")
	}
}

// A previous FE may have been replaced while cleanup was in progress.
func TestClearResourcesRejectsForeignFE(t *testing.T) {
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster"}, Status: v1.DorisClusterStatus{FEStatus: &v1.ComponentStatus{}}}
	for _, obj := range []client.Object{
		&appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-fe"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-fe-internal"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-fe-service"}},
	} {
		t.Run(obj.GetName(), func(t *testing.T) {
			obj.SetNamespace(cluster.Namespace)
			obj.SetOwnerReferences([]metav1.OwnerReference{{Name: cluster.Name, UID: "different-cluster"}})
			fc, c := newFeController(t, obj)
			if done, err := fc.ClearResources(context.Background(), cluster); done || err == nil {
				t.Fatalf("foreign resource: done=%v err=%v", done, err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatalf("foreign resource was removed: %v", err)
			}
		})
	}
}

// A cluster that never had fe returns early on the nil status, before reaching the spec.
func Test_ClearResources_NoFEStatus(t *testing.T) {
	fc, _ := newFeController(t)
	cluster := &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-no-fe",
			Namespace: "default",
		},
	}

	cleared, err := fc.ClearResources(context.Background(), cluster)
	if err != nil {
		t.Errorf("Test_ClearResources_NoFEStatus failed, err=%s", err.Error())
	}
	if !cleared {
		t.Error("Test_ClearResources_NoFEStatus expected resources to be cleared")
	}
}

// A new cluster whose fe.conf would start FE in IP mode gets its Services, but
// no FE StatefulSet, until the fe.conf sets enable_fqdn_mode = true.
func TestSyncRejectsIPModeForNewCluster(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-conf", Namespace: "default"},
		Data: map[string]string{"fe.conf": "http_port = 8030\n"}}
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster"}, Spec: v1.DorisClusterSpec{
		FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Image: "fe:new", Replicas: resource.GetInt32Pointer(1),
			ConfigMapInfo: v1.ConfigMapInfo{ConfigMapName: "fe-conf", ResolveKey: "fe.conf"}}},
	}}
	fc, c := newFeController(t, cm)
	err := fc.Sync(context.Background(), cluster, nil)
	if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonFQDNModeRequired {
		t.Fatalf("expected a FQDNModeRequired block, got %v", err)
	}
	err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-fe"}, &appv1.StatefulSet{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("created the FE StatefulSet of a rejected cluster: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: v1.GenerateExternalServiceName(cluster, v1.Component_FE)}, &corev1.Service{}); err != nil {
		t.Fatalf("FE Service missing: %v", err)
	}
}

func TestFERestartOnRenderedTemplate(t *testing.T) {
	for _, manual := range []bool{false, true} {
		ctx := context.Background()
		cluster := rootTestCluster()
		cluster.Spec.FeSpec.InitialRootPasswordSecretProviderClass = ""
		cluster.Spec.EnableRestartWhenConfigChange = !manual
		cluster.Spec.FeSpec.ConfigMapInfo.ConfigMapName = "fe-config"
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "fe-config"}, Data: map[string]string{"fe.conf": "enable_fqdn_mode=true\nsys_log_level=INFO\n"}}
		fc, c := newFeController(t, cm)
		key := client.ObjectKey{Name: "test-fe", Namespace: cluster.Namespace}
		reconcile := func() *appv1.StatefulSet {
			t.Helper()
			current := cluster.DeepCopy()
			if err := fc.Sync(ctx, current, nil); err != nil {
				t.Fatal(err)
			}
			if current.Spec.FeSpec.Annotations != nil {
				t.Fatal("restart mutated feSpec.annotations")
			}
			cluster.Status = current.Status
			var st appv1.StatefulSet
			if err := c.Get(ctx, key, &st); err != nil {
				t.Fatal(err)
			}
			return &st
		}
		st := reconcile()
		initial := st.Spec.Template.Annotations[sc.CoreConfigHashAnnotation]
		st.Status = appv1.StatefulSetStatus{ObservedGeneration: st.Generation, CurrentRevision: "r1", UpdateRevision: "r1", ReadyReplicas: 1, UpdatedReplicas: 1}
		if err := c.Status().Update(ctx, st); err != nil {
			t.Fatal(err)
		}
		cluster.Status.FEStatus.ComponentCondition.Phase = v1.Available
		if manual {
			if initial != "" {
				t.Fatal("opted out but saw hash")
			}
			cluster.Annotations = map[string]string{v1.FERestartAt: time.Now().Format(time.RFC3339)}
		} else {
			if initial == "" {
				t.Fatal("missing initial hash")
			}
			cm.Data["fe.conf"] += "\n# comment\n"
			if err := c.Update(ctx, cm); err != nil {
				t.Fatal(err)
			}
			if reconcile().Spec.Template.Annotations[sc.CoreConfigHashAnnotation] != initial {
				t.Fatal("comment changed digest")
			}
			cm.Data["fe.conf"] = "enable_fqdn_mode=true\nsys_log_level=WARN\n"
			if err := c.Update(ctx, cm); err != nil {
				t.Fatal(err)
			}
		}
		last := reconcile().Spec.Template.Annotations
		if manual {
			if last[v1.FERestartAt] != cluster.Annotations[v1.FERestartAt] || last[sc.CoreConfigHashAnnotation] != "" {
				t.Fatalf("manual restart missing: %v", last)
			}
		} else if last[sc.CoreConfigHashAnnotation] == initial || last[sc.CoreConfigHashAnnotation] == "" || last[v1.FERestartAt] != "" {
			t.Fatalf("config change did not update the rendered FE template: %v", last)
		}
	}
}

func TestFERolloutRecoversWhileUnready(t *testing.T) {
	ctx := context.Background()
	cluster := rootTestCluster()
	cluster.Spec.FeSpec.InitialRootPasswordSecretProviderClass = ""
	cluster.Spec.EnableRestartWhenConfigChange = true
	cluster.Spec.FeSpec.ConfigMapInfo.ConfigMaps = []v1.MountConfigMapInfo{
		{ConfigMapName: "archive", MountPath: "/other"}, {ConfigMapName: "real", MountPath: resource.ConfigEnvPath},
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "real", Namespace: cluster.Namespace}, Data: map[string]string{"fe.conf": "enable_fqdn_mode=true\nquery_port=9030\nsys_log_level=INFO"}}
	archive := cm.DeepCopy()
	archive.Name = "archive"
	archive.Data["fe.conf"] = "enable_fqdn_mode=true\nquery_port=9130"
	fc, c := newFeController(t, cm, archive)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: v1.GenerateComponentStatefulSetName(cluster, v1.Component_FE)}
	reconcile := func() *appv1.StatefulSet {
		t.Helper()
		current := cluster.DeepCopy()
		check(fc.Sync(ctx, current, nil))
		check(fc.UpdateComponentStatus(current))
		cluster.Status = current.Status
		var got appv1.StatefulSet
		check(c.Get(ctx, key, &got))
		return &got
	}
	hash := func(st *appv1.StatefulSet) string { return st.Spec.Template.Annotations[sc.CoreConfigHashAnnotation] }
	first := reconcile()
	archive.Data["fe.conf"] = "enable_fqdn_mode=true\nquery_port=9230"
	check(c.Update(ctx, archive))
	if hash(reconcile()) != hash(first) {
		t.Fatal("archive triggered a rollout")
	}
	cm.Data["fe.conf"] = "enable_fqdn_mode=true\nquery_port=9030\nsys_log_level=WARN"
	check(c.Update(ctx, cm))
	second := reconcile()
	if hash(first) == hash(second) {
		t.Fatal("auxiliary config masked the watched file")
	}
	second.Status = appv1.StatefulSetStatus{CurrentRevision: "a", UpdateRevision: "b", UpdatedReplicas: 1, ReadyReplicas: 0}
	check(c.Status().Update(ctx, second))
	cluster.Spec.FeSpec.Image = "fe:fixed"
	cm.Data["fe.conf"] = "enable_fqdn_mode=true\nquery_port=9040"
	check(c.Update(ctx, cm))
	corrected := reconcile()
	container := corrected.Spec.Template.Spec.Containers[0]
	if container.Image != "fe:fixed" || hash(corrected) == hash(second) {
		t.Fatal("unready revision blocked a correction")
	}
	for _, name := range []string{v1.GenerateExternalServiceName(cluster, "fe"), v1.GenerateInternalCommunicateServiceName(cluster, "fe")} {
		var service corev1.Service
		check(c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &service))
		var target, port int32
		for _, p := range service.Spec.Ports {
			if p.Name == "query-port" {
				target = p.TargetPort.IntVal
			}
		}
		for _, p := range container.Ports {
			if p.Name == "query-port" {
				port = p.ContainerPort
			}
		}
		if target != 9040 || port != target {
			t.Fatalf("%s: service points to %d but pod listens on %d", name, target, port)
		}
	}
	if hash(reconcile()) != hash(corrected) {
		t.Fatal("correction retriggered")
	}
}
