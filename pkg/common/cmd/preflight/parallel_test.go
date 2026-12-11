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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// probeCluster is a fake API server for probe objects. A probe Pod runs once
// the nodes have room for it and finishes after the time that run gives it.
// policy can reject any create, also a dry-run; admit and admitClaim can
// reject a new Pod or claim; and ack delays the answer to an admitted create:
// the API server charges the quota at admission but answers once it has
// stored the object.
type probeCluster struct {
	run        func(*corev1.Pod) time.Duration // nil: a probe finishes at once
	policy     func(client.Object) error
	admit      func(pods int) error
	admitClaim func(claims int) error
	ack        time.Duration
	capacity   int  // probe Pods that the nodes run at once; 0 means any number
	cordoned   bool // no node takes a probe Pod

	mu                     sync.Mutex
	order                  []string             // probe Pods that exist, oldest first
	started                map[string]time.Time // when a node started each probe Pod
	pods, mostPods, probes int
	claims, mostClaims     int
}

func (f *probeCluster) client(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	f.started = map[string]time.Time{}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			var options client.CreateOptions
			options.ApplyOptions(opts)
			if f.policy != nil {
				if err := f.policy(obj); err != nil {
					return err
				}
			}
			_, pod := obj.(*corev1.Pod)
			_, claim := obj.(*corev1.PersistentVolumeClaim)
			if len(options.DryRun) != 0 || !pod && !claim {
				return c.Create(ctx, obj, opts...)
			}
			if err := f.store(ctx, c, obj, pod, opts); err != nil {
				return err
			}
			time.Sleep(f.ack)
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok {
				f.observe(pod)
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			switch obj.(type) {
			case *corev1.Pod:
				f.order = slices.DeleteFunc(f.order, func(name string) bool { return name == obj.GetName() })
				f.pods--
			case *corev1.PersistentVolumeClaim:
				f.claims--
			}
			return nil
		},
	}).Build()
}

func (f *probeCluster) store(ctx context.Context, c client.WithWatch, obj client.Object, pod bool, opts []client.CreateOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pod && f.admit != nil {
		if err := f.admit(f.pods); err != nil {
			return err
		}
	}
	if !pod && f.admitClaim != nil {
		if err := f.admitClaim(f.claims); err != nil {
			return err
		}
	}
	obj.SetUID(types.UID(obj.GetName()))
	if err := c.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if pod {
		f.order = append(f.order, obj.GetName())
		f.pods++
		f.probes++
		f.mostPods = max(f.mostPods, f.pods)
	} else {
		f.claims++
		f.mostClaims = max(f.mostClaims, f.claims)
	}
	return nil
}

// observe sets the status that a probe Pod has now.
func (f *probeCluster) observe(pod *corev1.Pod) {
	f.mu.Lock()
	index := slices.Index(f.order, pod.Name)
	runs := !f.cordoned && index >= 0 && (f.capacity == 0 || index < f.capacity)
	if runs && f.started[pod.Name].IsZero() {
		f.started[pod.Name] = time.Now()
	}
	started := f.started[pod.Name]
	f.mu.Unlock()
	if !runs {
		message := "0/1 nodes are available: 1 Insufficient cpu. preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod."
		if f.cordoned {
			message = "0/1 nodes are available: 1 node(s) were unschedulable. preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling."
		}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: message}}
		return
	}
	pod.Spec.NodeName = "worker"
	if f.run == nil || time.Since(started) >= f.run(pod) {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: pod.Spec.Containers[0].Name,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: pod.Labels["order"]}}}}
	}
}

