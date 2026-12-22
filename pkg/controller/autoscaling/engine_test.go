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

package autoscaling

import (
	"context"
	"fmt"
	"k8s.io/client-go/tools/record"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dd "github.com/apache/doris-operator/api/disaggregated/v1"
	dc "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	app "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func policy() *api.Policy {
	q := resource.MustParse("8")
	return &api.Policy{MinReplicas: 1, MaxReplicas: 6, Metrics: []v2.MetricSpec{{Type: v2.ExternalMetricSourceType, External: &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{Name: "demand", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"cluster": "test", "pool": "cn"}}},
		Target: v2.MetricTarget{Type: v2.AverageValueMetricType, AverageValue: &q},
	}}}}
}

func TestPolicyBoundaries(t *testing.T) {
	p := policy()
	if mode(p) != api.Observe || step(p, 4, 2) != 4 || step(p, 2, 6) != 3 {
		t.Fatal("unsafe policy defaults")
	}
	p.ScaleIn.Enabled = true
	if step(p, 4, 2) != 3 || step(p, 1, 0) != 1 {
		t.Fatal("scale-in must be one step")
	}
	p.Behavior = &v2.HorizontalPodAutoscalerBehavior{ScaleDown: &v2.HPAScalingRules{SelectPolicy: ptr.To(v2.DisabledPolicySelect)}}
	if step(p, 4, 2) != 4 {
		t.Fatal("disabled direction bypassed")
	}
	for name, mutate := range map[string]func(*api.Policy){
		"zero":            func(p *api.Policy) { p.MinReplicas = 0 },
		"invalid range":   func(p *api.Policy) { p.MaxReplicas = 0 },
		"missing metrics": func(p *api.Policy) { p.Metrics = nil },
		"foreign cluster": func(p *api.Policy) { p.Metrics[0].External.Metric.Selector.MatchLabels["cluster"] = "other" },
		"unknown source":  func(p *api.Policy) { p.Metrics[0].Type = "Unknown" },
		"empty target":    func(p *api.Policy) { p.Metrics[0].External.Target.AverageValue = nil },
		"mixed sources":   func(p *api.Policy) { p.Metrics[0].Resource = &v2.ResourceMetricSource{} },
		"no warmup on cn": func(p *api.Policy) { p.Warmup = &api.Warmup{Mode: "Explicit"} },
		"window":          func(p *api.Policy) { p.Behavior.ScaleDown.StabilizationWindowSeconds = ptr.To(int32(3601)) },
	} {
		bad := p.DeepCopy()
		mutate(bad)
		if Validate(bad, "cn", "test", "") == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if err := Validate(p, "cn", "test", ""); err != nil {
		t.Fatal(err)
	}
}

type recordingExecutor struct{ calls int }

func (x *recordingExecutor) Inspect(_ context.Context, p *Pool) error {
	p.Status.ServingReplicas = *p.STS.Spec.Replicas
	p.Last = &mysql.Backend{BackendID: "42", Host: "pod", HeartbeatPort: 9050}
	p.CheckShrink = func() error { return nil }
	if a := p.Status.Action; a != nil && a.Stage == "Verifying" {
		p.Stage("Completed")
	}
	return nil
}
func (x *recordingExecutor) Advance(_ context.Context, p *Pool, approved bool) error {
	if approved {
		x.calls++
		p.Stage("Decommissioning")
	}
	return nil
}

func testPool(t *testing.T) (*Engine, *dc.DorisCluster, *app.StatefulSet) {
	t.Helper()
	owner := &dc.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns", UID: "cluster", Generation: 1}}
	owner.Spec.CnSpec = &dc.CnSpec{BaseSpec: dc.BaseSpec{Replicas: ptr.To(int32(4))}, Elasticity: policy()}
	owner.Status.Conditions = []metav1.Condition{{Type: "Reconciled", Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	labels := map[string]string{dc.ComponentLabelKey: "cn", "test": "one"}
	st := &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-cn", Namespace: "ns", UID: "workload", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, dc.GroupVersion.WithKind("DorisCluster"))}},
		Spec:   app.StatefulSetSpec{Replicas: ptr.To(int32(4)), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: core.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}}},
		Status: app.StatefulSetStatus{Replicas: 4, ReadyReplicas: 4, UpdatedReplicas: 4}}
	objs := []client.Object{owner, st}
	for i := 0; i < 4; i++ {
		name := fmt.Sprintf("test-cn-%d", i)
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name), Labels: labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, app.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec:   core.PodSpec{Containers: []core.Container{{Name: "cn"}}},
			Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "cn", Ready: true, ContainerID: name, State: core.ContainerState{Running: &core.ContainerStateRunning{}}}}}}
		objs = append(objs, pod)
	}
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{scheme.AddToScheme, dc.AddToScheme, dd.AddToScheme, api.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(owner, &api.DorisScaleTarget{}, &v2.HorizontalPodAutoscaler{}).
		WithIndex(&core.Event{}, "involvedObject.kind", func(o client.Object) []string { return []string{o.(*core.Event).InvolvedObject.Kind} }).
		WithIndex(&core.Event{}, "involvedObject.name", func(o client.Object) []string { return []string{o.(*core.Event).InvolvedObject.Name} }).
		Build()
	return &Engine{Client: c, executor: &recordingExecutor{}}, owner, st
}

