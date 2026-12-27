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

package computegroups

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/jmoiron/sqlx"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileStatefulsetRejectsStorageTemplateChange(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apps scheme failed: %v", err)
	}

	ddc := newTestDDC()
	cg := newTestCG("cg1")
	existing := newTestStatefulSet(ddc.Namespace, ddc.GetCGStatefulsetName(cg), "100Gi")
	desired := newTestStatefulSet(ddc.Namespace, ddc.GetCGStatefulsetName(cg), "100Gi")
	desired.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = stringPointer("different-class")
	dcgs := &DisaggregatedComputeGroupsController{}
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()

	event, err := dcgs.reconcileStatefulset(context.Background(), desired, ddc, cg)
	if err == nil {
		t.Fatal("reconcileStatefulset expected immutable storage template error")
	}
	if event == nil {
		t.Fatal("reconcileStatefulset expected event")
	}
	if event.Reason != sc.CGStorageTemplateImmutable {
		t.Fatalf("event reason = %s, want %s", event.Reason, sc.CGStorageTemplateImmutable)
	}
	// The cluster condition shows the Operator's text, not only "see the
	// Operator log".
	if classified, ok := condition.From(err); !ok || classified.Reason != condition.ReasonInvalidConfiguration || classified.Waiting {
		t.Fatalf("not an InvalidConfiguration block: %v", err)
	}
	if got := condition.Message(err); !strings.Contains(got, "compute group cg1 storage template is immutable after creation") || !strings.Contains(got, "Restore the previous storage settings") {
		t.Fatalf("condition message %q", got)
	}
}

func newTestDDC() *dv1.DorisDisaggregatedCluster {
	return &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris",
			Namespace: "default",
		},
	}
}

func newTestCG(uniqueID string) *dv1.ComputeGroup {
	return &dv1.ComputeGroup{
		UniqueId: uniqueID,
	}
}

func TestVolumeClaimTemplatesEqualIgnoresDefaultVolumeMode(t *testing.T) {
	withDefault := newTestStatefulSet("default", "doris-cg1", "100Gi").Spec.VolumeClaimTemplates
	withoutDefault := newTestStatefulSet("default", "doris-cg1", "100Gi").Spec.VolumeClaimTemplates
	volumeMode := corev1.PersistentVolumeFilesystem
	withDefault[0].Spec.VolumeMode = &volumeMode

	if !volumeClaimTemplatesEqual(withoutDefault, withDefault) {
		t.Fatal("volumeClaimTemplatesEqual should ignore default filesystem volume mode")
	}
}

func TestVolumeClaimTemplatesEqualIgnoresRuntimeFields(t *testing.T) {
	desired := newTestStatefulSet("default", "doris-cg1", "100Gi").Spec.VolumeClaimTemplates
	existing := newTestStatefulSet("default", "doris-cg1", "100Gi").Spec.VolumeClaimTemplates

	existing[0].TypeMeta = metav1.TypeMeta{
		APIVersion: "v1",
		Kind:       "PersistentVolumeClaim",
	}
	existing[0].Status.Phase = corev1.ClaimPending

	if !volumeClaimTemplatesEqual(desired, existing) {
		t.Fatal("volumeClaimTemplatesEqual should ignore runtime-only pvc template fields")
	}
}

func newTestStatefulSet(namespace, name, storage string) *appv1.StatefulSet {
	return &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: appv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{
					Name: "be-storage0",
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse(storage),
						},
					},
				},
			}},
		},
	}
}

