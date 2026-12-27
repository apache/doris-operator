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
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const migrationTokenAnnotation = "doris.apache.org/root-volume-migration"

func conditionScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, autoscalingv2.AddToScheme, dorisv1.AddToScheme, dv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func TestHeldStatesThrottleLogsAndBackOff(t *testing.T) {
	now := time.Unix(1000, 0)
	h := &heldStates{now: func() time.Time { return now }}
	var delays []time.Duration
	for i := 0; i < 8; i++ {
		log, after := h.observe("key", "blocked", false)
		if log != (i == 0) {
			t.Fatalf("observation %d logged=%v", i, log)
		}
		delays = append(delays, after)
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("delays=%v, want %v", delays, want)
		}
	}
	now = now.Add(heldLogInterval)
	if log, _ := h.observe("key", "blocked", false); !log {
		t.Fatal("a lasting state was not logged again after the interval")
	}
	if log, after := h.observe("key", "blocked for another reason", false); !log || after != heldBlockRequeueMin {
		t.Fatalf("a new state was not logged at once with a reset delay: %v %v", log, after)
	}
	if log, after := h.observe("wait", "probe", true); !log || after != heldWaitRequeue {
		t.Fatalf("waiting: %v %v", log, after)
	}
	if _, after := h.observe("wait", "probe", true); after != heldWaitRequeue {
		t.Fatalf("a wait backed off: %v", after)
	}
	h.observe("ddc/spec.computeGroups[cg1]", "blocked", false)
	h.forget("ddc/spec.computeGroups")
	if log, _ := h.observe("ddc/spec.computeGroups[cg1]", "blocked", false); !log {
		t.Fatal("a recovered compute group kept its old state")
	}
}

func TestReportNamesComponentsAndChoosesReason(t *testing.T) {
	cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test", UID: "uid", Generation: 4}}
	recorder := record.NewFakeRecorder(10)
	h := &heldStates{}
	results := []componentResult{
		{"spec.computeGroups[cg1]", condition.Block(condition.ReasonWorkloadGroupHelperBlocked, errors.New("HelperAdmissionBlocked for doris-cg1: denied"))},
		{"spec.beSpec", condition.Block(condition.ReasonVolumePermissionMigrationBlocked, errors.New("spec.beSpec: PVC permission migration for doris-be: finish it first"))},
		{"spec.cnSpec", nil},
		{"spec.feSpec", condition.Wait(condition.ReasonImageIdentityPending, errors.New("target runtime identity for doris:fe: waiting for image identity probe p"))},
	}
	cond, requeue := h.report(cluster, recorder, results)
	want := "spec.feSpec: target runtime identity for doris:fe: waiting for image identity probe p; " +
		"spec.beSpec: PVC permission migration for doris-be: finish it first; " +
		"spec.computeGroups[cg1]: HelperAdmissionBlocked for doris-cg1: denied"
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != condition.ReasonVolumePermissionMigrationBlocked ||
		cond.Message != want || cond.ObservedGeneration != 4 {
		t.Fatalf("condition=%+v", cond)
	}
	if requeue != heldWaitRequeue {
		t.Fatalf("requeue=%v", requeue)
	}
	events := drainEvents(recorder)
	if len(events) != 2 || !strings.HasPrefix(events[0], "Warning VolumePermissionMigrationBlocked spec.beSpec: PVC permission") ||
		!strings.HasPrefix(events[1], "Warning WorkloadGroupHelperBlocked spec.computeGroups[cg1]: HelperAdmissionBlocked") {
		t.Fatalf("events=%q", events)
	}
	if again, _ := h.report(cluster, recorder, results); again.Message != want {
		t.Fatalf("message changed: %q", again.Message)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("an unchanged state was recorded again: %q", events)
	}

	// Context around a classified error and a way out after it stay in the
	// message.
	wrapped := fmt.Errorf("target runtime identity for doris:fe: %w; declare runAsUser and runAsGroup",
		condition.Block(condition.ReasonImageIdentityBlocked, errors.New("pods \"probe\" is forbidden")))
	if got, _ := h.report(cluster, recorder, []componentResult{{"spec.feSpec", wrapped}}); got.Reason != condition.ReasonImageIdentityBlocked ||
		got.Message != "spec.feSpec: target runtime identity for doris:fe: pods \"probe\" is forbidden; declare runAsUser and runAsGroup" {
		t.Fatalf("wrapped: %+v", got)
	}
	if events := drainEvents(recorder); len(events) != 1 || !strings.HasSuffix(events[0], "; declare runAsUser and runAsGroup") {
		t.Fatalf("events=%q", events)
	}

	failed, _ := h.report(cluster, recorder, []componentResult{{"spec.feSpec", condition.Wait(condition.ReasonImageIdentityPending, errors.New("waiting"))},
		{"spec.beSpec", apierrors.NewForbidden(schema.GroupResource{Resource: "statefulsets"}, "doris-be", errors.New("RBAC"))}})
	if failed.Reason != condition.ReasonReconcileFailed || !strings.Contains(failed.Message, "spec.beSpec: reconcile failed (API error Forbidden; see the Operator log)") {
		t.Fatalf("failure: %+v", failed)
	}
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "statefulsets"}, "doris-be", errors.New("stale"))
	if open, _ := h.report(cluster, recorder, []componentResult{{"spec.beSpec", conflict}}); open != nil {
		t.Fatalf("a conflict decided the condition: %+v", open)
	}
	if done, requeue := h.report(cluster, recorder, []componentResult{{"spec.feSpec", nil}, {"spec.beSpec", nil}}); done.Status != metav1.ConditionTrue ||
		done.Reason != condition.ReasonReconciled || requeue != 0 {
		t.Fatalf("reconciled: %+v %v", done, requeue)
	}
}

