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

package sub_controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func testVolume(name, size string, managed bool) v1.PersistentVolume {
	v := v1.PersistentVolume{
		Name: name, MountPath: "/data/" + name,
		PersistentVolumeClaimSpec: core.PersistentVolumeClaimSpec{
			AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: quantity.MustParse(size)}},
		},
	}
	if managed {
		v.PVCProvisioner = v1.PVCProvisionerOperator
	}
	return v
}

func claimFixture(managed bool) (*v1.DorisCluster, *apps.StatefulSet) {
	owner := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "db", UID: "db-id"}}
	owner.Spec.BeSpec = &v1.BeSpec{BaseSpec: v1.BaseSpec{
		Replicas:          ptr.To(int32(1)),
		PersistentVolumes: []v1.PersistentVolume{testVolume("data", "10Gi", managed), testVolume("data-log", "5Gi", managed)},
	}}
	st := resource.NewStatefulSet(owner, nil, v1.Component_BE)
	st.UID = "sts-id"
	return owner, &st
}

func claimAt(st *apps.StatefulSet, index, ordinal int) *core.PersistentVolumeClaim {
	v := st.Spec.VolumeClaimTemplates[index].DeepCopy()
	v.Name = fmt.Sprintf("%s-%s-%d", v.Name, st.Name, ordinal)
	v.UID = types.UID(v.Name)
	v.Namespace, v.Labels = st.Namespace, st.Spec.Selector.MatchLabels
	v.Status = core.PersistentVolumeClaimStatus{Phase: core.ClaimBound, Capacity: v.Spec.Resources.Requests.DeepCopy()}
	return v
}

func assertClaimSize(t *testing.T, c client.Client, pvc *core.PersistentVolumeClaim, size string) {
	t.Helper()
	var got core.PersistentVolumeClaim
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Resources.Requests.Storage().String() != size || got.DeletionTimestamp != nil || (pvc.UID != "" && got.UID != pvc.UID) {
		t.Fatalf("%s: unexpected claim uid=%s request=%s deletion=%v", pvc.Name, got.UID, got.Spec.Resources.Requests.Storage(), got.DeletionTimestamp)
	}
}

var foreignOwner = []metav1.OwnerReference{{APIVersion: "example.org/v1", Kind: "Backup", Name: "backup", UID: "backup", Controller: ptr.To(true)}}

func TestExactClaimsAndScaleOut(t *testing.T) {
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprintf("operator=%v", managed), func(t *testing.T) {
			ctx := context.Background()
			owner, live := claimFixture(managed)
			c := fake.NewClientBuilder().Build()
			d := &SubDefaultController{K8sclient: c}
			desired := live.DeepCopy()
			// A new StatefulSet gets a mark, so that it can expand native claims later.
			if !managed {
				if _, err := d.PrepareClaims(ctx, owner, live); err != nil {
					t.Fatal(err)
				}
				if live.Annotations[resource.PVCExpansionOwner] != string(owner.UID) {
					t.Fatal("the StatefulSet has no expansion mark")
				}
			}
			data, log := claimAt(live, 0, 0), claimAt(live, 1, 0)
			retained := claimAt(live, 0, 2)
			for _, o := range []client.Object{live, data, log, retained, podWithClaim(live, data, 0)} {
				if err := c.Create(ctx, o); err != nil {
					t.Fatal(err)
				}
			}
			desired.Spec.Replicas = ptr.To(int32(2))
			desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
			for i := 0; i < 2; i++ {
				st := desired.DeepCopy()
				report, err := d.PrepareClaims(ctx, owner, st)
				if err != nil {
					t.Fatal(err)
				}
				if report.state != expanding {
					t.Fatalf("request alone reported %v", report)
				}
				if got := st.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String(); got != "10Gi" {
					t.Fatalf("template changed to %s", got)
				}
				assertClaimSize(t, c, data, "12Gi")
				assertClaimSize(t, c, log, "5Gi")
				assertClaimSize(t, c, retained, "10Gi")
				for j, size := range []string{"12Gi", "5Gi"} {
					// The native controller creates unchanged log claims.
					if !managed && j == 1 {
						continue
					}
					newClaim := claimAt(live, j, 1)
					newClaim.UID = ""
					assertClaimSize(t, c, newClaim, size)
				}
			}
		})
	}
}

func TestVolumeExpansionGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*apps.StatefulSet, *core.PersistentVolumeClaim)
	}{
		{"shrink", func(st *apps.StatefulSet, _ *core.PersistentVolumeClaim) {
			st.Spec.VolumeClaimTemplates[1].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("4Gi")
		}},
		{"already larger", func(_ *apps.StatefulSet, p *core.PersistentVolumeClaim) {
			p.Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("8Gi")
		}},
		{"storage class", func(st *apps.StatefulSet, _ *core.PersistentVolumeClaim) {
			st.Spec.VolumeClaimTemplates[1].Spec.StorageClassName = ptr.To("another")
		}},
		{"foreign", func(_ *apps.StatefulSet, p *core.PersistentVolumeClaim) {
			p.OwnerReferences = foreignOwner
		}},
		{"deleting", func(_ *apps.StatefulSet, p *core.PersistentVolumeClaim) {
			now := metav1.Now()
			p.DeletionTimestamp = &now
			p.Finalizers = []string{"hold"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, live := claimFixture(true)
			a, b := claimAt(live, 0, 0), claimAt(live, 1, 0)
			desired := live.DeepCopy()
			desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
			tc.change(desired, b)
			c := fake.NewClientBuilder().WithObjects(live, a, b).Build()
			d := &SubDefaultController{K8sclient: c}
			result, err := d.PrepareClaims(context.Background(), owner, desired)
			message := ""
			if tc.name == "shrink" || tc.name == "already larger" {
				if err != nil || result.state != expansionBlocked {
					t.Fatalf("capacity must be held separately from workload updates: %+v %v", result, err)
				}
				message = result.message
			} else if _, ok := condition.From(err); !ok {
				t.Fatalf("expected a classified error, got %v", err)
			} else {
				message = err.Error()
			}
			// The elasticity engine holds back the pool whose StatefulSet a
			// storage refusal names, so every refusal must name it.
			if !condition.NamesStatefulSet(message, live.Name) {
				t.Fatalf("message does not name StatefulSet %s: %q", live.Name, message)
			}
			assertClaimSize(t, c, a, "10Gi")
		})
	}
}

func TestLegacyExpansionRequiresOptIn(t *testing.T) {
	owner, st := claimFixture(false)
	pvc := claimAt(st, 0, 0)
	c := fake.NewClientBuilder().WithObjects(st, pvc).Build()
	d := &SubDefaultController{K8sclient: c}
	desired := st.DeepCopy()
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	ctx := context.Background()
	r, err := d.PrepareClaims(ctx, owner, desired.DeepCopy())
	if err != nil || !strings.Contains(r.message, allowExpansion) || r.state != expansionBlocked {
		t.Fatalf("expected upgrade guard, got %v", err)
	}
	assertClaimSize(t, c, pvc, "10Gi")
	owner.Annotations = map[string]string{allowExpansion: "true"}
	r, err = d.PrepareClaims(ctx, owner, desired.DeepCopy())
	if err != nil || r.state != expanding {
		t.Fatalf("must wait for mount without blocking pod creation: %+v %v", r, err)
	}
	assertClaimSize(t, c, pvc, "10Gi")
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: st.Name + "-0", Namespace: st.Namespace,
		OwnerReferences: []metav1.OwnerReference{{Name: st.Name, UID: st.UID, Controller: ptr.To(true)}}},
		Spec: core.PodSpec{Volumes: []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}}}}
	if err := c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PrepareClaims(context.Background(), owner, desired); err != nil {
		t.Fatal(err)
	}
	assertClaimSize(t, c, pvc, "12Gi")
}

func TestExpansionAdmissionBeforeWriting(t *testing.T) {
	owner, st := claimFixture(true)
	first, second := claimAt(st, 0, 0), claimAt(st, 1, 0)
	var writes, checks int
	c := fake.NewClientBuilder().WithObjects(st, first, second).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, options ...client.PatchOption) error {
			opts := (&client.PatchOptions{}).ApplyOptions(options)
			if len(opts.DryRun) > 0 {
				checks++
			} else {
				writes++
			}
			data, err := patch.Data(obj)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "resourceVersion") || strings.Contains(string(data), "status") {
				t.Fatalf("unexpected patch %s", data)
			}
			if obj.GetName() == second.Name {
				return apierrors.NewForbidden(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("rejected"))
			}
			return c.Patch(ctx, obj, patch, options...)
		}}).Build()
	desired := st.DeepCopy()
	for i := range desired.Spec.VolumeClaimTemplates {
		desired.Spec.VolumeClaimTemplates[i].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("20Gi")
	}
	d := &SubDefaultController{K8sclient: c}
	result, err := d.PrepareClaims(context.Background(), owner, desired)
	if err != nil || result.state != expansionBlocked || checks != 2 || writes != 0 {
		t.Fatalf("err=%v checks=%d writes=%d", err, checks, writes)
	}
	assertClaimSize(t, c, first, "10Gi")
}