func TestScaleDownRetainsRuntimeConfigPVC(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recorded  string
		keepLog   bool
		wantError bool
	}{
		{name: "legacy keeps existing cleanup"},
		{name: "selected log survives", recorded: `{"volume":"be-log","claim":"template:be-log","mountPath":"/opt/apache-doris/be/log"}`, keepLog: true},
		{name: "invalid storage blocks cleanup", recorded: `{`, keepLog: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{appv1.AddToScheme, corev1.AddToScheme, dv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			ddc := newTestDDC()
			cg := newTestCG("cg1")
			cg.Replicas = operatorresource.GetInt32Pointer(1)
			ddc.Spec.ComputeGroups = []dv1.ComputeGroup{*cg}
			replicas := int32(1)
			st := newTestStatefulSet(ddc.Namespace, ddc.GetCGStatefulsetName(cg), "1Gi")
			st.Spec.Replicas = &replicas
			st.Spec.VolumeClaimTemplates[0].Name = "be-log"
			cacheTemplate := *st.Spec.VolumeClaimTemplates[0].DeepCopy()
			cacheTemplate.Name = "be-file-cache"
			st.Spec.VolumeClaimTemplates = append(st.Spec.VolumeClaimTemplates, cacheTemplate)
			st.Annotations = map[string]string{"doris.apache.org/runtime-config-storage": tc.recorded}
			dcgs := &DisaggregatedComputeGroupsController{}
			labels := dcgs.newCGPodsSelector(ddc.Name, cg.UniqueId)
			objects := []client.Object{st, ddc}
			for _, volume := range []string{"be-log", "be-file-cache"} {
				for _, ordinal := range []string{"0", "1"} {
					objects = append(objects, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: volume + "-" + st.Name + "-" + ordinal, Namespace: ddc.Namespace, Labels: labels, Annotations: map[string]string{operatorresource.PVCManagerAnnotationApache: "operator"}}})
				}
			}
			dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			err := dcgs.ClearStatefulsetUnusedPVCs(context.Background(), ddc, dv1.ComputeGroupStatus{UniqueId: cg.UniqueId})
			if (err != nil) != tc.wantError {
				t.Fatalf("cleanup error = %v", err)
			}
			for _, volume := range []string{"be-log", "be-file-cache"} {
				for _, ordinal := range []string{"0", "1"} {
					var pvc corev1.PersistentVolumeClaim
					err := dcgs.K8sclient.Get(context.Background(), types.NamespacedName{Namespace: ddc.Namespace, Name: volume + "-" + st.Name + "-" + ordinal}, &pvc)
					want := ordinal == "0" || tc.wantError || (volume == "be-log" && tc.keepLog)
					if want && err != nil {
						t.Fatalf("expected retained PVC %s/%s: %v", volume, ordinal, err)
					}
					if !want && !apierrors.IsNotFound(err) {
						t.Fatalf("expected deleted PVC %s/%s: %v", volume, ordinal, err)
					}
				}
			}
		})
	}
}

func TestCleanupProtectsScaleTransitions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		desired, actual int32
		staleDesired    bool
		pod             bool
		managed         bool
		keep            bool
		wantError       bool
	}{
		{name: "scale up with stale StatefulSet", desired: 3, actual: 2, managed: true, keep: true},
		{name: "fresh CR overrides stale reconcile input", desired: 3, actual: 2, staleDesired: true, managed: true, keep: true},
		{name: "graceful scale down still owns ordinal", desired: 2, actual: 3, managed: true, keep: true},
		{name: "scale down waits for terminating Pod", desired: 2, actual: 2, pod: true, managed: true, keep: true, wantError: true},
		{name: "scale down completes finalizer", desired: 2, actual: 2, managed: true},
		{name: "user managed claim is untouched", desired: 2, actual: 2, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{appv1.AddToScheme, corev1.AddToScheme, dv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			ddc := newTestDDC()
			cg := newTestCG("cg1")
			cg.Replicas = &tc.desired
			ddc.Spec.ComputeGroups = []dv1.ComputeGroup{*cg}
			st := newTestStatefulSet(ddc.Namespace, ddc.GetCGStatefulsetName(cg), "20Gi")
			st.Spec.Replicas = &tc.actual
			dcgs := &DisaggregatedComputeGroupsController{}
			dcgs.K8srecorder = record.NewFakeRecorder(10)
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Name: "be-storage0-" + st.Name + "-2", Namespace: ddc.Namespace,
				UID: "original-claim", Labels: dcgs.newCGPodsSelector(ddc.Name, cg.UniqueId),
				Finalizers: []string{operatorresource.PVCFinalizerApache},
			}}
			if tc.managed {
				pvc.Annotations = map[string]string{operatorresource.PVCManagerAnnotationApache: "operator"}
			}
			objects := []client.Object{ddc, st, pvc}
			if tc.pod {
				now := metav1.Now()
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: st.Name + "-2", Namespace: ddc.Namespace, DeletionTimestamp: &now, Finalizers: []string{"test/pod"}},
					Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}}}})
			}
			live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			dcgs.K8sclient = live
			dcgs.APIReader = live
			input := ddc.DeepCopy()
			if tc.staleDesired {
				input.Spec.ComputeGroups[0].Replicas = operatorresource.GetInt32Pointer(2)
			}
			err := dcgs.ClearStatefulsetUnusedPVCs(ctx, input, dv1.ComputeGroupStatus{UniqueId: cg.UniqueId})
			if (err != nil) != tc.wantError {
				t.Fatalf("cleanup error = %v", err)
			}
			var got corev1.PersistentVolumeClaim
			err = live.Get(ctx, client.ObjectKeyFromObject(pvc), &got)
			if tc.keep && (err != nil || !got.DeletionTimestamp.IsZero()) {
				t.Fatalf("required PVC was deleted: %v, %v", err, got.DeletionTimestamp)
			}
			if !tc.keep && !apierrors.IsNotFound(err) {
				t.Fatalf("unused claim should be fully deleted, got %v, finalizers %v", err, got.Finalizers)
			}
		})
	}
}