type scriptedDcrController struct {
	name   string
	err    *error
	calls  *int
	clears *int
}

func (f scriptedDcrController) Sync(context.Context, *dorisv1.DorisCluster, *sc.ExpansionReport) error {
	*f.calls++
	return *f.err
}
func (f scriptedDcrController) ClearResources(context.Context, *dorisv1.DorisCluster) (bool, error) {
	if f.clears != nil {
		*f.clears++
	}
	return true, nil
}
func (f scriptedDcrController) UpdateComponentStatus(*dorisv1.DorisCluster) error { return nil }
func (f scriptedDcrController) GetControllerName() string                         { return f.name }

func availableDorisCluster() *dorisv1.DorisCluster {
	return &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test", UID: "test-uid", Generation: 2},
		Spec:   dorisv1.DorisClusterSpec{FeSpec: &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}},
		Status: dorisv1.DorisClusterStatus{FEStatus: &dorisv1.ComponentStatus{ComponentCondition: dorisv1.ComponentCondition{Phase: dorisv1.Available}}}}
}

func reconciledCondition(t *testing.T, c client.Client, obj client.Object) *metav1.Condition {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	var conditions []metav1.Condition
	switch o := obj.(type) {
	case *dorisv1.DorisCluster:
		conditions = o.Status.Conditions
	case *dv1.DorisDisaggregatedCluster:
		conditions = o.Status.Conditions
	}
	return meta.FindStatusCondition(conditions, condition.Reconciled)
}

// A blocked component must not stop the other components or fail the
// reconcile: the CR status names it, one Warning event announces it, and
// the Operator checks it again after a growing delay.
func TestDorisClusterReportsBlockedComponentWithoutFailing(t *testing.T) {
	dcr := availableDorisCluster()
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
	feErr := condition.Block(condition.ReasonVolumePermissionMigrationBlocked,
		errors.New("PVC permission migration for test-fe: finish the existing PVC migration before changing replicas or persistent mounts"))
	var beErr error
	feCalls, beCalls, feClears, beClears := 0, 0, 0, 0
	recorder := record.NewFakeRecorder(10)
	r := &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{
		"fe": scriptedDcrController{"feController", &feErr, &feCalls, &feClears}, "be": scriptedDcrController{"beController", &beErr, &beCalls, &beClears}}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}
	var delays []time.Duration
	for i := 0; i < 3; i++ {
		result, err := r.Reconcile(context.Background(), request)
		if err != nil {
			t.Fatalf("a blocked component failed the reconcile: %v", err)
		}
		delays = append(delays, result.RequeueAfter)
	}
	if feCalls != 3 || beCalls != 3 {
		t.Fatalf("the blocked component stopped the others: FE=%d BE=%d", feCalls, beCalls)
	}
	if feClears != 0 || beClears != 3 {
		t.Fatalf("cleanup: FE=%d BE=%d; only the components that are not held clean up", feClears, beClears)
	}
	if delays[0] != heldBlockRequeueMin || delays[1] <= delays[0] || delays[2] <= delays[1] {
		t.Fatalf("no back-off: %v", delays)
	}
	got := reconciledCondition(t, c, dcr)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonVolumePermissionMigrationBlocked || got.ObservedGeneration != 2 ||
		got.Message != "spec.feSpec: PVC permission migration for test-fe: finish the existing PVC migration before changing replicas or persistent mounts" {
		t.Fatalf("condition=%+v", got)
	}
	if events := drainEvents(recorder); len(events) != 1 || !strings.HasPrefix(events[0], "Warning VolumePermissionMigrationBlocked spec.feSpec: ") {
		t.Fatalf("events=%q", events)
	}

	feErr = nil
	result, err := r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != 0 || feClears != 1 || beClears != 4 {
		t.Fatalf("recovered: %+v %v cleanup FE=%d BE=%d", result, err, feClears, beClears)
	}
	if got := reconciledCondition(t, c, dcr); got.Status != metav1.ConditionTrue || got.Reason != condition.ReasonReconciled {
		t.Fatalf("condition=%+v", got)
	}
}