func TestExpansionProgress(t *testing.T) {
	_, st := claimFixture(false)
	a, b := claimAt(st, 0, 0), claimAt(st, 1, 0)
	size := quantity.MustParse("12Gi")
	b.Status.Capacity[core.ResourceStorage] = size
	var conditions []metav1.Condition
	const controllerError, nodeError = core.PersistentVolumeClaimControllerResizeError, core.PersistentVolumeClaimNodeResizeError
	// What the EBS driver says for some minutes after an expansion.
	const optimizing = "volume vol-1 in OPTIMIZING state, cannot currently modify"
	const retried, refused = "Kubernetes will try again: " + optimizing, "CSI driver, which refuses the expansion: " + optimizing
	for _, tc := range []struct {
		status  core.ClaimResourceStatus
		kind    core.PersistentVolumeClaimConditionType
		reason  string
		message string
		delay   time.Duration
	}{
		{"", "", "Expanding", "reported capacity 10Gi", 10 * time.Second},
		{core.PersistentVolumeClaimControllerResizeInProgress, core.PersistentVolumeClaimResizing, "Expanding", "reported capacity 10Gi", 10 * time.Second},
		{core.PersistentVolumeClaimControllerResizeInProgress, controllerError, "Expanding", retried, time.Minute},
		{core.PersistentVolumeClaimControllerResizeInfeasible, controllerError, "ExpansionFailed", refused, time.Minute},
		// The error of the storage system is out of date once the node expands the filesystem.
		{core.PersistentVolumeClaimNodeResizePending, controllerError, "FileSystemResizePending", "Waiting for filesystem expansion", 10 * time.Second},
		{core.PersistentVolumeClaimNodeResizeInProgress, controllerError, "Expanding", "reported capacity 10Gi", 10 * time.Second},
		{core.PersistentVolumeClaimNodeResizeInProgress, nodeError, "Expanding", retried, time.Minute},
		{core.PersistentVolumeClaimNodeResizeInfeasible, nodeError, "ExpansionFailed", refused, time.Minute},
		{"", core.PersistentVolumeClaimFileSystemResizePending, "FileSystemResizePending", "Waiting for filesystem expansion", 10 * time.Second},
		{"", "", "Expanded", "reported capacity 12Gi", 0},
	} {
		a.Status.AllocatedResourceStatuses = map[core.ResourceName]core.ClaimResourceStatus{core.ResourceStorage: tc.status}
		a.Status.Conditions = []core.PersistentVolumeClaimCondition{{Type: tc.kind, Status: core.ConditionTrue, Message: optimizing}}
		if tc.reason == "Expanded" {
			a.Status.Capacity[core.ResourceStorage] = size
		}
		r := &ExpansionReport{}
		r.observe(a, size)
		r.observe(b, size)
		delay := r.Update(&conditions, 12, &metav1.Condition{Status: metav1.ConditionTrue})
		if len(conditions) != 1 || conditions[0].Reason != tc.reason || conditions[0].ObservedGeneration != 12 || delay != tc.delay {
			t.Errorf("%s with %s: unexpected report %+v delay=%s", tc.status, tc.kind, conditions, delay)
		}
		if message := conditions[0].Message; !strings.Contains(message, tc.message) || strings.Contains(message, optimizing) != strings.Contains(tc.message, optimizing) {
			t.Errorf("%s with %s: message %q, want %q", tc.status, tc.kind, message, tc.message)
		}
	}
}

func TestExpansionWaitForFirstConsumer(t *testing.T) {
	owner, st := claimFixture(true)
	old := claimAt(st, 0, 0)
	old.Status.Phase = core.ClaimPending
	old.Status.Capacity = nil
	c := fake.NewClientBuilder().WithObjects(st, old).Build()
	d := &SubDefaultController{K8sclient: c}
	desired := st.DeepCopy()
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	ctx := context.Background()
	r, err := d.PrepareClaims(ctx, owner, desired)
	if err != nil {
		t.Fatalf("must allow Pod scheduling to bind pending claim: %v", err)
	}
	assertClaimSize(t, c, old, "10Gi")
	if r.state != expanding {
		t.Fatal("pending claim needs another reconcile")
	}
}