func TestObserveTakeoverOneStepAndRelease(t *testing.T) {
	ctx := context.Background()
	e, owner, st := testPool(t)
	demand := 16
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/external.metrics.k8s.io/v1beta1/namespaces/ns/demand" || r.URL.Query().Get("labelSelector") != "cluster=test,pool=cn" {
			t.Error(r.URL)
		}
		fmt.Fprintf(w, `{"items":[{"timestamp":"%s","value":"%d"}]}`, time.Now().Add(2*time.Second).UTC().Format(time.RFC3339), demand)
	}))
	defer server.Close()
	e.metrics = metricReader{server.URL, server.Client()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func() *api.PoolStatus {
		t.Helper()
		var live dc.DorisCluster
		must(e.Get(ctx, client.ObjectKeyFromObject(owner), &live))
		*owner = live
		_, err := e.Sync(ctx, owner)
		must(err)
		return Find(owner.Status.Elasticity, "cn")
	}
	update := func() { must(e.Update(ctx, owner)) }
	recommend := func(n int32) {
		t.Helper()
		k := client.ObjectKey{Namespace: "ns", Name: Find(owner.Status.Elasticity, "cn").TargetName}
		var target api.DorisScaleTarget
		must(e.Get(ctx, k, &target))
		if target.Status.Replicas != 4 || target.Status.Selector == "" {
			t.Fatalf("bad scale status: %+v", target.Status)
		}
		target.Spec.Replicas = n
		must(e.Update(ctx, &target))
		var h v2.HorizontalPodAutoscaler
		must(e.Get(ctx, k, &h))
		if h.Spec.ScaleTargetRef.Kind != "DorisScaleTarget" || h.Spec.ScaleTargetRef.Name != k.Name {
			t.Fatal(h.Spec)
		}
		h.Status.DesiredReplicas = n
		h.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.AbleToScale, Status: core.ConditionTrue}, {Type: v2.ScalingActive, Status: core.ConditionTrue}}
		must(e.Status().Update(ctx, &h))
	}
	if s := run(); s.Phase != "Observing" {
		t.Fatalf("observe %+v", s)
	}
	recommend(2)
	if s := run(); s.Action != nil || s.CommittedReplicas != 0 || s.RecommendedReplicas != 2 {
		t.Fatalf("observe changed count %+v", s)
	}
	owner.Spec.CnSpec.Elasticity.Mode = api.Auto
	owner.Spec.CnSpec.Elasticity.ScaleIn.Enabled = true
	update()
	for i := 0; i < 4; i++ {
		run()
	}
	must(e.Get(ctx, client.ObjectKeyFromObject(st), st))
	if !Matches(st, owner, "cn") || st.Spec.Template.Annotations[Marker] != "" {
		t.Fatalf("bad takeover %v %+v", st.Annotations, owner.Status.Elasticity)
	}
	recommend(2)
	s := run()
	if s.Action == nil || s.Action.From != 4 || s.Action.To != 3 || s.Action.Ordinal != 3 || s.Action.Stage != "Planned" {
		t.Fatalf("plan %+v", s)
	}
	if s = run(); s.Action == nil || s.Action.Stage != "Draining" {
		t.Fatalf("step %+v", s)
	}
	if s = run(); s.Action.Stage != "Decommissioning" {
		t.Fatalf("not submitted: %+v", s)
	}
	recommend(5)
	demand = 40
	if s = run(); s.Action.To != 3 || s.RecommendedReplicas != 5 || *Effective(owner.Status.Elasticity, "cn", nil) != 4 {
		t.Fatal("in-flight step changed")
	}
	if e.executor.(*recordingExecutor).calls != 1 {
		t.Fatal("duplicate submission")
	}
	// Simulate a restart after the component's final replica patch.
	st.Spec.Replicas = ptr.To(int32(3))
	must(e.Update(ctx, st))
	st.Status.Replicas, st.Status.ReadyReplicas, st.Status.UpdatedReplicas = 3, 3, 3
	must(e.Status().Update(ctx, st))
	must(e.Delete(ctx, &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "test-cn-3"}}))
	if s = run(); s.Phase != "CoolingDown" || s.CommittedReplicas != 3 || s.Action != nil || s.NextActionAt == nil {
		t.Fatalf("recovery %+v", s)
	}
	if s = run(); s.Action != nil || s.Phase != "CoolingDown" {
		t.Fatalf("ignored cooldown %+v", s)
	}
	if *owner.Spec.CnSpec.Replicas != 4 {
		t.Fatal("bootstrap replicas overwritten")
	}
	owner.Spec.CnSpec.Elasticity = nil
	update()
	if s = run(); s.Reason != "ReleaseBlocked" || *Effective(owner.Status.Elasticity, "cn", nil) != 3 {
		t.Fatalf("lost ownership %+v", s)
	}
	owner.Spec.CnSpec.Elasticity = policy()
	owner.Spec.CnSpec.Elasticity.Mode = api.Paused
	owner.Spec.CnSpec.Replicas = ptr.To(int32(3))
	update()
	if s = run(); !s.ReleaseReady {
		t.Fatalf("pause %+v", s)
	}
	owner.Spec.CnSpec.Elasticity = nil
	update()
	run()
	if s = run(); s != nil {
		t.Fatalf("not released %+v", s)
	}
	var released app.StatefulSet
	must(e.Get(ctx, client.ObjectKeyFromObject(st), &released))
	if released.Annotations[Marker] != "" || *released.Spec.Replicas != 3 {
		t.Fatal("release changed count or kept marker")
	}
}

func TestSelectorIsolation(t *testing.T) {
	e, owner, _ := testPool(t)
	ctx := context.Background()
	foreign := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-be-0", Namespace: "ns", Labels: map[string]string{dc.ComponentLabelKey: "cn", "test": "one"}}}
	if err := e.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Sync(ctx, owner); err != nil {
		t.Fatal(err)
	}
	s := Find(owner.Status.Elasticity, "cn")
	if s.Phase != "Blocked" || s.TargetName != "" || s.HPAName != "" {
		t.Fatalf("foreign pod selected %+v", s)
	}
}

