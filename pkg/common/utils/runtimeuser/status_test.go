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

package runtimeuser

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func classification(t *testing.T, err error) (string, bool) {
	t.Helper()
	classified, ok := condition.From(err)
	if !ok {
		t.Fatalf("error is not classified: %v", err)
	}
	return classified.Reason, classified.Waiting
}

// A probe that is still starting is a normal wait, which the Operator must
// not report as a reconcile error. A probe that cannot finish without a
// change blocks the component.
func TestIdentityProbeStatesAreClassified(t *testing.T) {
	ctx := context.Background()
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext = nil
	err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil)
	if reason, waiting := classification(t, err); reason != condition.ReasonImageIdentityPending || !waiting {
		t.Fatalf("a new probe is not a normal wait: %v", err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods); err != nil || len(pods.Items) != 1 {
		t.Fatalf("probes=%d err=%v", len(pods.Items), err)
	}
	probe := &pods.Items[0]
	for _, tc := range []struct {
		name    string
		status  corev1.PodStatus
		waiting bool
		// says lists what the message must contain besides the probe name.
		says []string
	}{
		{"no container status yet", corev1.PodStatus{}, true, nil},
		{"container creating", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "identity",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}}, true, []string{"is waiting (ContainerCreating)"}},
		{"image pull back-off", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "identity",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: `Back-off pulling image "registry.example/doris/be:2"`}}}}}, false,
			[]string{`is waiting (ImagePullBackOff): Back-off pulling image "registry.example/doris/be:2"`}},
		{"unschedulable", corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/2 nodes are available: 2 node(s) had untolerated taint {h383: x}."}}}, false,
			[]string{"is waiting (Unschedulable): 0/2 nodes are available: 2 node(s) had untolerated taint {h383: x}.", "node selector, tolerations and node affinity"}},
		{"failed", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "identity",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}}}, false,
			[]string{"probe failed to produce a UID and GID", "exited with code 1 (Error)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe.Status = tc.status
			if err := c.Status().Update(ctx, probe); err != nil {
				t.Fatal(err)
			}
			err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil)
			reason, waiting := classification(t, err)
			want := condition.ReasonImageIdentityBlocked
			if tc.waiting {
				want = condition.ReasonImageIdentityPending
			}
			if reason != want || waiting != tc.waiting {
				t.Fatalf("reason=%s waiting=%v for %v", reason, waiting, err)
			}
			for _, part := range append([]string{probe.Name}, tc.says...) {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("%q lacks %q", err, part)
				}
			}
			if strings.Contains(err.Error(), "..") {
				t.Fatalf("doubled period in %q", err)
			}
			if !waiting && !probeStuck(errors.New(err.Error())) {
				t.Fatalf("preflight would not see %q as stuck", err)
			}
		})
	}
}

func TestRejectedTargetProbeExplainsTheWayOut(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext = nil
	c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, probe := obj.(*corev1.Pod); probe {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, obj.GetName(),
				errors.New(`violates PodSecurity "restricted:latest": runAsNonRoot != true`))
		}
		return c.Create(ctx, obj, opts...)
	}})
	err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil)
	if reason, waiting := classification(t, err); reason != condition.ReasonImageIdentityBlocked || waiting {
		t.Fatalf("a rejected probe does not block: %v", err)
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "violates PodSecurity") ||
		!strings.Contains(err.Error(), "declare runAsUser and runAsGroup") || !strings.Contains(err.Error(), "runAsNonRoot: true") {
		t.Fatalf("the rejection does not keep the admission reason and the way out: %v", err)
	}
}

// A webhook that denies the probe without a status code gets 400.
func TestProbeRejectedByWebhookBlocks(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext = nil
	denied := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 400,
		Message: `admission webhook "validate.kyverno.svc-fail" denied the request: policy require-run-as-nonroot`}}
	c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, probe := obj.(*corev1.Pod); probe {
			return denied
		}
		return c.Create(ctx, obj, opts...)
	}})
	err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil)
	if reason, waiting := classification(t, err); reason != condition.ReasonImageIdentityBlocked || waiting ||
		!strings.Contains(condition.Message(err), "denied the request: policy require-run-as-nonroot") {
		t.Fatalf("a webhook denial is not a blocking rejection: %v", err)
	}
}