func TestSharedClaimIsNotExpanded(t *testing.T) {
	owner, st := claimFixture(true)
	old := claimAt(st, 0, 0)
	owner.Spec.SharedPersistentVolumeClaims = []v1.SharedPersistentVolumeClaim{{PersistentVolumeClaimName: old.Name}}
	c := fake.NewClientBuilder().WithObjects(st, old).Build()
	d := &SubDefaultController{K8sclient: c}
	desired := st.DeepCopy()
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	if _, err := d.PrepareClaims(context.Background(), owner, desired); err == nil {
		t.Fatal("shared claim accepted")
	}
	assertClaimSize(t, c, old, "10Gi")
}

func TestRetainedOrdinalCanRejoinBeforeResize(t *testing.T) {
	ctx := context.Background()
	owner, st := claimFixture(false)
	owner.Annotations = map[string]string{allowExpansion: "true"}
	active, retained := claimAt(st, 0, 0), claimAt(st, 0, 1)
	active.Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	active.Status.Capacity = active.Spec.Resources.Requests.DeepCopy()
	c := fake.NewClientBuilder().WithObjects(st, active, retained).Build()
	d := &SubDefaultController{K8sclient: c}
	desired := st.DeepCopy()
	desired.Spec.Replicas = ptr.To(int32(2))
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	report, err := d.PrepareClaims(ctx, owner, desired.DeepCopy())
	if err != nil || report.state != expanding {
		t.Fatalf("retained ordinal held scale-out: %+v %v", report, err)
	}
	assertClaimSize(t, c, retained, "10Gi")
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: st.Name + "-1", Namespace: st.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, apps.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: core.PodSpec{Volumes: []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: retained.Name}}}}}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PrepareClaims(ctx, owner, desired); err != nil {
		t.Fatal(err)
	}
	assertClaimSize(t, c, retained, "12Gi")
}

func TestLegacyClaimIdentityAndOrdinalGuards(t *testing.T) {
	for _, mode := range []string{"foreign reference", "wrong manager", "nonzero start"} {
		t.Run(mode, func(t *testing.T) {
			owner, st := claimFixture(false)
			owner.Annotations = map[string]string{allowExpansion: "true"}
			pvc := claimAt(st, 0, 0)
			pvc.Annotations = map[string]string{resource.PVCManagerAnnotationLegacy: "operator"}
			switch mode {
			case "foreign reference":
				pvc.OwnerReferences = []metav1.OwnerReference{{Kind: "DorisCluster", Name: "other", UID: "other-id"}}
			case "nonzero start":
				st.Spec.Ordinals = &apps.StatefulSetOrdinals{Start: 4}
			}
			c := fake.NewClientBuilder().WithObjects(st, pvc).Build()
			d := &SubDefaultController{K8sclient: c}
			target := st.DeepCopy()
			target.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
			result, err := d.PrepareClaims(context.Background(), owner, target)
			if mode == "wrong manager" {
				if err != nil || result.state != expanding {
					t.Fatalf("should require Pod verification: %+v %v", result, err)
				}
			} else if err == nil {
				t.Fatal("expected ownership or ordinal guard")
			}
			assertClaimSize(t, c, pvc, "10Gi")
		})
	}
}

func TestVolumeExpansionDoesNotPreventUnrelatedUpdates(t *testing.T) {
	for _, tc := range []struct {
		name, request, desired string
		state                  expansionState
	}{
		{"manual increase", "20Gi", "10Gi", expansionBlocked},
		{"already satisfied", "20Gi", "20Gi", expanded},
		{"legacy size edit", "10Gi", "20Gi", expansionBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, st := claimFixture(false)
			data := claimAt(st, 0, 0)
			data.Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse(tc.request)
			data.Status.Capacity = data.Spec.Resources.Requests.DeepCopy()
			c := fake.NewClientBuilder().WithObjects(st, data).Build()
			d := &SubDefaultController{K8sclient: c}
			desired := st.DeepCopy()
			v := desired.Spec.VolumeClaimTemplates
			v[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse(tc.desired)
			v[0], v[1] = v[1], v[0]
			result, err := d.PrepareClaims(context.Background(), owner, desired)
			if err != nil || result.state != tc.state {
				t.Fatalf("storage assessment %+v error %v", result, err)
			}
			if desired.Spec.VolumeClaimTemplates[0].Name != "data" {
				t.Fatal("live template order changed")
			}
			assertClaimSize(t, c, data, tc.request)
		})
	}
}