func TestDrainRequiresEveryCounter(t *testing.T) {
	for _, bad := range []string{"", "wal_total_count : 0", "wal_total_count: 0", "wal_total_count: 0\nfragment_executing_count: 1", "fragment_executing_count: 0\nwal_total_count: NaN"} {
		if _, err := readCounters(strings.NewReader(bad), true, "wal_total_count", "fragment_executing_count"); err == nil {
			t.Error(bad)
		}
	}
	if _, err := readCounters(strings.NewReader("fragment_executing_count : 0\r\nwal_total_count : 0\r\n"), true, "wal_total_count", "fragment_executing_count"); err != nil {
		t.Fatal(err)
	}
}

func TestScaleUpChangesOnlyCountAndRejectsStaleParent(t *testing.T) {
	ctx := context.Background()
	e, c, st := testPool(t)
	s := &api.Status{Pools: []api.PoolStatus{{Key: "cn", CommittedReplicas: 4, WorkloadUID: st.UID, Action: &api.Action{Stage: "Adding", From: 4, To: 5}}}}
	st.Annotations = map[string]string{Marker: "cluster/cn", "unrelated": "keep"}
	if err := e.Update(ctx, st); err != nil {
		t.Fatal(err)
	}
	desired := st.DeepCopy()
	desired.Spec.Replicas = Effective(s, "cn", nil)
	desired.Spec.Template.Labels["unrelated"] = "do not apply"
	stale := c.DeepCopy()
	stale.ResourceVersion = "stale"
	if _, err := ReconcileCount(ctx, e.Client, e.Client, stale, desired, st, "cn", s); err == nil {
		t.Fatal("accepted stale parent")
	}
	if done, err := ReconcileCount(ctx, e.Client, e.Client, c, desired, st, "cn", s); !done || err != nil {
		t.Fatalf("%v %v", done, err)
	}
	var after app.StatefulSet
	if err := e.Get(ctx, client.ObjectKeyFromObject(st), &after); err != nil {
		t.Fatal(err)
	}
	if *after.Spec.Replicas != 5 || after.Annotations["unrelated"] != "keep" || after.Spec.Template.Labels["unrelated"] != "" {
		t.Fatal("unexpected template or metadata update")
	}
	desired.Spec.Replicas = ptr.To(int32(1))
	if done, err := ReconcileCount(ctx, e.Client, e.Client, c, desired, &after, "cn", nil); !done || err != nil {
		t.Fatal("marker alone must block manual application")
	}
}

func TestMetricRecheckRejectsMissingStaleAndRebound(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		value string
		age   time.Duration
		valid bool
	}{{"16", 0, true}, {"24", 0, true}, {"32", 0, false}, {"16", time.Minute, false}, {"", 0, false}} {
		e, c, st := testPool(t)
		now := time.Now()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if test.value == "" {
				fmt.Fprint(w, `{"items":[]}`)
				return
			}
			fmt.Fprintf(w, `{"items":[{"timestamp":"%s","value":"%s"}]}`, now.Add(-test.age).UTC().Format(time.RFC3339), test.value)
		}))
		e.metrics = metricReader{server.URL, server.Client()}
		threshold := metav1.NewTime(now.Add(-30 * time.Second))
		p := Pool{Client: e.Client, Owner: c, STS: st, Status: &api.PoolStatus{Key: "cn", CommittedReplicas: 4, SampleAfter: &threshold}, Policy: policy(), engine: e, now: now}
		if err := p.readPods(ctx); err != nil {
			t.Fatal(err)
		}
		err := p.verifyMetrics(ctx, 3)
		server.Close()
		if (err == nil) != test.valid {
			t.Errorf("%+v: %v", test, err)
		}
	}
}

func TestIdentityAndWarmup(t *testing.T) {
	owner := &dd.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{UID: "uid", Name: "c"}}
	p := Pool{Owner: owner, Status: &api.PoolStatus{Key: "cg/a_b"}}
	first := p.childKey()
	p.Status.Key = "cg/a-b"
	if first == p.childKey() {
		t.Fatal("normalized keys collided")
	}
	query, err := warmupSQL("bi", api.Table{Database: "sales", Table: "orders", Partition: "today"})
	if err != nil || !strings.Contains(query, "PARTITION `today`") {
		t.Fatal(query, err)
	}
	if _, err := warmupSQL("bi", api.Table{Database: "sales", Table: "orders", Partition: "x; drop table t"}); err == nil {
		t.Fatal("accepted SQL text")
	}
}

func TestBEProbeRequestsBRPCConsoleOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			fmt.Fprint(w, "doris_be_streaming_load_current_processing 0\ndoris_be_load_channel_count 0\ndoris_be_streaming_load_requests_total 7\n")
			return
		}
		if r.URL.Query().Get("console") != "1" {
			fmt.Fprint(w, "<html></html>")
			return
		}
		fmt.Fprintf(w, "%s : 0\r\n", strings.TrimPrefix(r.URL.Path, "/vars/"))
	}))
	defer server.Close()
	host, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	pod := &core.Pod{Status: core.PodStatus{PodIP: host}}
	be := &mysql.Backend{Status: `{"currentFragmentNum":0,"isLoadDisabled":false,"isQueryDisabled":false}`, HttpPort: port, BrpcPort: port}
	if loads, err := checkDrain(context.Background(), pod, be, true); err != nil || loads != 7 {
		t.Fatal(loads, err)
	}
}