func stringPointer(value string) *string { return &value }

func TestVolumeClaimTemplatesAllowOnlyOperatorCapacityGrowth(t *testing.T) {
	base := newTestStatefulSet("default", "cg1", "20Gi").Spec.VolumeClaimTemplates[0]
	base.Annotations = map[string]string{
		operatorresource.PVCManagerAnnotationApache: "operator",
		dorisv1.ComponentResourceHash:               "old-spec-hash",
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*corev1.PersistentVolumeClaim)
		allowed bool
	}{
		{name: "capacity growth with regenerated hash", allowed: true, mutate: func(p *corev1.PersistentVolumeClaim) {
			p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("25Gi")
			p.Annotations[dorisv1.ComponentResourceHash] = "new-spec-hash"
		}},
		{name: "capacity unchanged", allowed: true, mutate: func(p *corev1.PersistentVolumeClaim) {}},
		{name: "capacity shrink", mutate: func(p *corev1.PersistentVolumeClaim) {
			p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("19Gi")
		}},
		{name: "capacity removed", mutate: func(p *corev1.PersistentVolumeClaim) { delete(p.Spec.Resources.Requests, corev1.ResourceStorage) }},
		{name: "storage class changed alongside growth", mutate: func(p *corev1.PersistentVolumeClaim) {
			p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("25Gi")
			p.Spec.StorageClassName = stringPointer("another-class")
		}},
		{name: "access mode changed", mutate: func(p *corev1.PersistentVolumeClaim) {
			p.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
		}},
		{name: "volume mode changed", mutate: func(p *corev1.PersistentVolumeClaim) { mode := corev1.PersistentVolumeBlock; p.Spec.VolumeMode = &mode }},
		{name: "name changed", mutate: func(p *corev1.PersistentVolumeClaim) { p.Name = "different-cache-root" }},
		{name: "user annotation changed", mutate: func(p *corev1.PersistentVolumeClaim) { p.Annotations["user/setting"] = "different" }},
		{name: "provisioner changed", mutate: func(p *corev1.PersistentVolumeClaim) {
			delete(p.Annotations, operatorresource.PVCManagerAnnotationApache)
		}},
		{name: "claim selector changed", mutate: func(p *corev1.PersistentVolumeClaim) {
			p.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"disk": "different"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired := base.DeepCopy()
			tc.mutate(desired)
			before := desired.DeepCopy()
			if got := volumeClaimTemplatesEqual([]corev1.PersistentVolumeClaim{*desired}, []corev1.PersistentVolumeClaim{base}); got != tc.allowed {
				t.Fatalf("allowed=%v, want %v", got, tc.allowed)
			}
			if !equality.Semantic.DeepEqual(before, desired) {
				t.Fatal("comparison mutated desired template")
			}
			if q := base.Spec.Resources.Requests[corev1.ResourceStorage]; q.Cmp(resource.MustParse("20Gi")) != 0 {
				t.Fatal("comparison mutated existing template")
			}
		})
	}
	unmanaged := *base.DeepCopy()
	unmanaged.Annotations = nil
	desired := unmanaged.DeepCopy()
	desired.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("25Gi")
	if volumeClaimTemplatesEqual([]corev1.PersistentVolumeClaim{*desired}, []corev1.PersistentVolumeClaim{unmanaged}) {
		t.Fatal("unmanaged template capacity change should be rejected")
	}
}