// The identity of a running image is read from its Pods. A Pod that starts
// and has not reported its image yet is a wait. Without a Pod that can start,
// for example at zero replicas, or with an image that the nodes cannot pull by
// digest, the component needs VerifyOnly.
func TestPreviousImageWaitsForPodsToReportTheirImage(t *testing.T) {
	ctx := context.Background()
	_, st, c := fixture(t, 10001)
	old := st.DeepCopy()
	old.UID = "old"
	old.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "doris-be"}}
	main := old.Spec.Template.Spec.Containers[0]
	expect := func(what, reason string, waiting bool) {
		t.Helper()
		_, err := previousImage(ctx, c, old, main)
		if got, gotWaiting := classification(t, err); got != reason || gotWaiting != waiting {
			t.Fatalf("%s: %v", what, err)
		}
	}
	expect("no Pod", condition.ReasonImageIdentityBlocked, false)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "doris-be-0", Namespace: old.Namespace, Labels: map[string]string{"app": "doris-be"},
		OwnerReferences: []metav1.OwnerReference{{Name: old.Name, UID: old.UID, Controller: ptr.To(true)}}}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	expect("a starting Pod", condition.ReasonImageIdentityPending, true)
	for _, tc := range []struct {
		what   string
		status corev1.ContainerStatus
	}{
		{"a Pod that cannot pull its image", corev1.ContainerStatus{Name: main.Name,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}},
		{"an image imported on the node", corev1.ContainerStatus{Name: main.Name,
			ImageID: "docker.io/library/import-2026-12-08@sha256:" + strings.Repeat("a", 64)}},
	} {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{tc.status}
		if err := c.Status().Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
		expect(tc.what, condition.ReasonImageIdentityBlocked, false)
	}
}

func TestMigrationErrorKeepsAPIErrorsRetryable(t *testing.T) {
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-be"}}
	blocked := migrationError(st, errors.New("finish the existing PVC migration before changing replicas or persistent mounts"))
	if reason, waiting := classification(t, blocked); reason != condition.ReasonVolumePermissionMigrationBlocked || waiting ||
		!errors.Is(blocked, errVolumeMigration) || blocked.Error() != "PVC permission migration for doris-be: finish the existing PVC migration before changing replicas or persistent mounts" {
		t.Fatalf("rejection: %v", blocked)
	}
	conflict := migrationError(st, fmt.Errorf("record PVC migration progress: %w",
		apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "ledger", errors.New("stale"))))
	if _, classified := condition.From(conflict); classified || !apierrors.IsConflict(conflict) {
		t.Fatalf("an API error became a blocking state: %v", conflict)
	}
}

func TestReadMigrationStatusReportsProgressAndStuckPods(t *testing.T) {
	ctx := context.Background()
	owner, live, desired, c, pods := migrationFixture(t, 3)
	if status, err := ReadMigrationStatus(ctx, c, owner, live.Name); err != nil || status != nil {
		t.Fatalf("no migration: status=%+v err=%v", status, err)
	}
	applied := desired.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	applyMigrationTemplate(t, c, live, applied, "target")
	status, err := ReadMigrationStatus(ctx, c, owner, live.Name)
	if err != nil || status == nil || status.Claims != 3 || status.Verified != 0 || len(status.Waiting) != 0 {
		t.Fatalf("started migration: status=%+v err=%v", status, err)
	}

	simulateVerifiedPod(t, c, pods[2], live)
	if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	// The next replaced Pod cannot pull the image of its repair init.
	if err := c.Delete(ctx, pods[1]); err != nil {
		t.Fatal(err)
	}
	stuck := pods[1].DeepCopy()
	stuck.ResourceVersion, stuck.UID = "", stuck.UID+"-replacement"
	stuck.Annotations = map[string]string{migrationAnnotation: oldToken(live)}
	if err := c.Create(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	stuck.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: permissionRepairName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	if err := c.Status().Update(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	status, err = ReadMigrationStatus(ctx, c, owner, live.Name)
	want := "Pod doris-be-1 init container migrate-volume-permissions is waiting (ImagePullBackOff)"
	if err != nil || status == nil || status.Claims != 3 || status.Verified != 1 || len(status.Waiting) != 1 || status.Waiting[0] != want {
		t.Fatalf("stuck migration: status=%+v err=%v", status, err)
	}

	other := owner.DeepCopy()
	other.UID = "other"
	if status, err := ReadMigrationStatus(ctx, c, other, live.Name); err != nil || status != nil {
		t.Fatalf("read a StatefulSet of another cluster: status=%+v err=%v", status, err)
	}
}

func TestStuckPodReason(t *testing.T) {
	ready := corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
		want   string
	}{
		{"ready", ready, ""},
		{"starting", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionCheckName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}}}, ""},
		{"unschedulable", corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable}}}, "is unschedulable"},
		{"unschedulable with the scheduler's reason", corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/2 nodes are available: 2 node(s) had untolerated taint {h383: x}."}}},
			"is unschedulable: 0/2 nodes are available: 2 node(s) had untolerated taint {h383: x}."},
		{"failed check", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionCheckName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}},
			"init container check-volume-permissions is waiting (CrashLoopBackOff)"},
		{"failed check before its next start", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionCheckName, RestartCount: 1,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}}},
			"init container check-volume-permissions is waiting (CrashLoopBackOff)"},
		{"check that passed later", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionCheckName, RestartCount: 1,
			State:                corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}}}, ""},
		{"first failure, which Kubernetes repeats at once", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionCheckName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}}}, ""},
		{"main container", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "be",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}}}}},
			"container be is waiting (CreateContainerConfigError)"},
	} {
		pod := &corev1.Pod{Status: tc.status}
		if got := stuckPodReason(pod); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	terminating := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: ptr.To(metav1.Now())}, Status: corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{Name: "be", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}}
	if got := stuckPodReason(terminating); got != "" {
		t.Errorf("a terminating Pod is reported as stuck: %q", got)
	}
}