func TestDorisClusterReportsFailureCategory(t *testing.T) {
	dcr := availableDorisCluster()
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
	feErr := error(apierrors.NewForbidden(schema.GroupResource{Resource: "statefulsets"}, "test-fe", errors.New("RBAC denies the update")))
	calls := 0
	recorder := record.NewFakeRecorder(10)
	r := &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{"fe": scriptedDcrController{"feController", &feErr, &calls, nil}}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}); !apierrors.IsForbidden(err) {
		t.Fatalf("the failure was not returned for a retry: %v", err)
	}
	got := reconciledCondition(t, c, dcr)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonReconcileFailed ||
		got.Message != "spec.feSpec: reconcile failed (API error Forbidden; see the Operator log)" {
		t.Fatalf("condition=%+v", got)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("a failure without its own reason was recorded: %q", events)
	}
}

// An invalid annotation stops the reconcile before any component. It must be
// visible on the CR, and the condition must not make the new cluster legacy.
func TestDorisClusterReportsInvalidAnnotation(t *testing.T) {
	dcr := availableDorisCluster()
	dcr.Status = dorisv1.DorisClusterStatus{}
	dcr.Annotations = map[string]string{feheap.PolicyAnnotation: "bogus"}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
	var feErr error
	calls := 0
	recorder := record.NewFakeRecorder(10)
	r := &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{"fe": scriptedDcrController{"feController", &feErr, &calls, nil}}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}
	result, err := r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != heldBlockRequeueMin || calls != 0 {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
	}
	want := `invalid doris.apache.org/fe-heap-policy value "bogus": expected auto or legacy`
	if got := reconciledCondition(t, c, dcr); got == nil || got.Reason != condition.ReasonInvalidConfiguration || got.Message != want {
		t.Fatalf("condition=%+v", got)
	}
	if events := drainEvents(recorder); len(events) != 1 || events[0] != "Warning InvalidConfiguration "+want {
		t.Fatalf("events=%q", events)
	}

	dcr.Annotations[feheap.PolicyAnnotation] = feheap.Auto
	if err := c.Update(context.Background(), dcr); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if got := reconciledCondition(t, c, dcr); got.Status != metav1.ConditionTrue {
		t.Fatalf("condition=%+v", got)
	}
	if dcr.Annotations[runtimeconfig.PolicyAnnotation] != runtimeconfig.Auto {
		t.Fatalf("the condition made a new cluster legacy: %v", dcr.Annotations)
	}

	// The same mistake later is a new state: logged, recorded and rechecked
	// without the earlier back-off.
	dcr.Annotations[feheap.PolicyAnnotation] = "bogus"
	if err := c.Update(context.Background(), dcr); err != nil {
		t.Fatal(err)
	}
	result, err = r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != heldBlockRequeueMin {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if events := drainEvents(recorder); len(events) != 1 {
		t.Fatalf("events=%q", events)
	}
}

type scriptedDdcController struct {
	name   string
	err    *error
	clears *int
}

func (f scriptedDdcController) Sync(context.Context, client.Object, *sc.ExpansionReport) error {
	return *f.err
}
func (f scriptedDdcController) ClearResources(context.Context, client.Object) (bool, error) {
	*f.clears++
	return true, nil
}
func (f scriptedDdcController) UpdateComponentStatus(client.Object) error { return nil }
func (f scriptedDdcController) GetControllerName() string                 { return f.name }