// Exercise the complete reconciliation order, including the immutable StatefulSet
// template and actual claim patches. A native StatefulSet controller may race
// ahead and provision a new ordinal using the original 20Gi template.
func TestComputeGroupExpandsPVCsThenScalesUp(t *testing.T) {
	for _, nativeCreatesClaim := range []bool{false, true} {
		t.Run(fmt.Sprintf("nativeCreatesClaim=%v", nativeCreatesClaim), func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{appv1.AddToScheme, corev1.AddToScheme, dv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			ddc := newTestDDC()
			cg := newTestCG("cg1")
			cg.Replicas = operatorresource.GetInt32Pointer(2)
			cg.LogNotStore = true
			cg.Image = "apache/doris:be-4.1.1"
			// This test models a known root image; image discovery is tested separately.
			cg.SecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64), RunAsGroup: new(int64)}
			cg.PersistentVolumes = []dv1.PersistentVolume{{
				PVCProvisioner: dv1.PVCProvisionerOperator,
				MountPaths:     []string{"/opt/apache-doris/be/file_cache"},
				PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: stringPointer("doris-disk"),
					Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}},
				},
			}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if incoming, ok := obj.(*appv1.StatefulSet); ok {
						var current appv1.StatefulSet
						if err := c.Get(ctx, client.ObjectKeyFromObject(incoming), &current); err != nil {
							return err
						}
						if !equality.Semantic.DeepEqual(current.Spec.VolumeClaimTemplates, incoming.Spec.VolumeClaimTemplates) {
							return fmt.Errorf("StatefulSet volumeClaimTemplates is immutable")
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			dcgs := &DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
				K8sclient: c, APIReader: c, K8srecorder: record.NewFakeRecorder(30),
			}}
			sync := func() error { _, err := dcgs.computeGroupSync(ctx, ddc, cg, nil); return err }
			if err := sync(); err != nil {
				t.Fatal(err)
			}
			var initial appv1.StatefulSet
			key := types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetCGStatefulsetName(cg)}
			if err := c.Get(ctx, key, &initial); err != nil {
				t.Fatal(err)
			}
			if len(initial.Spec.VolumeClaimTemplates) != 1 {
				t.Fatalf("unexpected templates: %v", initial.Spec.VolumeClaimTemplates)
			}
			var claims corev1.PersistentVolumeClaimList
			if err := c.List(ctx, &claims, client.InNamespace(ddc.Namespace)); err != nil {
				t.Fatal(err)
			}
			originalUIDs := map[string]types.UID{}
			for i := range claims.Items {
				pvc := &claims.Items[i]
				pvc.UID = types.UID("original-" + pvc.Name)
				if err := c.Update(ctx, pvc); err != nil {
					t.Fatal(err)
				}
				originalUIDs[pvc.Name] = pvc.UID
			}
			cg.PersistentVolumes[0].Resources.Requests[corev1.ResourceStorage] = resource.MustParse("25Gi")
			if err := sync(); err != nil {
				t.Fatalf("20Gi -> 25Gi expansion failed: %v", err)
			}
			assertState := func(replicas int32) {
				t.Helper()
				var st appv1.StatefulSet
				if err := c.Get(ctx, key, &st); err != nil {
					t.Fatal(err)
				}
				if *st.Spec.Replicas != replicas {
					t.Fatalf("replicas=%d", *st.Spec.Replicas)
				}
				if !equality.Semantic.DeepEqual(initial.Spec.VolumeClaimTemplates, st.Spec.VolumeClaimTemplates) {
					t.Fatal("immutable template changed")
				}
				if !equality.Semantic.DeepEqual(initial.Spec.Template, st.Spec.Template) {
					t.Fatal("storage expansion changed the Pod template")
				}
				if err := c.List(ctx, &claims, client.InNamespace(ddc.Namespace)); err != nil {
					t.Fatal(err)
				}
				if len(claims.Items) != int(replicas) {
					t.Fatalf("claims=%d, expected=%d", len(claims.Items), replicas)
				}
				for _, pvc := range claims.Items {
					requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
					if requested.Cmp(resource.MustParse("25Gi")) != 0 {
						t.Fatalf("%s capacity=%s", pvc.Name, requested.String())
					}
					if uid, ok := originalUIDs[pvc.Name]; ok && uid != pvc.UID {
						t.Fatalf("claim %s was replaced", pvc.Name)
					}
					if !pvc.DeletionTimestamp.IsZero() {
						t.Fatalf("claim %s is deleting", pvc.Name)
					}
				}
			}
			assertState(2)
			if nativeCreatesClaim {
				pvc := operatorresource.BuildDisaggregatedPVC(initial.Spec.VolumeClaimTemplates[0], initial.Spec.Selector.MatchLabels, ddc.Namespace, key.Name, "2")
				if err := c.Create(ctx, &pvc); err != nil {
					t.Fatal(err)
				}
			}
			cg.Replicas = operatorresource.GetInt32Pointer(3)
			if err := sync(); err != nil {
				t.Fatalf("scale up after expansion failed: %v", err)
			}
			assertState(3)
			cg.PersistentVolumes[0].Resources.Requests[corev1.ResourceStorage] = resource.MustParse("24Gi")
			var report sc.ExpansionReport
			if _, err := dcgs.computeGroupSync(ctx, ddc, cg, &report); err != nil {
				t.Fatal(err)
			}
			var conditions []metav1.Condition
			report.Update(&conditions, 1, &metav1.Condition{Status: metav1.ConditionTrue})
			if len(conditions) != 1 || conditions[0].Reason != "ExpansionBlocked" {
				t.Fatal("expected resize refusal without blocking the entire workload")
			}
			assertState(3)
		})
	}
}