func TestExpansionSkippedComponentDoesNotReportCompletion(t *testing.T) {
	var conditions []metav1.Condition
	var report ExpansionReport
	if err := report.Collect(ExpansionReport{state: expanded, message: "MS done"}, nil); err != nil {
		t.Fatal(err)
	}
	report.Update(&conditions, 2, &metav1.Condition{Status: metav1.ConditionFalse, Reason: condition.ReasonWaitFEAvailable})
	if len(conditions) != 1 || conditions[0].Status != metav1.ConditionUnknown || conditions[0].Reason != "ObservationIncomplete" {
		t.Fatalf("reported completion for skipped group: %+v", conditions)
	}
}

func TestRetainedClaimsAreNamedInVolumeExpansion(t *testing.T) {
	ctx := context.Background()
	owner, live := claimFixture(true)
	c := fake.NewClientBuilder().Build()
	d := &SubDefaultController{K8sclient: c}
	data, log := claimAt(live, 0, 0), claimAt(live, 1, 0)
	retainedData, retainedLog := claimAt(live, 0, 1), claimAt(live, 1, 1)
	foreign := claimAt(live, 0, 2)
	foreign.OwnerReferences = foreignOwner
	for _, o := range []client.Object{live, data, log, retainedData, retainedLog, foreign} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	desired := live.DeepCopy()
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	report, err := d.PrepareClaims(ctx, owner, desired)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.deferred) != 1 || report.deferred[0] != retainedData.Name {
		t.Fatalf("deferred = %v", report.deferred)
	}
	// The retained claim keeps its size while its member is absent.
	assertClaimSize(t, c, retainedData, "10Gi")
	assertClaimSize(t, c, data, "12Gi")
	// While the current member's claim still grows, the message names that claim only.
	var total ExpansionReport
	if err := total.Collect(report, nil); err != nil {
		t.Fatal(err)
	}
	var conditions []metav1.Condition
	total.Update(&conditions, 3, &metav1.Condition{Status: metav1.ConditionTrue})
	if len(conditions) != 1 || conditions[0].Reason != "Expanding" || strings.Contains(conditions[0].Message, retainedData.Name) {
		t.Fatalf("conditions = %+v", conditions)
	}
	// Once it reached its size, Expanded names the retained claim that still has the old size.
	var grown core.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(data), &grown); err != nil {
		t.Fatal(err)
	}
	grown.Status.Capacity[core.ResourceStorage] = quantity.MustParse("12Gi")
	if err := c.Status().Update(ctx, &grown); err != nil {
		t.Fatal(err)
	}
	desired = live.DeepCopy()
	desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
	if report, err = d.PrepareClaims(ctx, owner, desired); err != nil {
		t.Fatal(err)
	}
	total = ExpansionReport{}
	if err := total.Collect(report, nil); err != nil {
		t.Fatal(err)
	}
	total.Update(&conditions, 4, &metav1.Condition{Status: metav1.ConditionTrue})
	if len(conditions) != 1 || conditions[0].Reason != "Expanded" ||
		!strings.Contains(conditions[0].Message, "Retained claims of absent members keep their size until the member returns: "+retainedData.Name) {
		t.Fatalf("conditions = %+v", conditions)
	}
}

func TestClaimTemplateChangeIsInvalidConfiguration(t *testing.T) {
	owner, live := claimFixture(true)
	desired := live.DeepCopy()
	desired.Spec.VolumeClaimTemplates[1].Spec.StorageClassName = ptr.To("another")
	c := fake.NewClientBuilder().WithObjects(live, claimAt(live, 0, 0), claimAt(live, 1, 0)).Build()
	d := &SubDefaultController{K8sclient: c}
	report, err := d.PrepareClaims(context.Background(), owner, desired)
	held, ok := condition.From(err)
	if !ok || held.Reason != condition.ReasonInvalidConfiguration {
		t.Fatalf("a changed claim template is a configuration problem, got %v", err)
	}
	if report.state != expansionBlocked {
		t.Fatalf("VolumeExpansion must still report the block, got %+v", report)
	}
}
