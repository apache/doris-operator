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

package controller

import (
	"context"
	"encoding/json"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The check before the components would silently not run for one without this method.
var _ = []sc.SharedMountsChecker{&fe.Controller{}, &be.Controller{}, &cn.Controller{}, &broker.Controller{}}

const beStorage = "/opt/apache-doris/be/storage"

// newSharedWorld has three FEs and the StatefulSet of a BE, and a shared PVC at /drivers.
func newSharedWorld(t *testing.T, components ...dorisv1.ComponentType) (*frontendWorld, *dorisv1.DorisCluster) {
	t.Helper()
	cluster := &dorisv1.DorisCluster{}
	w := newFrontendWorld(t, cluster, 3, 3)
	w.must(w.api.Create(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "drivers", Namespace: "test"},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}))
	w.must(w.api.Create(context.Background(), &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: dorisv1.GenerateExternalServiceName(cluster, dorisv1.Component_FE), Namespace: "test"},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: podIP(0)}}}}}))
	w.change(func() {
		w.setBackend(true)
		cluster.Spec.BeSpec.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
		cluster.Spec.BeSpec.PersistentVolumes = []dorisv1.PersistentVolume{{Name: "be-storage", MountPath: beStorage, PersistentVolumeClaimSpec: cluster.Spec.FeSpec.PersistentVolumes[0].PersistentVolumeClaimSpec}}
		cluster.Spec.SharedPersistentVolumeClaims = []dorisv1.SharedPersistentVolumeClaim{{PersistentVolumeClaimName: "drivers", MountPath: "/drivers", SupportComponents: components}}
	})
	w.reconcileTimes(3)
	w.expectReconciled()
	return w, cluster
}

func (w *frontendWorld) reconcileTimes(n int) {
	w.t.Helper()
	for range n {
		w.reconcile()
	}
}

// versions returns the version of everything that the Operator manages.
func (w *frontendWorld) versions() map[string]string {
	w.t.Helper()
	versions := map[string]string{}
	for kind, list := range map[string]client.ObjectList{"StatefulSet": &appsv1.StatefulSetList{}, "Service": &corev1.ServiceList{}, "ConfigMap": &corev1.ConfigMapList{}, "PVC": &corev1.PersistentVolumeClaimList{}, "Pod": &corev1.PodList{}} {
		w.must(w.api.List(context.Background(), list, client.InNamespace("test")))
		w.must(meta.EachListItem(list, func(item runtime.Object) error {
			object := item.(client.Object)
			version := object.GetResourceVersion()
			if st, ok := item.(*appsv1.StatefulSet); ok {
				// The fixture writes the status after each reconcile.
				text, err := json.Marshal([]any{st.UID, st.Labels, st.Annotations, st.Spec})
				w.must(err)
				version = string(text)
			}
			versions[kind+" "+object.GetName()] = version
			return nil
		}))
	}
	return versions
}

func (w *frontendWorld) changedSince(before map[string]string) (changed []string) {
	w.t.Helper()
	after := w.versions()
	for name := range before {
		if after[name] != before[name] {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if before[name] == "" {
			changed = append(changed, name)
		}
	}
	return changed
}

func (w *frontendWorld) sharedPath(component dorisv1.ComponentType) string {
	w.t.Helper()
	var st appsv1.StatefulSet
	w.must(w.api.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: "d-" + string(component)}, &st))
	for _, mount := range st.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "drivers" {
			return mount.MountPath
		}
	}
	return ""
}