// A cleanup that keeps failing keeps the time of the condition transition.
func TestDisaggregatedClusterCleanupFailureKeepsTransitionTime(t *testing.T) {
	ctx := context.Background()
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "test", UID: "ddc-uid"}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(ddc).WithObjects(ddc).Build()
	var cgErr error
	r := &DisaggregatedClusterReconciler{Client: c, Recorder: record.NewFakeRecorder(10), Scs: map[string]sc.DisaggregatedSubController{
		"cg": failingCleanupDdcController{scriptedDdcController{name: "disaggregatedComputeGroupsController", err: &cgErr, clears: new(int)}}}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ddc)}
	var first *metav1.Condition
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, request); err == nil {
			t.Fatal("the cleanup failure was not returned")
		}
		got := reconciledCondition(t, c, ddc)
		if got == nil || got.Reason != condition.ReasonReconcileFailed {
			t.Fatalf("condition=%+v", got)
		}
		if first == nil {
			first = got.DeepCopy()
			time.Sleep(1100 * time.Millisecond)
		} else if !got.LastTransitionTime.Equal(&first.LastTransitionTime) {
			t.Fatalf("the transition time moved from %s to %s", first.LastTransitionTime, got.LastTransitionTime)
		}
	}
}

type failingCleanupDdcController struct{ scriptedDdcController }

func (f failingCleanupDdcController) ClearResources(context.Context, client.Object) (bool, error) {
	return false, errors.New("compute group cleanup failed")
}

func TestDisaggregatedClusterReportsEachComputeGroup(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "test", UID: "ddc-uid"}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(ddc).WithObjects(ddc).Build()
	blocked := &sc.ComponentError{Label: "spec.computeGroups[cg1]", Err: condition.Block(condition.ReasonWorkloadGroupHelperBlocked,
		errors.New("HelperAdmissionBlocked for ddc-cg1: denied"))}
	failed := &sc.ComponentError{Label: "spec.computeGroups[cg2]", Err: errors.New("apply service failed")}
	cgErr := errors.Join(blocked, failed)
	clears := 0
	recorder := record.NewFakeRecorder(10)
	r := &DisaggregatedClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.DisaggregatedSubController{
		"cg": scriptedDdcController{"disaggregatedComputeGroupsController", &cgErr, &clears}}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ddc)}
	if _, err := r.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "apply service failed") {
		t.Fatalf("the failed compute group was not retried: %v", err)
	}
	got := reconciledCondition(t, c, ddc)
	want := "spec.computeGroups[cg1]: HelperAdmissionBlocked for ddc-cg1: denied; spec.computeGroups[cg2]: reconcile failed (see the Operator log)"
	if got == nil || got.Reason != condition.ReasonWorkloadGroupHelperBlocked || got.Message != want {
		t.Fatalf("condition=%+v", got)
	}

	cgErr = errors.Join(blocked)
	result, err := r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter <= 0 || result.RequeueAfter > heldBlockRequeueMax {
		t.Fatalf("a blocked compute group failed the reconcile: %+v %v", result, err)
	}
	if events := drainEvents(recorder); len(events) != 1 || !strings.HasPrefix(events[0], "Warning WorkloadGroupHelperBlocked spec.computeGroups[cg1]: ") {
		t.Fatalf("events=%q", events)
	}
	if clears != 0 {
		t.Fatalf("an incomplete reconcile cleaned up removed compute groups %d times", clears)
	}
	cgErr = nil
	if _, err := r.Reconcile(context.Background(), request); err != nil || clears != 1 {
		t.Fatalf("recovered: err=%v clears=%d", err, clears)
	}
	if got := reconciledCondition(t, c, ddc); got.Status != metav1.ConditionTrue {
		t.Fatalf("condition=%+v", got)
	}
}

// The VolumePermissionMigration condition appears with the first migration,
// names a Pod that cannot start, and stays with False after the migration.
func TestMigrationConditionLifecycle(t *testing.T) {
	ctx := context.Background()
	dcr := availableDorisCluster()
	dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-be", Namespace: "test", UID: "be-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: dcr.Name, UID: dcr.UID}}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{migrationTokenAnnotation: "attempt"}}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-be-0", Namespace: "test", Annotations: map[string]string{migrationTokenAnnotation: "attempt"},
		OwnerReferences: []metav1.OwnerReference{{Name: st.Name, UID: st.UID, Controller: ptr.To(true)}}},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "migrate-volume-permissions",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(dcr, st, pod).Build()
	recorder := record.NewFakeRecorder(10)
	h := &heldStates{}
	targets := dorisClusterMigrationTargets(dcr)
	if len(targets) != 2 || targets[1] != (migrationTarget{"spec.beSpec", "test-be"}) {
		t.Fatalf("targets=%+v", targets)
	}
	got := h.migrationCondition(ctx, c, recorder, dcr, nil, targets)
	want := "spec.beSpec: PVC permission migration in progress; Pod test-be-0 init container migrate-volume-permissions is waiting (ImagePullBackOff)"
	if got == nil || got.Status != metav1.ConditionTrue || got.Reason != condition.ReasonMigrationPodWaiting || got.Message != want {
		t.Fatalf("condition=%+v", got)
	}
	h.migrationCondition(ctx, c, recorder, dcr, nil, targets)
	if events := drainEvents(recorder); len(events) != 1 || events[0] != "Warning "+migrationWaitingEvent+" "+want {
		t.Fatalf("events=%q", events)
	}

	st.Spec.Template.Annotations[migrationTokenAnnotation] = ""
	if err := c.Update(ctx, st); err != nil {
		t.Fatal(err)
	}
	conditions := []metav1.Condition{*got}
	if done := h.migrationCondition(ctx, c, recorder, dcr, conditions, targets); done == nil || done.Status != metav1.ConditionFalse ||
		done.Reason != condition.ReasonMigrationIdle {
		t.Fatalf("finished migration: %+v", done)
	}
	if never := h.migrationCondition(ctx, c, recorder, dcr, nil, targets); never != nil {
		t.Fatalf("a cluster without migrations got a condition: %+v", never)
	}
}