func TestComputeGroupSQLRequiresManagementSecret(t *testing.T) {
	ddc := newTestDDC()
	ddc.Spec.AuthSecret = "management"
	dcgs := &DisaggregatedComputeGroupsController{}
	st := newTestStatefulSet(ddc.Namespace, "group", "100Gi")
	dcgs.K8sclient = fake.NewClientBuilder().WithObjects(st).Build()
	if db, err := dcgs.getMasterSqlClient(context.Background(), ddc); db != nil || !apierrors.IsNotFound(err) {
		t.Fatalf("expected missing Secret before connecting to the master FE, got %v", err)
	}
	ddc.Status.ComputeGroupStatuses = []dv1.ComputeGroupStatus{{UniqueId: "group", StatefulsetName: st.Name}}
	if err := dcgs.UpdateComponentStatus(ddc); !apierrors.IsNotFound(err) {
		t.Fatalf("expected missing Secret while recording compute group IDs, got %v", err)
	}
}

func TestRemovedGroupClaimsAreDeleted(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{appv1.AddToScheme, corev1.AddToScheme, dv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	ddc := newTestDDC()
	ddc.UID = "ddc-uid"
	ddc.Spec.ComputeGroups = []dv1.ComputeGroup{*newTestCG("cg1")}
	dcgs := &DisaggregatedComputeGroupsController{}
	claim := func(name, group string, annotations map[string]string, finalizers ...string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ddc.Namespace,
			Labels: dcgs.newCGPodsSelector(ddc.Name, group), Annotations: annotations, Finalizers: finalizers}}
	}
	ours := map[string]string{operatorresource.PVCManagerAnnotationApache: "operator", operatorresource.PVCCreatedForCluster: "ddc-uid"}
	// The claims of an earlier cluster with the same name, and of release 26.0.1.
	earlier := map[string]string{operatorresource.PVCManagerAnnotationApache: "operator", operatorresource.PVCCreatedForCluster: "earlier-cluster"}
	unmarked := map[string]string{operatorresource.PVCManagerAnnotationApache: "operator"}
	deleting := newTestStatefulSet(ddc.Namespace, ddc.GetCGStatefulsetName(&dv1.ComputeGroup{UniqueId: "cg4"}), "1Gi")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ddc-cg5-0", Namespace: ddc.Namespace},
		Spec: corev1.PodSpec{NodeName: "node", Volumes: []corev1.Volume{{Name: "log", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "be-log-ddc-cg5-0"}}}}}}
	objects := []client.Object{ddc, deleting, pod,
		claim("be-log-ddc-cg3-0", "cg3", ours, operatorresource.PVCFinalizerApache),
		claim("be-storage0-ddc-cg3-0", "cg3", ours, operatorresource.PVCFinalizerApache),
		claim("be-log-ddc-cg1-0", "cg1", ours, operatorresource.PVCFinalizerApache),
		claim("be-log-ddc-cg2-0", "cg2", earlier, operatorresource.PVCFinalizerApache),
		claim("be-log-ddc-cg7-0", "cg7", unmarked, operatorresource.PVCFinalizerApache),
		claim("be-log-ddc-cg6-0", "cg6", nil),
		claim("be-log-ddc-cg4-0", "cg4", ours, operatorresource.PVCFinalizerApache),
		claim("be-log-ddc-cg5-0", "cg5", ours, operatorresource.PVCFinalizerApache),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	dcgs.K8sclient, dcgs.APIReader, dcgs.K8srecorder = c, c, record.NewFakeRecorder(10)
	err := dcgs.clearRemovedGroupClaims(context.Background(), ddc)
	if err == nil || !strings.Contains(err.Error(), "be-log-ddc-cg5-0") {
		t.Fatalf("a claim that a Pod still references must wait, got %v", err)
	}
	for name, want := range map[string]bool{
		"be-log-ddc-cg3-0":      false, // removed group
		"be-storage0-ddc-cg3-0": false,
		"be-log-ddc-cg1-0":      true, // group is still in the spec
		"be-log-ddc-cg2-0":      false,
		"be-log-ddc-cg7-0":      false,
		"be-log-ddc-cg6-0":      true, // native StatefulSet claim
		"be-log-ddc-cg4-0":      true, // the StatefulSet is still being deleted
		"be-log-ddc-cg5-0":      true, // a Pod still references it
	} {
		var pvc corev1.PersistentVolumeClaim
		err := c.Get(context.Background(), types.NamespacedName{Namespace: ddc.Namespace, Name: name}, &pvc)
		if want && err != nil {
			t.Fatalf("expected %s to stay: %v", name, err)
		}
		if !want && !apierrors.IsNotFound(err) {
			t.Fatalf("expected %s to be deleted, got %v (finalizers %v)", name, err, pvc.Finalizers)
		}
	}
	select {
	case e := <-dcgs.K8srecorder.(*record.FakeRecorder).Events:
		t.Fatalf("waiting for a Pod is not worth a Warning: %s", e)
	default:
	}
}