// fastPolls makes probes read their Pods ten times a second.
func fastPolls(t *testing.T) {
	previous := probePollInterval
	probePollInterval = 100 * time.Millisecond
	t.Cleanup(func() { probePollInterval = previous })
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
// of them exist, and in sequence they would take two seconds.
func TestNodeProbesRunInParallelAndKeepTheNodeOrder(t *testing.T) {
	fastPolls(t)
	cluster := &probeCluster{run: func(pod *corev1.Pod) time.Duration {
		if pinnedNode(pod) == "node-0" {
			return time.Second
		}
		return 500 * time.Millisecond
	}}
	probes := probeRunner{api: cluster.client(t, readyNodes("node-0", "node-1", "node-2")...), kube: kubefake.NewClientset(),
		timeout: 10 * time.Second, pods: newProbeLimits(defaultProbeConcurrency)}
	start := time.Now()
	var results report
	results.probeNodes(context.Background(), probes, testBE, false, "the administrator")
	elapsed := time.Since(start)
	var checks []string
	for _, result := range results {
		checks = append(checks, result.Check)
	}
	want := []string{"spec.beSpec node node-0", "spec.beSpec node node-1", "spec.beSpec node node-2"}
	if !reflect.DeepEqual(checks, want) || cluster.mostPods != 3 || elapsed >= 1800*time.Millisecond {
		t.Fatalf("after %s with at most %d probe Pods: %+v", elapsed, cluster.mostPods, results)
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

func statuses(results report) []string {
	var got []string
	for _, result := range results {
		got = append(got, result.Status+" "+result.Message)
	}
	return got
}

func TestProbePodsStayWithinTheConcurrencyLimit(t *testing.T) {
	cluster := &probeCluster{}
	probes := probeRunner{api: cluster.client(t), timeout: 10 * time.Second, pods: newProbeLimits(2)}
	got := statuses(runIdentityProbes(context.Background(), probes, 7))
	want := []string{"PASS 0", "PASS 1", "PASS 2", "PASS 3", "PASS 4", "PASS 5", "PASS 6"}
	if !reflect.DeepEqual(got, want) || cluster.mostPods > 2 || cluster.pods != 0 {
		t.Fatalf("at most %d and finally %d probe Pods: %q", cluster.mostPods, cluster.pods, got)
	}
}

func exceededQuotaError(resource string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "probe",
		errors.New("exceeded quota: compute, requested: requests.cpu=1, used: requests.cpu=1, limited: requests.cpu=1"))
}

// A ResourceQuota that fits one probe Pod: the probes wait for each other
// instead of reporting the quota, also while the admitted create of another
// probe has not returned yet.
func TestProbesWaitForQuotaThatOtherProbesHold(t *testing.T) {
	cluster := &probeCluster{ack: 100 * time.Millisecond, admit: func(pods int) error {
		if pods != 0 {
			return exceededQuotaError("pods")
		}
		return nil
	}}
	probes := probeRunner{api: cluster.client(t), timeout: 10 * time.Second, pods: newProbeLimits(4)}
	got := statuses(runIdentityProbes(context.Background(), probes, 4))
	if want := []string{"PASS 0", "PASS 1", "PASS 2", "PASS 3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a probe reported the quota that another probe held: %q", got)
	}
	if cluster.mostPods != 1 || cluster.probes != 4 {
		t.Fatalf("%d probe Pods, at most %d at once", cluster.probes, cluster.mostPods)
	}

	// A quota that fits no probe Pod fails without waiting for the timeout.
	cluster = &probeCluster{ack: 100 * time.Millisecond, admit: func(int) error { return exceededQuotaError("pods") }}
	probes = probeRunner{api: cluster.client(t), timeout: 10 * time.Second, pods: newProbeLimits(4)}
	start := time.Now()
	results := runIdentityProbes(context.Background(), probes, 2)
	if elapsed := time.Since(start); elapsed > 3*time.Second || len(results) != 2 || results[0].Status != pending ||
		!strings.Contains(results[0].Message, "create disposable *v1.Pod (Forbidden") {
		t.Fatalf("after %s: %+v", elapsed, results)
	}
}

// Probe Pods keep the requests of their component, so the nodes can be full
// of other probe Pods of the run. An unschedulable probe Pod waits for them,
// but still ends early when no node takes any probe Pod.
func TestUnschedulableProbeWaitsForTheProbesThatRun(t *testing.T) {
	fastPolls(t)
	cluster := &probeCluster{capacity: 1, run: func(*corev1.Pod) time.Duration { return 2 * time.Second }}
	probes := probeRunner{api: cluster.client(t), timeout: 6 * time.Second, pods: newProbeLimits(2)}
	if got := statuses(runIdentityProbes(context.Background(), probes, 2)); !reflect.DeepEqual(got, []string{"PASS 0", "PASS 1"}) {
		t.Fatalf("a probe ended while another probe held the node: %q", got)
	}

	cluster = &probeCluster{cordoned: true}
	probes = probeRunner{api: cluster.client(t), timeout: 2 * time.Second, pods: newProbeLimits(2)}
	start := time.Now()
	results := runIdentityProbes(context.Background(), probes, 2)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond || len(results) != 2 ||
		!strings.Contains(results[1].Message, "could not be scheduled for 500ms: 0/1 nodes are available: 1 node(s) were unschedulable.") {
		t.Fatalf("after %s: %+v", elapsed, results)
	}
}

// The disposable claims of the volume probes have their own limit, and a
// claim that a ResourceQuota rejects waits for the other claims.
func TestDisposableClaimsStayWithinTheirLimit(t *testing.T) {
	be := testBE
	for i := range 3 {
		be.claims = append(be.claims, corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("data%d", i)},
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("test"), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}}}})
	}
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Provisioner: "example.com/csi",
		ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
	check := func(cluster *probeCluster, claims int) report {
		probes := probeRunner{api: cluster.client(t, class), kube: kubefake.NewClientset(), timeout: 10 * time.Second,
			pods: newProbeLimits(4), claims: newProbeLimits(claims)}
		var checks []func(*report)
		for _, claim := range be.claims {
			checks = append(checks, func(r *report) { r.checkVolume(context.Background(), probes, be, claim) })
		}
		var results report
		results.parallel(checks...)
		return results
	}
	cluster := &probeCluster{run: func(*corev1.Pod) time.Duration { return 300 * time.Millisecond }}
	results := check(cluster, 2)
	if cluster.mostClaims != 2 || cluster.claims != 0 || len(results) != 3 ||
		!strings.Contains(results[2].Message, "identity probe did not return a numeric UID/GID") {
		t.Fatalf("at most %d and finally %d claims: %+v", cluster.mostClaims, cluster.claims, results)
	}

	cluster = &probeCluster{ack: 100 * time.Millisecond, admitClaim: func(claims int) error {
		if claims != 0 {
			return exceededQuotaError("persistentvolumeclaims")
		}
		return nil
	}}
	results = check(cluster, 3)
	// Each probe got its claim and wrote to it; the fake logs are no UID/GID.
	for _, result := range results {
		if !strings.Contains(result.Message, "identity probe did not return a numeric UID/GID") {
			t.Fatalf("a claim reported the quota that another claim held: %+v", results)
		}
	}
	if cluster.mostClaims != 1 || len(results) != 3 {
		t.Fatalf("at most %d claims: %+v", cluster.mostClaims, results)
	}
}