// While the HPA keeps a recommendation on purpose (stabilization window or
// rate policy), fresh samples that do not support the step are a normal wait;
// without such a reason the disagreement blocks the pool.
func TestHPAHoldIsAWaitNotABlock(t *testing.T) {
	ctx := context.Background()
	e, owner, _ := testPool(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 16 over 4 members with a target average of 8 supports 2 members, not 5.
		fmt.Fprintf(w, `{"items":[{"timestamp":"%s","value":"16"}]}`, time.Now().Add(2*time.Second).UTC().Format(time.RFC3339))
	}))
	defer server.Close()
	e.metrics = metricReader{server.URL, server.Client()}
	run := func() *api.PoolStatus {
		t.Helper()
		var live dc.DorisCluster
		if err := e.Get(ctx, client.ObjectKeyFromObject(owner), &live); err != nil {
			t.Fatal(err)
		}
		*owner = live
		if _, err := e.Sync(ctx, owner); err != nil {
			t.Fatal(err)
		}
		return Find(owner.Status.Elasticity, "cn")
	}
	recommend := func(n int32, reason string) {
		t.Helper()
		k := client.ObjectKey{Namespace: "ns", Name: Find(owner.Status.Elasticity, "cn").TargetName}
		var target api.DorisScaleTarget
		if err := e.Get(ctx, k, &target); err != nil {
			t.Fatal(err)
		}
		target.Spec.Replicas = n
		if err := e.Update(ctx, &target); err != nil {
			t.Fatal(err)
		}
		var h v2.HorizontalPodAutoscaler
		if err := e.Get(ctx, k, &h); err != nil {
			t.Fatal(err)
		}
		h.Status.DesiredReplicas = n
		h.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.AbleToScale, Status: core.ConditionTrue, Reason: reason, Message: "held by the test"},
			{Type: v2.ScalingActive, Status: core.ConditionTrue}}
		if err := e.Status().Update(ctx, &h); err != nil {
			t.Fatal(err)
		}
	}
	if s := run(); s.Phase != "Observing" {
		t.Fatalf("observe %+v", s)
	}
	recommend(5, "ScaleDownStabilized")
	if s := run(); s.Phase != "Observing" || s.Reason != "WaitingForMetrics" || !strings.Contains(s.Message, "the HPA still recommends 5 replicas (ScaleDownStabilized: held by the test)") ||
		!strings.Contains(s.Message, "fresh samples do not support this step") {
		t.Fatalf("a held recommendation blocked the pool: %+v", s)
	}
	recommend(5, "ReadyForNewScale")
	// The HPA may not have synced the condition that explains its
	// recommendation yet, so the first passes wait.
	if s := run(); s.Phase != "Observing" || s.Reason != "WaitingForMetrics" || !strings.Contains(s.Message, "waiting up to 45s for the HPA to report") {
		t.Fatalf("a fresh disagreement blocked at once: %+v", s)
	}
	e.memo[string(owner.UID)+"/cn"].disagreeSince = time.Now().Add(-hpaGrace)
	if s := run(); s.Phase != "Blocked" || s.Reason != "WaitingForMetrics" || !strings.Contains(s.Message, "fresh samples do not support this step") {
		t.Fatalf("a real disagreement did not block: %+v", s)
	}
	// A mode change never keeps the Blocked phase of the old mode while the
	// old HPA and target are removed.
	owner.Spec.CnSpec.Elasticity.Mode = api.Auto
	if err := e.Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if s := run(); s.Phase != "SwitchingMode" || !strings.Contains(s.Message, "switching from Observe to Auto") {
		t.Fatalf("mode change: %+v", s)
	}
}

// Counts in messages use the matching noun.
func TestReplicaCountWording(t *testing.T) {
	if got := replicaCount(1); got != "1 replica" {
		t.Fatalf("got %q", got)
	}
	if got := replicaCount(3); got != "3 replicas" {
		t.Fatalf("got %q", got)
	}
}

// A pool that stays above the recommendation because scale-in is disabled
// says so.
func TestDisabledScaleInIsExplained(t *testing.T) {
	ctx := context.Background()
	e, owner, _ := testPool(t)
	run := func() *api.PoolStatus {
		t.Helper()
		if err := e.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Sync(ctx, owner); err != nil {
			t.Fatal(err)
		}
		return Find(owner.Status.Elasticity, "cn")
	}
	run()
	k := client.ObjectKey{Namespace: "ns", Name: Find(owner.Status.Elasticity, "cn").TargetName}
	var target api.DorisScaleTarget
	if err := e.Get(ctx, k, &target); err != nil {
		t.Fatal(err)
	}
	target.Spec.Replicas = 2
	if err := e.Update(ctx, &target); err != nil {
		t.Fatal(err)
	}
	var h v2.HorizontalPodAutoscaler
	if err := e.Get(ctx, k, &h); err != nil {
		t.Fatal(err)
	}
	h.Status.DesiredReplicas = 2
	h.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.AbleToScale, Status: core.ConditionTrue, Reason: "ReadyForNewScale"},
		{Type: v2.ScalingActive, Status: core.ConditionTrue, Reason: "ValidMetricFound"}}
	if err := e.Status().Update(ctx, &h); err != nil {
		t.Fatal(err)
	}
	want := "the HPA recommends 2 replicas, but scale-in is disabled (scaleIn.enabled is false), so the pool stays at 4"
	if s := run(); s.Phase != "Observing" || s.Reason != "" || s.Message != want {
		t.Fatalf("got %+v, want message %q", s, want)
	}
}