// A migration whose claims at the current ordinals are all verified no longer
// holds back replica changes, although its token stays in the template until
// the next image change. The condition turns False with the reason Verified,
// and True again when a claim is not verified.
func TestMigrationConditionVerifiedAttempt(t *testing.T) {
	ctx := context.Background()
	dcr := availableDorisCluster()
	dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-be", Namespace: "test", UID: "be-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: dcr.Name, UID: dcr.UID}}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{migrationTokenAnnotation: "attempt"}}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-be-0", Namespace: "test", Annotations: map[string]string{migrationTokenAnnotation: "attempt"},
		OwnerReferences: []metav1.OwnerReference{{Name: st.Name, UID: st.UID, Controller: ptr.To(true)}}}}
	sum := sha256.Sum256([]byte(st.Name))
	ledger := func(phase string) string {
		return `{"attempt":{"id":"attempt"},"volumes":{"data-test-be-0/0/data":{"uid":"pvc-0","claim":"data-test-be-0","ordinal":0,"volume":"data","attempt":"attempt","phase":"` + phase + `"},` +
			`"data-test-be-1/1/data":{"uid":"pvc-1","claim":"data-test-be-1","ordinal":1,"volume":"data","attempt":"attempt","phase":"Prepared"}}}`
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("doris-volume-migration-%x", sum[:12]), Namespace: "test",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: dcr.Name, UID: dcr.UID, Controller: ptr.To(true)}}},
		Data: map[string]string{"progress.json": ledger("Verified")}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(dcr, st, pod, cm).Build()
	h := &heldStates{}
	targets := dorisClusterMigrationTargets(dcr)
	// The retained claim at ordinal 1 is outside the StatefulSet and does not count.
	got := h.migrationCondition(ctx, c, record.NewFakeRecorder(10), dcr, nil, targets)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonMigrationVerified || got.Message != "spec.beSpec: 1 of 1 PVCs verified" {
		t.Fatalf("verified attempt: %+v", got)
	}
	cm.Data["progress.json"] = ledger("Scheduled")
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	got = h.migrationCondition(ctx, c, record.NewFakeRecorder(10), dcr, []metav1.Condition{*got}, targets)
	if got == nil || got.Status != metav1.ConditionTrue || got.Reason != condition.ReasonMigrationInProgress || got.Message != "spec.beSpec: 0 of 1 PVCs verified" {
		t.Fatalf("unverified claim: %+v", got)
	}
}