func TestGroupIdsByStatefulSet(t *testing.T) {
	backend := func(host, id string) *mysql.Backend {
		return &mysql.Backend{Host: host, Tag: `{"compute_group_name":"name","` + mysql.COMPUTE_GROUP_ID + `":"` + id + `"}`}
	}
	ids, err := groupIdsByStatefulSet([]*mysql.Backend{
		backend("d-cg-1-0.d-cg-1.ns.svc.cluster.local", "id-1"), backend("d-cg-1-10.d-cg-1.ns.svc.cluster.local", "id-1"),
		backend("d-cg-2-0", "id-2"), backend("10.0.0.7", "id-3"), backend("external", "id-3"),
	})
	if want := map[string]string{"d-cg-1": "id-1", "d-cg-2": "id-2"}; err != nil || !maps.Equal(ids, want) {
		t.Errorf("got %v, %v, want %v", ids, err, want)
	}
	for _, tag := range []string{"", `{"location":"default"}`} {
		if ids, err := groupIdsByStatefulSet([]*mysql.Backend{{Host: "d-cg-1-0", Tag: tag}}); err == nil {
			t.Errorf("tag %q: got %v without an error", tag, ids)
		}
	}
}

// A compute group that is not in the cluster any more leaves Doris before its
// workload goes. A cluster that was created again has no status of the group, so
// Doris has to tell the id.
func TestRemovedGroupLeavesDoris(t *testing.T) {
	const show, drop = "show backends", `ALTER SYSTEM DROPP BACKEND "doris-cg2-0.doris-cg2:9050"`
	unknown := errors.New("no FE answers")
	for _, test := range []struct {
		name     string
		status   []dv1.ComputeGroupStatus
		deleting bool
		asked    int // connections that ask for the ids of all groups
		listed   int // removed groups that Doris is asked to drop
		err      error
	}{
		{name: "created again", asked: 1, listed: 1},
		{name: "id not recorded yet", status: []dv1.ComputeGroupStatus{{UniqueId: "cg2"}}, asked: 1, listed: 2},
		{name: "id recorded", status: []dv1.ComputeGroupStatus{{UniqueId: "cg2", ComputeGroupId: "id-2"}}, listed: 1},
		{name: "Doris does not answer", asked: 1, err: unknown},
		{name: "cluster being deleted", deleting: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ddc := newTestDDC()
			ddc.UID, ddc.Spec.FeSpec.Replicas = "ddc-uid", ptr.To(int32(1))
			ddc.Spec.ComputeGroups, ddc.Status.ComputeGroupStatuses = []dv1.ComputeGroup{*newTestCG("cg1")}, test.status
			if test.deleting {
				ddc.DeletionTimestamp = ptr.To(metav1.Now())
			}
			dcgs := &DisaggregatedComputeGroupsController{}
			var objects []client.Object
			for _, id := range []string{"cg1", "cg2"} {
				object := metav1.ObjectMeta{Name: "doris-" + id, Namespace: ddc.Namespace, Labels: dcgs.newCG2LayerSchedulerLabels(ddc.Name, id),
					OwnerReferences: []metav1.OwnerReference{{Name: ddc.Name, UID: ddc.UID}}}
				objects = append(objects, &appv1.StatefulSet{ObjectMeta: object}, &corev1.Service{ObjectMeta: object})
			}
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{appv1.AddToScheme, corev1.AddToScheme, dv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			c, recorder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), record.NewFakeRecorder(10)
			dcgs.K8sclient, dcgs.APIReader, dcgs.K8srecorder = c, c, recorder

			asked, connected := 0, 0
			doris := func(count *int, queries int, prepare func(sqlmock.Sqlmock)) func(mysql.DBConfig, *mysql.TLSConfig, *corev1.Secret) (*mysql.DB, error) {
				return func(cfg mysql.DBConfig, _ *mysql.TLSConfig, _ *corev1.Secret) (*mysql.DB, error) {
					*count++
					if cfg.Timeout == 0 {
						t.Error("connected to FE without a time limit")
					}
					if test.err != nil {
						return nil, test.err
					}
					raw, mock, err := sqlmock.New()
					if err != nil {
						t.Fatal(err)
					}
					for i := 0; i < queries; i++ {
						rows := sqlmock.NewRows([]string{"Host", "HeartbeatPort", "Tag"})
						for _, id := range []string{"1", "2"} {
							rows.AddRow("doris-cg"+id+"-0.doris-cg"+id, 9050, `{"`+mysql.COMPUTE_GROUP_ID+`":"id-`+id+`"}`)
						}
						mock.ExpectQuery(show).WillReturnRows(rows)
					}
					prepare(mock)
					mock.ExpectClose()
					t.Cleanup(func() {
						if err := mock.ExpectationsWereMet(); err != nil {
							t.Error(err)
						}
					})
					return &mysql.DB{DB: sqlx.NewDb(raw, "mysql")}, nil
				}
			}
			t.Cleanup(func() { connectDoris, connectDorisMaster = mysql.NewDorisSqlDB, mysql.NewDorisMasterSqlDB })
			connectDoris = doris(&asked, 1, func(sqlmock.Sqlmock) {})
			connectDorisMaster = doris(&connected, test.listed, func(mock sqlmock.Sqlmock) {
				mock.ExpectExec(drop).WillReturnResult(sqlmock.NewResult(0, 0))
			})

			_, err := dcgs.ClearResources(context.Background(), ddc)
			if !errors.Is(err, test.err) {
				t.Fatalf("got error %v, want %v", err, test.err)
			}
			if asked != test.asked || connected != min(test.listed, 1) {
				t.Errorf("asked for the ids %d times, connected to the master %d times", asked, connected)
			}
			for _, id := range []string{"cg1", "cg2"} {
				for _, object := range []client.Object{&appv1.StatefulSet{}, &corev1.Service{}} {
					err := c.Get(context.Background(), types.NamespacedName{Namespace: ddc.Namespace, Name: "doris-" + id}, object)
					if stays := id == "cg1" || test.err != nil; stays && err != nil || !stays && !apierrors.IsNotFound(err) {
						t.Errorf("%T of %s: %v", object, id, err)
					}
				}
			}
			var events []string
			for len(recorder.Events) != 0 {
				events = append(events, <-recorder.Events)
			}
			want := []string{"Warning " + string(sc.ComponentRemoved)}
			if test.deleting {
				want = nil
			} else if test.err != nil {
				want = []string{"Warning " + string(sc.CGSqlExecFailed)}
			}
			if !slices.EqualFunc(events, want, strings.HasPrefix) {
				t.Errorf("got events %q, want %q", events, want)
			}
		})
	}
}