// Without a migration, the status names the Pods that cannot use their claims,
// and says how to resolve that.
func TestReadMigrationStatusWithoutAMigration(t *testing.T) {
	const failed = " init container check-volume-permissions is waiting (CrashLoopBackOff)"
	const hint = ": 10001:10001 cannot use some files on the PVCs (see the log of check-volume-permissions). Grant the access. The check runs again by itself. "
	w := newComponent(t, 10001, 2)
	w.kept(0)
	w.kept(1)
	w.must(w.reconcile())
	w.start(0, 1)
	for _, tc := range []struct {
		what          string
		first, second bool
		want          []string
	}{
		{what: "ready", first: true, second: true},
		{what: "one Pod", first: true,
			want: []string{"Pod doris-be-1" + failed + hint + "If you do not need the data on the PVCs of this Pod, you can instead delete these PVCs and then the Pod"}},
		{what: "all Pods",
			want: []string{"Pod doris-be-0" + failed + hint + "If an image that runs as root wrote the files, you can instead delete the cluster, which keeps the PVCs, " +
				"create it again with that image, and change the image when all Pods are ready. The Operator then changes the owner of the files", "Pod doris-be-1" + failed}},
	} {
		w.check(0, tc.first)
		w.check(1, tc.second)
		status, err := ReadMigrationStatus(context.Background(), w, w.owner, "doris-be")
		if err != nil || (status == nil) != (tc.want == nil) {
			t.Fatalf("%s: status=%+v err=%v", tc.what, status, err)
		}
		if status != nil && (status.Migrating || !slices.Equal(status.Waiting, tc.want)) {
			t.Errorf("%s: got %+v, want %q", tc.what, status, tc.want)
		}
	}
}

// A component without Pods has nothing to migrate, for example a suspended
// compute group.
func TestReadMigrationStatusWithoutPods(t *testing.T) {
	w := newComponent(t, 0, 1)
	w.must(w.reconcile())
	w.start(0)
	w.image("be:2", 10001)
	w.must(w.reconcile())
	for _, replicas := range []int32{1, 0} {
		w.scale(replicas)
		w.must(w.reconcile())
		if status, err := ReadMigrationStatus(context.Background(), w, w.owner, "doris-be"); err != nil || (status != nil) != (replicas != 0) {
			t.Errorf("%d replicas: status=%+v err=%v", replicas, status, err)
		}
	}
}

// A failed permission check tells how to resolve it. In VerifyOnly, files
// that the previous Pod wrote after the preparation are the common cause.
func TestReadMigrationStatusExplainsAFailedCheck(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		request *dorisv1.VolumePermissionMigration
		reason  string
		want    string
	}{
		{"VerifyOnly", direction(0, 10001), "CrashLoopBackOff",
			"init container check-volume-permissions is waiting (CrashLoopBackOff): 10001:10001 cannot use some files on the PVCs (see the log of check-volume-permissions). Prepare the PVCs again, including the files that the previous Pod wrote after the preparation. The check runs again by itself, or delete the Pod to retry at once"},
		{"Auto", nil, "CrashLoopBackOff",
			"init container check-volume-permissions is waiting (CrashLoopBackOff): 10001:10001 cannot use some files on the PVCs (see the log of check-volume-permissions). The repair changes only dedicated PVCs that were made for this cluster, and storage that maps root to another user can refuse it. Grant the access, or prepare the PVCs and declare VerifyOnly. The check runs again by itself"},
		{"image pull", direction(0, 10001), "ImagePullBackOff", "init container check-volume-permissions is waiting (ImagePullBackOff)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, live, desired, c, pods := migrationFixture(t, 2)
			applied := desired.DeepCopy()
			if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, tc.request); err != nil {
				t.Fatal(err)
			}
			applyMigrationTemplate(t, c, live, applied, "target")
			for _, pod := range pods {
				if err := c.Delete(ctx, pod); err != nil {
					t.Fatal(err)
				}
				failed := pod.DeepCopy()
				failed.ResourceVersion, failed.UID = "", failed.UID+"-replacement"
				failed.Annotations = map[string]string{migrationAnnotation: oldToken(live)}
				if err := c.Create(ctx, failed); err != nil {
					t.Fatal(err)
				}
				failed.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: permissionCheckName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: tc.reason}}}}
				if err := c.Status().Update(ctx, failed); err != nil {
					t.Fatal(err)
				}
			}
			// Only the first Pod repeats the hint.
			status, err := ReadMigrationStatus(ctx, c, owner, live.Name)
			plain := "init container check-volume-permissions is waiting (" + tc.reason + ")"
			if err != nil || status == nil || len(status.Waiting) != 2 || status.Waiting[0] != "Pod doris-be-0 "+tc.want ||
				status.Waiting[1] != "Pod doris-be-1 "+plain {
				t.Fatalf("status=%+v err=%v", status, err)
			}
			if strings.Contains(status.Waiting[0], ";") {
				t.Fatal("the condition separates Pods with semicolons")
			}
		})
	}
}