// A Pod can fail to use its claims without a migration. The condition names it,
// but stays False, so that the other components can still scale.
func TestMigrationConditionNamesAPodWithoutAMigration(t *testing.T) {
	ctx := context.Background()
	dcr := availableDorisCluster()
	dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
	check := corev1.PodSpec{InitContainers: []corev1.Container{{Name: "check-volume-permissions"}},
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(1000)), RunAsGroup: ptr.To(int64(2000))}}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-be", Namespace: "test", UID: "be-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: dcr.Name, UID: dcr.UID}}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: check}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-be-0", Namespace: "test",
		OwnerReferences: []metav1.OwnerReference{{Name: st.Name, UID: st.UID, Controller: ptr.To(true)}}}, Spec: check,
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "check-volume-permissions",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}}
	// The FE finished a migration, which its template still has.
	fe := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-fe", Namespace: "test", UID: "fe-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: dcr.Name, UID: dcr.UID}}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{migrationTokenAnnotation: "attempt"}}}}}
	sum := sha256.Sum256([]byte(fe.Name))
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("doris-volume-migration-%x", sum[:12]), Namespace: "test",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: dcr.Name, UID: dcr.UID, Controller: ptr.To(true)}}},
		Data: map[string]string{"progress.json": `{"attempt":{"id":"attempt"},"volumes":{"meta-test-fe-0/0/meta":{"uid":"pvc-0","claim":"meta-test-fe-0","ordinal":0,"volume":"meta","attempt":"attempt","phase":"Verified"}}}`}}
	recorder := record.NewFakeRecorder(10)
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(dcr, st, pod, fe, cm).Build()
	h := &heldStates{}
	for i := range 3 {
		if i == 2 {
			// The state in Kubernetes 1.35 for up to a minute after each failure.
			pod.Status.InitContainerStatuses[0].RestartCount = 2
			pod.Status.InitContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}
			if err := c.Status().Update(ctx, pod); err != nil {
				t.Fatal(err)
			}
		}
		got := h.migrationCondition(ctx, c, recorder, dcr, nil, dorisClusterMigrationTargets(dcr))
		want := "spec.feSpec: 1 of 1 PVCs verified; spec.beSpec: Doris cannot use a PVC; Pod test-be-0 init container check-volume-permissions is waiting (CrashLoopBackOff): 1000:2000 cannot use some files on the PVCs"
		if got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonMigrationPodWaiting || !strings.HasPrefix(got.Message, want) {
			t.Fatalf("condition=%+v", got)
		}
	}
	if events := drainEvents(recorder); len(events) != 1 || !strings.HasPrefix(events[0], "Warning "+migrationWaitingEvent+" spec.beSpec: Doris cannot use a PVC; Pod test-be-0") {
		t.Fatalf("events=%q", events)
	}
}

func TestComponentResultsSplitComputeGroups(t *testing.T) {
	one := &sc.ComponentError{Label: "spec.computeGroups[cg1]", Err: errors.New("denied")}
	two := &sc.ComponentError{Label: "spec.computeGroups[cg2]", Err: errors.New("failed")}
	results := componentResults("disaggregatedComputeGroupsController", errors.Join(one, two))
	if len(results) != 2 || results[0] != (componentResult{"spec.computeGroups[cg1]", one.Err}) || results[1] != (componentResult{"spec.computeGroups[cg2]", two.Err}) {
		t.Fatalf("results=%+v", results)
	}
	// Other errors that wrap several errors stay whole, such as a PVC
	// migration error that wraps its sentinel and an API error.
	for _, err := range []error{
		errors.Join(one, errors.New("validating compute group failed")),
		fmt.Errorf("%w for doris-fe: %w", errors.New("PVC permission migration"), errors.New("conflict")),
	} {
		if results := componentResults("feController", err); len(results) != 1 || results[0] != (componentResult{"spec.feSpec", err}) {
			t.Fatalf("split %v: %+v", err, results)
		}
	}
	if results := componentResults("beController", nil); len(results) != 1 || results[0] != (componentResult{"spec.beSpec", nil}) {
		t.Fatalf("results=%+v", results)
	}
}

func TestReportForgetsRecoveredComputeGroups(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "test", UID: "ddc-uid"}}
	recorder := record.NewFakeRecorder(10)
	h := &heldStates{}
	group := func(id string) componentResult {
		return componentResult{"spec.computeGroups[" + id + "]", condition.Block(condition.ReasonWorkloadGroupHelperBlocked, errors.New("HelperAdmissionBlocked for ddc-"+id))}
	}
	h.report(ddc, recorder, []componentResult{{}, group("cg1"), group("cg2")})
	// cg1 recovers while cg2 stays blocked, then cg1 is blocked again.
	h.report(ddc, recorder, []componentResult{{}, group("cg2")})
	h.report(ddc, recorder, []componentResult{{}, group("cg1"), group("cg2")})
	events := drainEvents(recorder)
	if len(events) != 3 || !strings.Contains(events[2], "spec.computeGroups[cg1]") {
		t.Fatalf("a recovered compute group kept its state: %q", events)
	}
}

type recordingDcrController struct {
	name    string
	err     *error
	order   *[]string
	clears  *int
	pending bool
	hash    string
}

func (f recordingDcrController) Sync(context.Context, *dorisv1.DorisCluster, *sc.ExpansionReport) error {
	*f.order = append(*f.order, f.name)
	return *f.err
}
func (f recordingDcrController) ClearResources(context.Context, *dorisv1.DorisCluster) (bool, error) {
	*f.clears++
	return !f.pending, nil
}