// WaitingForHPA says why the recommendation cannot be used yet and quotes the
// HPA's own condition.
func TestWaitingForHPAQuotesTheHPA(t *testing.T) {
	ctx := context.Background()
	e, owner, _ := testPool(t)
	run := func() *api.PoolStatus {
		t.Helper()
		var live dc.DorisCluster
		if err := e.Get(ctx, client.ObjectKeyFromObject(owner), &live); err != nil {
			t.Fatal(err)
		}
		*owner = live
		if _, err := e.Sync(ctx, owner); err != nil {
			t.Fatal(err)
		}
		return Find(owner.Status.Elasticity, "cn")
	}
	if s := run(); s.Reason != "WaitingForHPA" || !strings.Contains(s.Message, "the HPA "+s.HPAName+" was just created") {
		t.Fatalf("new HPA: %+v", s)
	}
	if s := run(); s.Reason != "WaitingForHPA" || !strings.Contains(s.Message, "has not computed a recommendation yet") {
		t.Fatalf("HPA without status: %+v", s)
	}
	var h v2.HorizontalPodAutoscaler
	if err := e.Get(ctx, client.ObjectKey{Namespace: "ns", Name: Find(owner.Status.Elasticity, "cn").HPAName}, &h); err != nil {
		t.Fatal(err)
	}
	h.Status.DesiredReplicas = 4
	h.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.AbleToScale, Status: core.ConditionTrue, Reason: "SucceededGetScale"},
		{Type: v2.ScalingActive, Status: core.ConditionFalse, Reason: "FailedGetExternalMetric", Message: "the HPA was unable to compute the replica count: no metrics returned"}}
	if err := e.Status().Update(ctx, &h); err != nil {
		t.Fatal(err)
	}
	want := "the HPA " + h.Name + " cannot scale: ScalingActive=False FailedGetExternalMetric: the HPA was unable to compute the replica count: no metrics returned"
	if s := run(); s.Reason != "WaitingForHPA" || s.Message != want {
		t.Fatalf("inactive HPA: got %+v, want message %q", s, want)
	}
}

