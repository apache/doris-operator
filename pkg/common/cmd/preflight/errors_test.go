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
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAPIReasonNamesTimeoutsCancellationAndMissingCRDs(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timed out"},
		{&url.Error{Op: "Get", URL: "https://api.example/api/v1/pods", Err: context.DeadlineExceeded}, "timed out"},
		{fmt.Errorf("client rate limiter Wait returned an error: %w", context.DeadlineExceeded), "timed out"},
		{context.Canceled, "canceled"},
		{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "doris.selectdb.com", Kind: "DorisCluster"}, SearchedVersions: []string{"v1"}},
			"the API server does not serve this kind; install the matching Doris CRDs"},
		{apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("sensitive admission detail")), "Forbidden"},
		{errors.New("dial tcp 127.0.0.1:6443: connection refused"), "transport or client error"},
	} {
		if got := apiReason(tc.err); got != tc.want {
			t.Errorf("apiReason(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestIdentityProbeFailureKeepsItsCause(t *testing.T) {
	probe := identityProbeError{fmt.Errorf("test/doris-preflight-1: %s (%s)", "read probe Pod (timed out)", "ContainerCreating")}
	var live report
	live.renderFailure("spec.beSpec template preparation", fmt.Errorf("target runtime identity for be:new: %w", probe))
	if len(live) != 1 || live[0].Status != pending ||
		!strings.HasSuffix(live[0].Message, "(probe: test/doris-preflight-1: read probe Pod (timed out) (ContainerCreating))") {
		t.Fatalf("a live probe failure must report its cause: %v", live)
	}
	var offline report
	offline.renderFailure("spec.beSpec template preparation", fmt.Errorf("target runtime identity for be:new: %w", errIdentityEvidence))
	if len(offline) != 1 || strings.Contains(offline[0].Message, "probe:") {
		t.Fatalf("without --probe the message stays the generic advice: %v", offline)
	}
}

func TestProbeStateUsesTheProbeContainer(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{
		{Name: "identity", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}}}}}
	if got := probeState(pod, "identity"); got != "ErrImagePull" {
		t.Fatalf("probeState = %q, want the identity container's waiting reason", got)
	}
}

func TestCleanupReportsFinalizersThatKeepAProbeObject(t *testing.T) {
	previous := cleanupTimeout
	cleanupTimeout = 500 * time.Millisecond
	defer func() { cleanupTimeout = previous }()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "doris-preflight-1", Namespace: "test", UID: "claim",
		Labels: map[string]string{probeRunLabel: "doris-preflight-1"}, Finalizers: []string{"kubernetes.io/pvc-protection"}}}
	c := fake.NewClientBuilder().WithObjects(pvc).Build()
	err := (probeRunner{api: c}).cleanup(context.Background(), pvc)
	var cleanup cleanupError
	if !errors.As(err, &cleanup) ||
		!strings.Contains(err.Error(), "(timed out; still terminating with finalizers kubernetes.io/pvc-protection)") {
		t.Fatalf("cleanup must report the finalizer that keeps the claim: %v", err)
	}
}

// A probe Pod that no node can take ends after a quarter of the timeout with
// the scheduler's reason, unless it waits for preemption or for a claim.
func TestProbeStopsWaitingForAnUnschedulablePod(t *testing.T) {
	const message = "0/3 nodes are available: 3 node(s) were unschedulable. preemption: 0/3 nodes are available: 3 Preemption is not helpful for scheduling."
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
		early  bool
	}{
		{"cordoned nodes", corev1.PodStatus{Phase: corev1.PodPending}, true},
		{"preemption", corev1.PodStatus{Phase: corev1.PodPending, NominatedNodeName: "worker"}, false},
		{"claim provisioning", corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available: pod has unbound immediate PersistentVolumeClaims."}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status.Conditions == nil {
				tc.status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: message}}
			}
			api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetUID("probe")
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if pod, ok := obj.(*corev1.Pod); ok {
						pod.Status = *tc.status.DeepCopy()
					}
					return nil
				},
			}).Build()
			probes := probeRunner{api: api, timeout: 2 * time.Second}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: "example/be"}}}}
			start := time.Now()
			_, _, err := probes.runPod(context.Background(), pod)
			elapsed := time.Since(start)
			early := err != nil && strings.Contains(err.Error(), ": could not be scheduled for 500ms: 0/3 nodes are available: 3 node(s) were unschedulable. (Unschedulable)")
			if early != tc.early || err == nil || strings.Contains(err.Error(), "preemption:") || tc.early && elapsed >= probes.timeout || !tc.early && elapsed < probes.timeout {
				t.Fatalf("after %s: %v", elapsed, err)
			}
		})
	}
}