// UpdateComponentStatus records the configuration hash, as the real
// sub-controllers do.
func (f recordingDcrController) UpdateComponentStatus(dcr *dorisv1.DorisCluster) error {
	status := dcr.Status.FEStatus
	if f.name == "beController" {
		status = dcr.Status.BEStatus
	}
	status.CoreConfigMapHashValue = f.hash
	return nil
}
func (f recordingDcrController) GetControllerName() string { return f.name }

// A held component keeps its stored status, so that its configuration hash
// still restarts it after a configuration change, and skips the cleanup. The
// other components update their status, so that their restart is not
// repeated. The sub-controllers run in a fixed order, so the condition does
// not change between reconciles of an unchanged cluster.
func TestDorisClusterKeepsHeldStatusInAFixedOrder(t *testing.T) {
	ctx := context.Background()
	dcr := availableDorisCluster()
	dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
	dcr.Status.FEStatus.CoreConfigMapHashValue = "fe-old"
	dcr.Status.BEStatus = &dorisv1.ComponentStatus{CoreConfigMapHashValue: "be-old", ComponentCondition: dorisv1.ComponentCondition{Phase: dorisv1.Available}}
	// Count the status updates that change the conditions. The API server
	// does not store an update that changes nothing.
	writes := 0
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			var stored dorisv1.DorisCluster
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err != nil {
				return err
			}
			if !equality.Semantic.DeepEqual(stored.Status.Conditions, obj.(*dorisv1.DorisCluster).Status.Conditions) {
				writes++
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		}}).Build()
	feErr := condition.Block(condition.ReasonVolumePermissionMigrationBlocked, errors.New("PVC permission migration for test-fe: finish it first"))
	var beErr error
	var order []string
	feClears, beClears := 0, 0
	r := &DorisClusterReconciler{Client: c, Recorder: record.NewFakeRecorder(10), Scs: map[string]sc.SubController{
		// The map keys sort before the names on purpose.
		"z": recordingDcrController{name: "feController", err: &feErr, order: &order, clears: &feClears, hash: "fe-new"},
		"a": recordingDcrController{name: "beController", err: &beErr, order: &order, clears: &beClears, hash: "be-new"},
	}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, request.NamespacedName, dcr); err != nil {
		t.Fatal(err)
	}
	if dcr.Status.FEStatus.CoreConfigMapHashValue != "fe-old" || dcr.Status.BEStatus.CoreConfigMapHashValue != "be-new" || feClears != 0 || beClears != 1 {
		t.Fatalf("FE hash=%s BE hash=%s cleanup FE=%d BE=%d", dcr.Status.FEStatus.CoreConfigMapHashValue, dcr.Status.BEStatus.CoreConfigMapHashValue, feClears, beClears)
	}

	beErr = apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "test-be", errors.New("RBAC"))
	before := writes
	for i := 0; i < 10; i++ {
		if _, err := r.Reconcile(ctx, request); !apierrors.IsForbidden(err) {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	got := reconciledCondition(t, c, dcr)
	if writes-before != 1 || got.Reason != condition.ReasonVolumePermissionMigrationBlocked ||
		got.Message != "spec.feSpec: PVC permission migration for test-fe: finish it first; spec.beSpec: reconcile failed (API error Forbidden; see the Operator log)" {
		t.Fatalf("status writes=%d condition=%+v", writes-before, got)
	}
	for i := 0; i < len(order); i += 2 {
		if order[i] != "feController" || order[i+1] != "beController" {
			t.Fatalf("sub-controllers ran out of order: %v", order)
		}
	}
}

// A component that keeps failing does not keep the next ones from syncing.
// They record their status, while the failed one keeps its stored status.
func TestDorisClusterFailedComponentDoesNotStarveOthers(t *testing.T) {
	ctx := context.Background()
	dcr := availableDorisCluster()
	dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
	dcr.Status.FEStatus.CoreConfigMapHashValue = "fe-old"
	dcr.Status.BEStatus = &dorisv1.ComponentStatus{CoreConfigMapHashValue: "be-old", ComponentCondition: dorisv1.ComponentCondition{Phase: dorisv1.Available}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
	feErr := error(apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "StatefulSet"}, "test-fe", nil))
	var beErr error
	var order []string
	feClears, beClears := 0, 0
	r := &DorisClusterReconciler{Client: c, Recorder: record.NewFakeRecorder(10), Scs: map[string]sc.SubController{
		"fe": recordingDcrController{name: "feController", err: &feErr, order: &order, clears: &feClears, hash: "fe-new"},
		"be": recordingDcrController{name: "beController", err: &beErr, order: &order, clears: &beClears, hash: "be-new"},
	}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, request); !apierrors.IsInvalid(err) {
			t.Fatalf("the failure was not returned: %v", err)
		}
	}
	if len(order) != 6 || feClears != 0 || beClears != 3 {
		t.Fatalf("order=%v cleanup FE=%d BE=%d", order, feClears, beClears)
	}
	got := reconciledCondition(t, c, dcr)
	if dcr.Status.FEStatus.CoreConfigMapHashValue != "fe-old" || dcr.Status.BEStatus.CoreConfigMapHashValue != "be-new" ||
		got.Reason != condition.ReasonReconcileFailed || got.Message != "spec.feSpec: reconcile failed (API error Invalid; see the Operator log)" {
		t.Fatalf("FE hash=%s BE hash=%s condition=%+v", dcr.Status.FEStatus.CoreConfigMapHashValue, dcr.Status.BEStatus.CoreConfigMapHashValue, got)
	}
}

