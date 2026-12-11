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
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// probeCluster is a fake API server whose probe Pods finish after a delay
// that each Pod chooses. It counts the probe Pods that exist, and admit can
// reject a new one.
type probeCluster struct {
	delay  func(*corev1.Pod) time.Duration
	admit  func(alive int) error
	mu     sync.Mutex
	start  map[string]time.Time
	alive  int
	most   int
	probes int
}

func (f *probeCluster) client(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	f.start = map[string]time.Time{}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.admit != nil {
				if err := f.admit(f.alive); err != nil {
					return err
				}
			}
			pod.UID = types.UID(pod.Name)
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			f.start[pod.Name] = time.Now()
			f.alive++
			f.probes++
			f.most = max(f.most, f.alive)
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				return nil
			}
			f.mu.Lock()
			started := f.start[pod.Name]
			f.mu.Unlock()
			if f.delay == nil || time.Since(started) >= f.delay(pod) {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: pod.Spec.Containers[0].Name,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: pod.Labels["order"]}}}}
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*corev1.Pod); ok {
				f.mu.Lock()
				f.alive--
				f.mu.Unlock()
			}
			return nil
		},
	}).Build()
}

func readyNodes(names ...string) []client.Object {
	var nodes []client.Object
	for _, name := range names {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
	}
	return nodes
}

func pinnedNode(pod *corev1.Pod) string {
	return pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values[0]
}

var testBE = component{name: "spec.beSpec", namespace: "test", be: true, startupChecks: "enabled",
	template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "be", Image: "example/be"}}}}}

// The node probes run at the same time, and the report lists the nodes in
// order although the first node finishes last. No probe finishes before all
// of them exist, and in sequence they would take four seconds.
func TestNodeProbesRunInParallelAndKeepTheNodeOrder(t *testing.T) {
	cluster := &probeCluster{delay: func(pod *corev1.Pod) time.Duration {
		if pinnedNode(pod) == "node-0" {
			return 2 * time.Second
		}
		return time.Second
	}}
	probes := probeRunner{api: cluster.client(t, readyNodes("node-0", "node-1", "node-2")...), kube: kubefake.NewClientset(),
		timeout: 10 * time.Second, limits: newProbeLimits(defaultProbeConcurrency)}
	start := time.Now()
	var results report
	results.probeNodes(context.Background(), probes, testBE, false, "the administrator")
	elapsed := time.Since(start)
	var checks []string
	for _, result := range results {
		checks = append(checks, result.Check)
	}
	want := []string{"spec.beSpec node node-0", "spec.beSpec node node-1", "spec.beSpec node node-2"}
	if !reflect.DeepEqual(checks, want) || cluster.most != 3 || elapsed >= 3*time.Second {
		t.Fatalf("after %s with at most %d probe Pods: %+v", elapsed, cluster.most, results)
	}
}

// runIdentityProbes runs count probe Pods in parallel and reports each as a
// result in the order of the probes.
func runIdentityProbes(ctx context.Context, probes probeRunner, count int) report {
	var checks []func(*report)
	for i := range count {
		checks = append(checks, func(r *report) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Labels: map[string]string{"order": strconv.Itoa(i)}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "identity", Image: "example/be"}}}}
			err := probes.withProbePod(ctx, pod, "identity", func(_ *corev1.Pod, status corev1.ContainerStatus) error {
				r.add(passed, "probe", "%s", status.State.Terminated.Message)
				return nil
			})
			if err != nil {
				r.probeFailure("probe "+strconv.Itoa(i), err, false)
			}
		})
	}
	var results report
	results.parallel(checks...)
	return results
}

func TestProbePodsStayWithinTheConcurrencyLimit(t *testing.T) {
	cluster := &probeCluster{}
	probes := probeRunner{api: cluster.client(t), timeout: 10 * time.Second, limits: newProbeLimits(2)}
	results := runIdentityProbes(context.Background(), probes, 7)
	var got []string
	for _, result := range results {
		got = append(got, result.Status+" "+result.Message)
	}
	want := []string{"PASS 0", "PASS 1", "PASS 2", "PASS 3", "PASS 4", "PASS 5", "PASS 6"}
	if !reflect.DeepEqual(got, want) || cluster.most > 2 || cluster.alive != 0 {
		t.Fatalf("at most %d and finally %d probe Pods: %q", cluster.most, cluster.alive, got)
	}
}

func exceededQuotaError(name string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name,
		errors.New("exceeded quota: compute, requested: requests.cpu=1, used: requests.cpu=1, limited: requests.cpu=1"))
}

// A ResourceQuota that fits one probe Pod: the probes wait for each other
// instead of reporting the quota.
func TestProbesWaitForQuotaThatOtherProbesHold(t *testing.T) {
	cluster := &probeCluster{admit: func(alive int) error {
		if alive != 0 {
			return exceededQuotaError("probe")
		}
		return nil
	}}
	probes := probeRunner{api: cluster.client(t), timeout: 10 * time.Second, limits: newProbeLimits(4)}
	results := runIdentityProbes(context.Background(), probes, 4)
	for i, result := range results {
		if result.Status != passed || result.Message != strconv.Itoa(i) {
			t.Fatalf("a probe reported the quota that the other probes held: %+v", results)
		}
	}
	if cluster.most != 1 || cluster.probes != 4 {
		t.Fatalf("%d probe Pods, at most %d at once", cluster.probes, cluster.most)
	}

	// A quota that fits no probe Pod fails at once.
	cluster = &probeCluster{admit: func(int) error { return exceededQuotaError("probe") }}
	probes = probeRunner{api: cluster.client(t), timeout: 10 * time.Second, limits: newProbeLimits(4)}
	start := time.Now()
	results = runIdentityProbes(context.Background(), probes, 2)
	if elapsed := time.Since(start); elapsed > time.Second || len(results) != 2 || results[0].Status != pending ||
		!strings.Contains(results[0].Message, "create disposable *v1.Pod (Forbidden") {
		t.Fatalf("after %s: %+v", elapsed, results)
	}
}

// A probe that was still waiting for a slot when the run was canceled is not
// reported; the run reports the cancellation.
func TestProbesCanceledBeforeTheyStartAreNotReported(t *testing.T) {
	cluster := &probeCluster{delay: func(*corev1.Pod) time.Duration { return time.Minute }}
	probes := probeRunner{api: cluster.client(t, readyNodes("node-0", "node-1", "node-2")...), kube: kubefake.NewClientset(),
		timeout: time.Minute, limits: newProbeLimits(1)}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	var results report
	results.probeNodes(ctx, probes, testBE, false, "the administrator")
	if len(results) != 1 || results[0].Status != pending || !strings.Contains(results[0].Message, "context canceled") || cluster.probes != 1 {
		t.Fatalf("%d probe Pods: %+v", cluster.probes, results)
	}
}

func TestParallelChecksKeepTheirOrder(t *testing.T) {
	var checks []func(*report)
	for i := range 5 {
		checks = append(checks, func(r *report) {
			time.Sleep(time.Duration(5-i) * 20 * time.Millisecond)
			r.add(advice, fmt.Sprint(i), "first")
			r.add(advice, fmt.Sprint(i), "second")
		})
	}
	var results report
	results.add(passed, "before", "kept")
	results.parallel(checks...)
	var got []string
	for _, result := range results {
		got = append(got, result.Check+" "+result.Message)
	}
	want := []string{"before kept", "0 first", "0 second", "1 first", "1 second", "2 first", "2 second", "3 first", "3 second", "4 first", "4 second"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
}