// The components are checked in parallel with live probes, and the report
// keeps their order although the probes of the last component finish first.
func TestComponentChecksRunInParallelAndKeepTheirOrder(t *testing.T) {
	fastPolls(t)
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec:
    image: example/fe
    replicas: 1
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
  beSpec:
    image: example/be
    replicas: 1
    systemInitMode: NodePrepared
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
    persistentVolumes:
    - name: data
      mountPath: /opt/apache-doris/be/storage
      persistentVolumeClaimSpec:
        storageClassName: test
        accessModes: [ReadWriteOnce]
        resources: {requests: {storage: 10Gi}}
`))
	if err != nil {
		t.Fatal(err)
	}
	cluster := &probeCluster{run: func(pod *corev1.Pod) time.Duration {
		if strings.HasPrefix(pod.Spec.Containers[0].Image, "example/fe") {
			return 600 * time.Millisecond
		}
		return 100 * time.Millisecond
	}}
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Provisioner: "example.com/csi",
		ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
	api := cluster.client(t, append(readyNodes("node-0", "node-1"), class)...)
	components, _, err := buildComponents(context.Background(), &templateClient{Client: api}, m.object)
	if err != nil {
		t.Fatal(err)
	}
	probes := probeRunner{api: api, kube: kubefake.NewClientset(), timeout: 10 * time.Second,
		pods: newProbeLimits(defaultProbeConcurrency), claims: newProbeLimits(defaultProbeConcurrency)}
	var results report
	results.checkComponents(context.Background(), probes, components, nil, nil, options{probe: true}, true, false, "the administrator")
	var sections []string
	for _, result := range results {
		section, _, _ := strings.Cut(result.Check, " ")
		if len(sections) == 0 || sections[len(sections)-1] != section {
			sections = append(sections, section)
		}
	}
	if !reflect.DeepEqual(sections, []string{"spec.feSpec", "spec.beSpec"}) || cluster.probes < 5 || cluster.pods != 0 || cluster.claims != 0 {
		t.Fatalf("sections %q after %d probe Pods: %+v", sections, cluster.probes, results)
	}
	for _, want := range []string{"spec.feSpec image identity", "spec.beSpec node node-0", "spec.beSpec node node-1", "spec.beSpec volume data"} {
		if !slices.ContainsFunc(results, func(f finding) bool { return f.Check == want }) {
			t.Fatalf("missing %s: %+v", want, results)
		}
	}
}

// A probe that was still waiting for a slot when the run was canceled is not
// reported; the run reports the cancellation.
func TestProbesCanceledBeforeTheyStartAreNotReported(t *testing.T) {
	cluster := &probeCluster{run: func(*corev1.Pod) time.Duration { return time.Minute }}
	probes := probeRunner{api: cluster.client(t, readyNodes("node-0", "node-1", "node-2")...), kube: kubefake.NewClientset(),
		timeout: time.Minute, pods: newProbeLimits(1)}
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