// One entry is for all components. A path that is wrong for BE must not restart FE.
func TestWrongSharedPathChangesNoComponent(t *testing.T) {
	w, cluster := newSharedWorld(t)
	restarts := w.restarts
	before := w.versions()
	for name, tc := range map[string]struct {
		change func()
		text   string
	}{
		"at the data of BE": {func() { cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = beStorage },
			`spec.beSpec: d-be: shared PVC "drivers" at "` + beStorage + `" overlaps`},
		"the data volume of a BE": {func() { cluster.Spec.SharedPersistentVolumeClaims[0].PersistentVolumeClaimName = "be-storage-d-be-0" },
			`spec.beSpec: d-be: shared PVC "be-storage-d-be-0" belongs to component claim template "be-storage"`},
		"at a volume that only BE has": {func() {
			cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = "/jars"
			cluster.Spec.BeSpec.ExtraVolumes = []dorisv1.ExtraVolume{{Name: "jars", EmptyDir: &corev1.EmptyDirVolumeSource{}}}
			cluster.Spec.BeSpec.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "jars", MountPath: "/jars"}}
		}, `spec.beSpec: spec.beSpec.extraVolumeMounts[0].mountPath "/jars" overlaps managed path "/jars"`},
	} {
		t.Run(name, func(t *testing.T) {
			right := cluster.Spec.DeepCopy()
			w.change(tc.change)
			w.reconcileTimes(3)
			w.expectBlocked(condition.ReasonInvalidConfiguration, tc.text)
			if changed := w.changedSince(before); len(changed) != 0 || w.restarts != restarts {
				t.Errorf("%d FEs restarted, and %q changed", w.restarts-restarts, changed)
			}
			w.change(func() { cluster.Spec = *right })
			w.reconcile()
			w.expectReconciled()
			if changed := w.changedSince(before); len(changed) != 0 {
				t.Errorf("the correction changed %q", changed)
			}
		})
	}

	// What was held back continues with the correction.
	w.change(func() {
		cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = beStorage
		w.setMemory("8Gi")
	})
	w.reconcileTimes(2)
	w.change(func() { cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = "/jars" })
	w.reconcileTimes(3)
	w.expectReconciled()
	if fe, be := w.sharedPath(dorisv1.Component_FE), w.sharedPath(dorisv1.Component_BE); fe != "/jars" || be != "/jars" || w.restarts != restarts+3 {
		t.Errorf("shared PVC at %q of FE and %q of BE after %d restarts", fe, be, w.restarts-restarts)
	}
	if memory := w.statefulSet().Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String(); memory != "8Gi" {
		t.Errorf("FE has %s of memory", memory)
	}
}

// A volume of BE that is wrong without any shared PVC does not hold FE.
func TestWrongExtraVolumeHoldsOnlyItsComponent(t *testing.T) {
	w, cluster := newSharedWorld(t)
	w.change(func() {
		cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = "/jars"
		cluster.Spec.BeSpec.ExtraVolumes = []dorisv1.ExtraVolume{{Name: "scratch", EmptyDir: &corev1.EmptyDirVolumeSource{}}}
		cluster.Spec.BeSpec.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: beStorage}}
	})
	w.reconcileTimes(3)
	w.expectBlocked(condition.ReasonInvalidConfiguration, `spec.beSpec.extraVolumeMounts[0].mountPath "`+beStorage+`" overlaps managed path`)
	if fe, be := w.sharedPath(dorisv1.Component_FE), w.sharedPath(dorisv1.Component_BE); fe != "/jars" || be != "/drivers" {
		t.Errorf("shared PVC at %q of FE and %q of BE", fe, be)
	}
}

// The Pods of an earlier release can have the overlap already. Moving the files takes a
// while, and until then only this component is held.
func TestOldSharedOverlapHoldsOnlyItsComponent(t *testing.T) {
	w, cluster := newSharedWorld(t, dorisv1.Component_BE)
	var st appsv1.StatefulSet
	w.must(w.api.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: "d-be"}, &st))
	for i, mount := range st.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "drivers" {
			st.Spec.Template.Spec.Containers[0].VolumeMounts[i].MountPath = beStorage
		}
	}
	w.must(w.api.Update(context.Background(), &st))
	w.change(func() {
		cluster.Spec.SharedPersistentVolumeClaims[0].MountPath = beStorage
		w.setMemory("8Gi")
	})
	w.reconcileTimes(3)
	w.expectBlocked("SharedStorageMigrationRequired", "spec.beSpec: d-be: existing mount conflict")
	if memory := w.statefulSet().Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String(); memory != "8Gi" {
		t.Errorf("FE has %s of memory although only BE has to wait", memory)
	}
}