// A failure after the components reconciled, such as a pending cleanup,
// is not reported as a reconciled cluster.
func TestDorisClusterReportsCleanupFailure(t *testing.T) {
	dcr := availableDorisCluster()
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
	var feErr error
	var order []string
	clears := 0
	r := &DorisClusterReconciler{Client: c, Recorder: record.NewFakeRecorder(10), Scs: map[string]sc.SubController{
		"fe": recordingDcrController{name: "feController", err: &feErr, order: &order, clears: &clears, pending: true, hash: "fe"}}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)}); err == nil || !strings.Contains(err.Error(), "cleanup pending") {
		t.Fatalf("err=%v", err)
	}
	if got := reconciledCondition(t, c, dcr); got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonReconcileFailed ||
		got.Message != "reconcile failed (see the Operator log)" {
		t.Fatalf("condition=%+v", got)
	}
}

func TestManagementCSIBindingRequiredBeforeReconcile(t *testing.T) {
	ctx := context.Background()
	meta := metav1.ObjectMeta{Namespace: "analytics", Name: "warehouse"}
	dcr := &dorisv1.DorisCluster{ObjectMeta: meta}
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: meta}
	dcr.Spec.AuthSecretProviderClass = "unbound"
	ddc.Spec.AuthSecretProviderClass = "unbound"
	for _, obj := range []client.Object{dcr, ddc} {
		api := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(obj).WithObjects(obj).Build()
		key := client.ObjectKeyFromObject(obj)
		recorder := record.NewFakeRecorder(2)
		reconcile := (&DorisClusterReconciler{Client: api, Recorder: recorder}).Reconcile
		if obj == ddc {
			reconcile = (&DisaggregatedClusterReconciler{Client: api, Recorder: recorder}).Reconcile
		}
		res, err := reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err != nil || res.RequeueAfter == 0 {
			t.Fatalf("%T: missing binding should block and requeue: %+v, %v", obj, res, err)
		}
		got := reconciledCondition(t, api, obj)
		if got == nil || got.Status != metav1.ConditionFalse || got.Reason != condition.ReasonInvalidConfiguration ||
			!strings.Contains(got.Message, "management CSI binding") {
			t.Fatalf("%T: expected management binding condition, got %+v", obj, got)
		}
	}
}

func TestManagementCSIAdmission(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		class, secret string
		inline, valid bool
	}{
		{"node-login", "", false, true},
		{"../other", "", false, false},
		{"node-login", "secret", false, false},
		{"node-login", "", true, false},
	} {
		dcr := &dorisv1.DorisCluster{}
		ddc := &dv1.DorisDisaggregatedCluster{}
		dcr.Spec.AuthSecretProviderClass, ddc.Spec.AuthSecretProviderClass = tc.class, tc.class
		dcr.Spec.AuthSecret, ddc.Spec.AuthSecret = tc.secret, tc.secret
		if tc.inline {
			dcr.Spec.AdminUser = &dorisv1.AdminUser{Name: "legacy"}
			ddc.Spec.AdminUser = &dv1.AdminUser{Name: "legacy"}
		}
		_, a := dcr.ValidateCreate(ctx, dcr)
		_, b := dcr.ValidateUpdate(ctx, dcr, dcr)
		_, c := ddc.ValidateCreate(ctx, ddc)
		_, d := ddc.ValidateUpdate(ctx, ddc, ddc)
		for _, err := range []error{a, b, c, d} {
			if (err == nil) != tc.valid {
				t.Errorf("unexpected admission result for %+v: %v", tc, err)
			}
		}
	}
}