// A pool that waits for its Pods names the first member that is not ready and
// why, including a Pending PVC with its StorageClass.
func TestWaitingForPodsNamesThePodAndItsPVC(t *testing.T) {
	ctx := context.Background()
	e, owner, st := testPool(t)
	pvc := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "cache-test-cn-3", Namespace: "ns"},
		Spec: core.PersistentVolumeClaimSpec{StorageClassName: ptr.To("missing")}, Status: core.PersistentVolumeClaimStatus{Phase: core.ClaimPending}}
	if err := e.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	var pod core.Pod
	if err := e.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "test-cn-3"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Volumes = []core.Volume{{Name: "cache", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}}
	if err := e.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = core.PodStatus{Phase: core.PodPending, Conditions: []core.PodCondition{{Type: core.PodScheduled, Status: core.ConditionFalse, Reason: "Unschedulable",
		Message: "0/2 nodes are available: pod has unbound immediate PersistentVolumeClaims."}}}
	if err := e.Status().Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	st.Status.ReadyReplicas = 3
	if err := e.Status().Update(ctx, st); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Sync(ctx, owner); err != nil {
		t.Fatal(err)
	}
	want := `Pod test-cn-3 is not ready: Pending, not scheduled: Unschedulable: 0/2 nodes are available: pod has unbound immediate PersistentVolumeClaims.; ` +
		`PVC cache-test-cn-3 is Pending with StorageClass "missing", which does not exist; its events name the cause`
	if s := Find(owner.Status.Elasticity, "cn"); s.Phase != "WaitingForPods" || s.Message != want {
		t.Fatalf("got %+v, want message %q", s, want)
	}
	// The provisioner's latest Warning about the claim is quoted.
	for i, msg := range []string{"older failure", `storageclass.storage.k8s.io "missing" not found`} {
		ev := &core.Event{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cache.%d", i), Namespace: "ns"},
			InvolvedObject: core.ObjectReference{Kind: "PersistentVolumeClaim", Name: pvc.Name, Namespace: "ns"},
			Type:           core.EventTypeWarning, Reason: "ProvisioningFailed", Message: msg,
			LastTimestamp: metav1.NewTime(time.Now().Add(time.Duration(i) * time.Minute))}
		if err := e.Create(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Sync(ctx, owner); err != nil {
		t.Fatal(err)
	}
	want = `PVC cache-test-cn-3 is Pending with StorageClass "missing", which does not exist; latest Warning ProvisioningFailed: storageclass.storage.k8s.io "missing" not found`
	if s := Find(owner.Status.Elasticity, "cn"); !strings.HasSuffix(s.Message, want) {
		t.Fatalf("got %q, want suffix %q", s.Message, want)
	}
	// A crashing main container is named with its reason.
	pod.Spec.Volumes = nil
	if err := e.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = core.PodStatus{Phase: core.PodRunning, Conditions: []core.PodCondition{{Type: core.PodScheduled, Status: core.ConditionTrue}},
		ContainerStatuses: []core.ContainerStatus{{Name: "cn", State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 40s restarting failed container"}}}}}
	if err := e.Status().Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	if err := e.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Sync(ctx, owner); err != nil {
		t.Fatal(err)
	}
	want = "Pod test-cn-3 is not ready: Running, container cn is waiting: CrashLoopBackOff: back-off 40s restarting failed container"
	if s := Find(owner.Status.Elasticity, "cn"); s.Message != want {
		t.Fatalf("got %q, want %q", s.Message, want)
	}
}

// A CN pool has no meta service, so its messages send a DBA only to SHOW
// BACKENDS.
func TestMemberListsNameTheMSOnlyForComputeGroups(t *testing.T) {
	if got := (&Pool{}).memberLists(); got != "SHOW BACKENDS" {
		t.Fatalf("CN: %q", got)
	}
	if got := (&Pool{Group: &dd.ComputeGroup{UniqueId: "cg1"}}).memberLists(); got != "SHOW BACKENDS and the MS node list" {
		t.Fatalf("compute group: %q", got)
	}
}

// Rejected warmup tables name the entry, the field and the rule.
func TestWarmupTableErrorsNameTheEntry(t *testing.T) {
	explicit := func(tables ...api.Table) *api.Warmup { return &api.Warmup{Mode: "Explicit", Tables: tables} }
	for name, tc := range map[string]struct {
		warmup *api.Warmup
		want   string
	}{
		"explicit without tables": {explicit(), "warmup.mode Explicit needs at least one warmup.tables entry"},
		"tables without explicit": {&api.Warmup{Mode: "FollowDoris", Tables: []api.Table{{Database: "d", Table: "t"}}}, "warmup.tables is only used with warmup.mode Explicit"},
		"disabled verification":   {&api.Warmup{Mode: "Disabled", VerifyPerformance: true}, "warmup.verifyPerformance needs warmup.mode FollowDoris or Explicit"},
		"duplicate":               {explicit(api.Table{Database: "d", Table: "a"}, api.Table{Database: "d", Table: "b"}, api.Table{Database: "d", Table: "a"}), "warmup.tables[2] repeats warmup.tables[0]"},
		"hyphen in table":         {explicit(api.Table{Database: "d", Table: "a"}, api.Table{Database: "d", Table: "sales-2024"}), `warmup.tables[1].table "sales-2024" is not a plain identifier`},
		"space in partition":      {explicit(api.Table{Database: "d", Table: "a", Partition: "p 1"}), `warmup.tables[0].partition "p 1" is not a plain identifier`},
		"missing database":        {explicit(api.Table{Table: "a"}), `warmup.tables[0].database "" is not a plain identifier`},
	} {
		bad := policy()
		bad.Warmup = tc.warmup
		if err := Validate(bad, "cg-unique-id", "test", ""); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

// A rejected Object metric Service is named, with the rule it breaks.
func TestMetricServiceErrorsNameTheService(t *testing.T) {
	ctx := context.Background()
	e, owner, st := testPool(t)
	var pods core.PodList
	if err := e.List(ctx, &pods, client.InNamespace("ns")); err != nil {
		t.Fatal(err)
	}
	members := map[string]*core.Pod{}
	for i := range pods.Items {
		members[pods.Items[i].Name] = &pods.Items[i]
	}
	selector := map[string]string{"test": "one"}
	owned := []metav1.OwnerReference{*metav1.NewControllerRef(owner, dc.GroupVersion.WithKind("DorisCluster"))}
	for _, tc := range []struct {
		name    string
		service core.Service
		pods    map[string]*core.Pod
		want    string
	}{
		{"no selector", core.Service{ObjectMeta: metav1.ObjectMeta{Name: "demand", OwnerReferences: owned}}, members,
			"metric Service demand has no selector"},
		{"foreign", core.Service{ObjectMeta: metav1.ObjectMeta{Name: "demand"}, Spec: core.ServiceSpec{Selector: selector}}, members,
			"metric Service demand is foreign: an Object metric needs a Service owned by test: resource ns/demand is not owned by test"},
		{"too few members", core.Service{ObjectMeta: metav1.ObjectMeta{Name: "demand", OwnerReferences: owned}, Spec: core.ServiceSpec{Selector: selector}},
			map[string]*core.Pod{"test-cn-0": members["test-cn-0"]}, "metric Service demand selects 4 Pods, but the pool has 1"},
		{"other members", core.Service{ObjectMeta: metav1.ObjectMeta{Name: "demand", OwnerReferences: owned}, Spec: core.ServiceSpec{Selector: selector}},
			map[string]*core.Pod{"test-cn-0": members["test-cn-0"], "test-cn-1": members["test-cn-1"], "test-cn-2": members["test-cn-2"], "elsewhere": members["test-cn-3"]},
			"metric Service demand selects Pod test-cn-3, which is not a member of this pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := tc.service.DeepCopy()
			svc.Namespace = "ns"
			if err := e.Create(ctx, svc); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = e.Delete(ctx, svc) }()
			q := resource.MustParse("1")
			p := &Pool{Client: e.Client, Owner: owner, STS: st, Pods: tc.pods, Status: &api.PoolStatus{Key: "cn"}, Policy: &api.Policy{Metrics: []v2.MetricSpec{{Type: v2.ObjectMetricSourceType,
				Object: &v2.ObjectMetricSource{DescribedObject: v2.CrossVersionObjectReference{Kind: "Service", APIVersion: "v1", Name: "demand"},
					Metric: v2.MetricIdentifier{Name: "queries"}, Target: v2.MetricTarget{Type: v2.ValueMetricType, Value: &q}}}}}}
			if err := p.checkSources(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// A pool that waits for the cluster says what it waits for, and a migration
// whose claims are all verified no longer holds it back.
func TestClusterUnreadyNamesTheGate(t *testing.T) {
	dcr := &dc.DorisCluster{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	reconciled := metav1.Condition{Type: "Reconciled", Status: metav1.ConditionTrue, ObservedGeneration: 2}
	old := reconciled
	old.ObservedGeneration = 1
	failed := reconciled
	failed.Status, failed.Reason, failed.Message = metav1.ConditionFalse, "VolumePermissionMigrationBlocked", "spec.cnSpec: target image has no pullable digest"
	migrating := metav1.Condition{Type: "VolumePermissionMigration", Status: metav1.ConditionTrue, Reason: "InProgress", Message: "spec.cnSpec: 0 of 2 PVCs verified"}
	verified := migrating
	verified.Status, verified.Reason, verified.Message = metav1.ConditionFalse, "Verified", "spec.cnSpec: 2 of 2 PVCs verified"
	for _, tc := range []struct {
		conditions []metav1.Condition
		want       string
	}{
		{nil, "the cluster controller has not reported the Reconciled condition yet"},
		{[]metav1.Condition{old}, "the cluster controller has not reconciled generation 2 yet"},
		{[]metav1.Condition{failed}, "the cluster controller reports VolumePermissionMigrationBlocked: spec.cnSpec: target image has no pullable digest"},
		{[]metav1.Condition{reconciled, migrating}, "a PVC permission migration is in progress: spec.cnSpec: 0 of 2 PVCs verified"},
		{[]metav1.Condition{reconciled, verified}, ""},
	} {
		if got := clusterUnready(dcr, tc.conditions); got != tc.want {
			t.Errorf("DorisCluster %+v: got %q, want %q", tc.conditions, got, tc.want)
		}
	}
	ddc := &dd.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	rollout := metav1.Condition{Type: "RolloutComplete", Status: metav1.ConditionFalse, Message: "spec.computeGroups[cg1] is rolling"}
	if got := clusterUnready(ddc, []metav1.Condition{reconciled}); got != "the rollout of the cluster is not complete" {
		t.Errorf("DDC without RolloutComplete: %q", got)
	}
	if got := clusterUnready(ddc, []metav1.Condition{reconciled, rollout}); got != "the rollout of the cluster is not complete: spec.computeGroups[cg1] is rolling" {
		t.Errorf("DDC rolling: %q", got)
	}
	rollout.Status = metav1.ConditionTrue
	if got := clusterUnready(ddc, []metav1.Condition{reconciled, verified, rollout}); got != "" {
		t.Errorf("ready DDC: %q", got)
	}
}

func TestAutomaticJournalDoesNotCancelItsOwnDrain(t *testing.T) {
	c := &dd.DorisDisaggregatedCluster{}
	c.Spec.ComputeGroups = []dd.ComputeGroup{{UniqueId: "bi"}, {UniqueId: "ingest"}}
	c.Status.Conditions = []metav1.Condition{{Type: "Reconciled", Status: metav1.ConditionTrue}, {Type: "RolloutComplete", Status: metav1.ConditionFalse}}
	c.Status.FEStatus.Phase = dd.Ready
	c.Status.MetaServiceStatus.Phase = dd.Ready
	c.Status.ComputeGroupStatuses = []dd.ComputeGroupStatus{{UniqueId: "bi", ComputeGroupId: "abc"}, {UniqueId: "ingest"}}
	g := &c.Status.ComputeGroupStatuses[0]
	g.Phase = dd.Decommissioning
	g.Replicas, g.AvailableReplicas, g.UpdatedReplicas = 3, 3, 3
	c.Status.ComputeGroupStatuses[1].Phase = dd.Ready
	p := Pool{Owner: c, Group: &c.Spec.ComputeGroups[0], STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{decommission: "prepared"}}}, Status: &api.PoolStatus{Key: "cg/bi", ComputeGroupID: "abc", Action: &api.Action{Stage: "Draining", From: 3, To: 2}}}
	if !p.canContinueDrain() {
		t.Fatal("the prepared journal blocked its own submission")
	}
	g.UpdatedReplicas = 2
	if p.canContinueDrain() {
		t.Fatal("ignored rollout")
	}
	g.UpdatedReplicas = 3
	c.Status.ComputeGroupStatuses[1].Phase = dd.GracefulRolling
	if p.canContinueDrain() {
		t.Fatal("ignored peer rollout")
	}
	c.Status.ComputeGroupStatuses[1].Phase = dd.Ready
	c.Generation++
	if p.canContinueDrain() {
		t.Fatal("used stale parent conditions")
	}
}

func TestBalanceUsesDorisIntegerAverageAndStrictThresholds(t *testing.T) {
	for _, tc := range []struct {
		counts   []int64
		gap      int64
		fraction float64
		want     bool
	}{
		{[]int64{23, 22, 23, 21}, 2, .05, true},
		{[]int64{23, 22, 23, 21}, 2, .04, false},
		{[]int64{21, 19}, 2, .05, false},
		{[]int64{21, 19}, 3, .05, true},
		{[]int64{1, 0, 0}, 2, .05, true},
		{[]int64{0, 0, 0}, 2, .05, true},
		{[]int64{42, 1, 1}, 2, .05, false},
		{[]int64{0, -1}, 2, .05, false},
		{nil, 2, .05, false},
	} {
		if got := balanced(tc.counts, tc.gap, tc.fraction); got != tc.want {
			t.Errorf("%v gap %d fraction %f: %t", tc.counts, tc.gap, tc.fraction, got)
		}
	}
}

// The cluster controller refuses new members while a storage change of their
// StatefulSet is blocked. The pool does not start such a step, and ends one
// that was refused before any member was added.
func TestRefusedScaleOutWaitsAndEnds(t *testing.T) {
	ctx := context.Background()
	e, owner, st := testPool(t)
	rec := record.NewFakeRecorder(100)
	e.recorder = rec
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"items":[{"timestamp":"%s","value":"40"}]}`, time.Now().Add(2*time.Second).UTC().Format(time.RFC3339))
	}))
	defer server.Close()
	e.metrics = metricReader{server.URL, server.Client()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func() *api.PoolStatus {
		t.Helper()
		var live dc.DorisCluster
		must(e.Get(ctx, client.ObjectKeyFromObject(owner), &live))
		*owner = live
		_, err := e.Sync(ctx, owner)
		must(err)
		return Find(owner.Status.Elasticity, "cn")
	}
	recommend := func(n int32) {
		t.Helper()
		k := client.ObjectKey{Namespace: "ns", Name: Find(owner.Status.Elasticity, "cn").TargetName}
		var target api.DorisScaleTarget
		must(e.Get(ctx, k, &target))
		target.Spec.Replicas = n
		must(e.Update(ctx, &target))
		var h v2.HorizontalPodAutoscaler
		must(e.Get(ctx, k, &h))
		h.Status.DesiredReplicas = n
		h.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.AbleToScale, Status: core.ConditionTrue}, {Type: v2.ScalingActive, Status: core.ConditionTrue}}
		must(e.Status().Update(ctx, &h))
	}
	setConditions := func(c ...metav1.Condition) {
		t.Helper()
		var live dc.DorisCluster
		must(e.Get(ctx, client.ObjectKeyFromObject(owner), &live))
		live.Status.Conditions = c
		must(e.Status().Update(ctx, &live))
	}
	reconciled := metav1.Condition{Type: "Reconciled", Status: metav1.ConditionTrue, ObservedGeneration: 1}
	run()
	owner.Spec.CnSpec.Elasticity.Mode = api.Auto
	must(e.Update(ctx, owner))
	for i := 0; i < 4; i++ {
		run()
	}
	if s := run(); s.CommittedReplicas != 4 {
		t.Fatalf("takeover %+v", s)
	}
	gen := owner.Generation
	reconciled.ObservedGeneration = gen
	blocked := metav1.Condition{Type: "VolumeExpansion", Status: metav1.ConditionFalse, Reason: "ExpansionBlocked", ObservedGeneration: gen,
		Message: "review outstanding requests and set doris.apache.org/allow-volume-expansion=true on the cluster before expanding legacy PVC be-storage-test-cn-4 to 12Gi"}
	setConditions(reconciled, blocked)
	recommend(5)
	if s := run(); s.Action != nil || s.Phase != "Stable" || s.Reason != "WaitingForCluster" || !strings.Contains(s.Message, "does not create members of test-cn") {
		t.Fatalf("a refused scale-out was planned: %+v", s)
	}
	// Another StatefulSet's claim does not hold this pool.
	other := blocked
	other.Message = "review outstanding requests and set doris.apache.org/allow-volume-expansion=true on the cluster before expanding legacy PVC be-storage-test-be-0 to 12Gi"
	setConditions(reconciled, other)
	if s := run(); s.Action == nil || s.Action.Stage != "Planned" || s.Action.To != 5 {
		t.Fatalf("an unrelated storage block held the pool: %+v", s)
	}
	if s := run(); s.Action == nil || s.Action.Stage != "Adding" {
		t.Fatalf("step %+v", s)
	}
	// The cluster controller refuses the new member before it raises the count.
	refused := metav1.Condition{Type: "Reconciled", Status: metav1.ConditionFalse, Reason: "ExpansionBlocked", ObservedGeneration: gen,
		Message: "spec.cnSpec: review outstanding requests and set doris.apache.org/allow-volume-expansion=true on the cluster before expanding legacy PVC be-storage-test-cn-4 to 12Gi"}
	setConditions(refused, other)
	s := run()
	if s.Action != nil || s.CommittedReplicas != 4 || s.Reason != "WaitingForCluster" || !strings.Contains(s.Message, "ended before any member was added") {
		t.Fatalf("a refused step was kept: %+v", s)
	}
	must(e.Get(ctx, client.ObjectKeyFromObject(st), st))
	if *st.Spec.Replicas != 4 {
		t.Fatalf("replicas %d", *st.Spec.Replicas)
	}
	found := false
	for len(rec.Events) > 0 {
		if ev := <-rec.Events; strings.HasPrefix(ev, "Warning ElasticityStepRefused") {
			found = true
		}
	}
	if !found {
		t.Fatal("no Warning for the refused step")
	}
	// While VolumeExpansion names another StatefulSet, the refusal holds the
	// pool for a while instead of planning the same step again at once.
	setConditions(reconciled, other)
	if s := run(); s.Action != nil || s.Reason != "WaitingForCluster" || !strings.Contains(s.Message, "refused to create members of test-cn") {
		t.Fatalf("the refused step was planned again at once: %+v", s)
	}
	e.memo[string(owner.UID)+"/cn"].refusedAt = time.Now().Add(-refusalHold)
	if s := run(); s.Action == nil || s.Action.Stage != "Planned" {
		t.Fatalf("the pool did not try again after the hold: %+v", s)
	}
}

// The memo of a pool that no pass needed for an hour, for example of a deleted
// cluster, is dropped; a pool that still disagrees with the HPA keeps its start.
func TestMemoDropsIdlePools(t *testing.T) {
	e := &Engine{}
	start := time.Now()
	e.refuse("old/cn", "refused", start)
	e.disagreement("busy/cn", 3, start)
	later := start.Add(memoIdle + time.Minute)
	e.disagreement("busy/cn", 3, later.Add(-time.Minute))
	e.refuse("new/cn", "refused", later)
	if _, ok := e.memo["old/cn"]; ok {
		t.Fatal("idle memo was kept")
	}
	if _, ok := e.memo["busy/cn"]; !ok {
		t.Fatal("memo in use was dropped")
	}
	if since := e.disagreement("busy/cn", 3, later); !since.Equal(start) {
		t.Fatalf("disagreement restarted at %v, want %v", since, start)
	}
}
