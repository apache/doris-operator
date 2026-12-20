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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dd "github.com/apache/doris-operator/api/disaggregated/v1"
	dc "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/jmoiron/sqlx"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A cancelled, failed or vanished one-time warmup must neither be submitted
// again nor wedge the step: Paused ends the step at its committed count.
func TestEndedWarmupNeedsPausedAndIsNeverResubmitted(t *testing.T) {
	const show = "SHOW WARM UP JOB WHERE ID = 123"
	for _, tc := range []struct {
		name   string
		stage  string
		mode   string
		rows   *sqlmock.Rows
		reason string
		done   bool
	}{
		{name: "cancelled job blocks with a way out", stage: "Warming", mode: api.Auto, rows: sqlmock.NewRows([]string{"JobId", "Status"}).AddRow("123", "CANCELLED"), reason: "WarmupFailed"},
		{name: "vanished job blocks with a way out", stage: "Warming", mode: api.Auto, rows: sqlmock.NewRows([]string{"JobId", "Status"}), reason: "WarmupFailed"},
		{name: "unknown submission blocks with a way out", stage: "SubmittingWarmup", mode: api.Auto, reason: "SubmissionUnknown"},
		{name: "Paused ends a cancelled job's step", stage: "Warming", mode: api.Paused, rows: sqlmock.NewRows([]string{"JobId", "Status"}).AddRow("123", "CANCELLED"), done: true},
		{name: "Paused ends a step whose submission is unknown", stage: "SubmittingWarmup", mode: api.Paused, done: true},
		{name: "running job keeps warming", stage: "Warming", mode: api.Paused, rows: sqlmock.NewRows([]string{"JobId", "Status"}).AddRow("123", "RUNNING")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if tc.rows != nil {
				mock.ExpectQuery(show).WillReturnRows(tc.rows)
			}
			pol := policy()
			pol.Mode = tc.mode
			recorder := record.NewFakeRecorder(4)
			warm := &api.Warmup{Mode: "Explicit", Tables: []api.Table{{Database: "sales", Table: "hot"}, {Database: "sales", Table: "cold"}}}
			p := &Pool{Owner: &dd.DorisDisaggregatedCluster{}, Policy: pol, engine: &Engine{recorder: recorder}, now: time.Now(),
				Status: &api.PoolStatus{Key: "cg/cg1", Action: &api.Action{From: 2, To: 3, Stage: tc.stage, Warmup: warm, JobID: "123"}}}
			if tc.stage == "SubmittingWarmup" {
				p.Status.Action.JobID = ""
			}
			err = p.VerifyGroup(context.Background(), &mysql.DB{DB: sqlx.NewDb(raw, "mysql")}, "cg1", nil)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			a := p.Status.Action
			if tc.done {
				if err != nil || a.Stage != "Completed" || a.TableIndex != 2 || a.JobID != "" {
					t.Fatalf("step not ended: %v %+v", err, a)
				}
				if e := <-recorder.Events; !strings.Contains(e, "ElasticityWarmupAbandoned") {
					t.Fatalf("missing event %q", e)
				}
				return
			}
			if tc.reason == "" {
				if err != nil || a.Stage != "Warming" {
					t.Fatalf("running job changed: %v %+v", err, a)
				}
				return
			}
			var b *blockErr
			if !errors.As(err, &b) || b.reason != tc.reason || !strings.Contains(err.Error(), "Set mode to Paused to keep 3 replicas") || a.Stage == "Completed" {
				t.Fatalf("got %v, want %s with a way out", err, tc.reason)
			}
		})
	}
}

func TestFailSeparatesWaitsFromBlocks(t *testing.T) {
	for _, tc := range []struct {
		err           error
		phase, reason string
		contains      string
	}{
		{Wait("WaitingForRegistration", errors.New("backend 2 is still registering")), "Verifying", "WaitingForRegistration", "still registering"},
		{fmt.Errorf("wrapped: %w", Wait("WaitingForDrain", errors.New("waiting for zero wal_total_count"))), "Verifying", "WaitingForDrain", "wal_total_count"},
		{Blocked("DirectTrafficSuspected", errors.New("work came back")), "Blocked", "DirectTrafficSuspected", "work came back"},
		{errors.New("MS query failed"), "Blocked", "SafetyCheckFailed", "MS query failed"},
		{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "autoscaling.doris.apache.org", Kind: "DorisScaleTarget"}}, "Blocked", "Unsupported", targetCRD},
	} {
		p := &Pool{Status: &api.PoolStatus{Phase: "Verifying", Action: &api.Action{Stage: "Verifying"}}}
		p.fail(tc.err)
		if p.Status.Phase != tc.phase || p.Status.Reason != tc.reason || !strings.Contains(p.Status.Message, tc.contains) {
			t.Errorf("%v: %+v", tc.err, p.Status)
		}
	}
	// A wait without an action never keeps a stale Blocked phase.
	p := &Pool{Status: &api.PoolStatus{Phase: "Blocked"}}
	p.fail(Wait("WaitingForWorkload", errors.New("waiting")))
	if p.Status.Phase != "WaitingForWorkload" {
		t.Fatalf("%+v", p.Status)
	}
	if _, ok := waiting(joinErrors("WaitingForMetrics", []error{Wait("WaitingForMetrics", errors.New("a")), errors.New("b")})); ok {
		t.Fatal("a real failure was reported as a wait")
	}
	if _, ok := waiting(joinErrors("WaitingForMetrics", []error{Wait("WaitingForMetrics", errors.New("a"))})); !ok {
		t.Fatal("a pure wait was reported as a failure")
	}
}

func TestOnlyJoiningMembersWaitForRegistration(t *testing.T) {
	now := time.Now()
	pod := func(readyFor time.Duration) *core.Pod {
		return &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c-cn-1", Namespace: "ns"}, Status: core.PodStatus{Conditions: []core.PodCondition{
			{Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-readyFor))}}}}
	}
	p := &Pool{now: now, Status: &api.PoolStatus{Key: "cn", Action: &api.Action{From: 2, To: 1}}, STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "c-cn"}}}
	unregistered := &mysql.Backend{BackendID: "7", Host: "c-cn-1.x.ns", HeartbeatPort: 9050}
	for _, tc := range []struct {
		readyFor time.Duration
		retiring bool
		wait     bool
	}{{time.Minute, false, true}, {10 * time.Minute, false, false}, {time.Minute, true, false}} {
		p.Pods = map[string]*core.Pod{"c-cn-1": pod(tc.readyFor)}
		for _, be := range []*mysql.Backend{nil, unregistered} {
			err := p.CheckBackend(1, be, tc.retiring)
			if _, ok := waiting(err); err == nil || ok != tc.wait {
				t.Errorf("%+v %v: %v", tc, be, err)
			}
		}
	}
}

// Work that comes back to a retiring backend after it was idle needs a long
// quiet window, and the pool says why.
func TestReturningWorkNeedsLongQuietWindow(t *testing.T) {
	var fragments, loads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			fmt.Fprintf(w, "doris_be_streaming_load_current_processing 0\ndoris_be_load_channel_count 0\ndoris_be_streaming_load_requests_total %d\n", loads.Load())
			return
		}
		value := int64(0)
		if strings.HasSuffix(r.URL.Path, "fragment_executing_count") {
			value = fragments.Load()
		}
		fmt.Fprintf(w, "%s : %d\r\n", strings.TrimPrefix(r.URL.Path, "/vars/"), value)
	}))
	defer server.Close()
	host, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portString)
	start := time.Now()
	p := &Pool{now: start, STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "c-cn"}},
		Pods:   map[string]*core.Pod{"c-cn-1": {ObjectMeta: metav1.ObjectMeta{Name: "c-cn-1"}, Status: core.PodStatus{PodIP: host}}},
		Status: &api.PoolStatus{Action: &api.Action{From: 2, To: 1, Ordinal: 1, Endpoint: "c-cn-1:9050"}}}
	beat := 0
	check := func(after time.Duration) (bool, error) {
		t.Helper()
		beat++
		p.now = start.Add(after)
		be := &mysql.Backend{HttpPort: port, BrpcPort: port, LastHeartbeat: ptr.To(fmt.Sprintf("2026-12-20 00:00:%02d", beat)),
			Status: fmt.Sprintf(`{"currentFragmentNum":%d,"isLoadDisabled":true,"isQueryDisabled":true}`, fragments.Load())}
		return p.Drained(context.Background(), be)
	}
	if ok, err := check(0); ok || err != nil {
		t.Fatal("first idle sample", ok, err)
	}
	fragments.Store(2)
	ok, err := check(5 * time.Second)
	var b *blockErr
	if ok || !errors.As(err, &b) || b.reason != "DirectTrafficSuspected" || p.Status.Action.TrafficAt == nil {
		t.Fatalf("returning work: %v %v", ok, err)
	}
	fragments.Store(0)
	for _, after := range []time.Duration{10 * time.Second, 40 * time.Second, 4 * time.Minute} {
		if ok, err := check(after); ok || !errors.As(err, &b) {
			t.Fatalf("continued %s after returning work: %v %v", after, ok, err)
		}
	}
	if ok, err := check(6 * time.Minute); !ok || err != nil {
		t.Fatalf("long quiet window not accepted: %v %v", ok, err)
	}
	// Work that was there from the start is an ordinary wait.
	p.Status.Action = &api.Action{From: 2, To: 1, Ordinal: 1}
	fragments.Store(1)
	if _, err := check(7 * time.Minute); err == nil || p.Status.Action.TrafficAt != nil {
		t.Fatalf("ordinary drain: %v %+v", err, p.Status.Action)
	} else if w, ok := waiting(err); !ok || w.reason != "WaitingForDrain" {
		t.Fatalf("ordinary drain was not a wait: %v", err)
	}
	// A Stream Load that starts and ends between two checks shows only in
	// the request total.
	fragments.Store(0)
	p.Status.Action = &api.Action{From: 2, To: 1, Ordinal: 1, Endpoint: "c-cn-1:9050"}
	if ok, err := check(8 * time.Minute); ok || err != nil {
		t.Fatal("first idle sample", ok, err)
	}
	loads.Add(1)
	if ok, err := check(8*time.Minute + 5*time.Second); ok || !errors.As(err, &b) || b.reason != "DirectTrafficSuspected" || !strings.Contains(err.Error(), "Stream Load request total changed from 0 to 1") {
		t.Fatalf("a short load between two checks: %v %v", ok, err)
	}
	for _, after := range []time.Duration{8*time.Minute + 10*time.Second, 12 * time.Minute} {
		if ok, err := check(after); ok || !errors.As(err, &b) {
			t.Fatalf("continued %s after a short load: %v %v", after, ok, err)
		}
	}
	if ok, err := check(14 * time.Minute); !ok || err != nil {
		t.Fatalf("quiet window after a short load not accepted: %v %v", ok, err)
	}
	// Loads before the first idle check belong to the drain.
	p.Status.Action = &api.Action{From: 2, To: 1, Ordinal: 1, Endpoint: "c-cn-1:9050"}
	loads.Add(5)
	if ok, err := check(15 * time.Minute); ok || err != nil || p.Status.Action.LoadRequests == nil || *p.Status.Action.LoadRequests != 6 {
		t.Fatalf("first idle check: %v %v %+v", ok, err, p.Status.Action)
	}
}

func TestArbitrationLetsPendingScaleOutGoFirst(t *testing.T) {
	at := func(s int) *metav1.Time { t := metav1.NewTime(time.Unix(int64(s), 0)); return &t }
	pool := func(key string, waited int, up bool) *Pool {
		return &Pool{upPending: up, Status: &api.PoolStatus{Key: key, WaitingSince: at(waited)}}
	}
	down := &api.Action{From: 3, To: 2}
	upPlan := &api.Action{From: 2, To: 3}
	for _, tc := range []struct {
		name   string
		busy   bool
		pools  []*Pool
		plans  map[int]*api.Action
		winner int
		queued string
	}{
		{name: "nothing starts beside a step in progress", busy: true, pools: []*Pool{pool("cg/a", 1, false)}, plans: map[int]*api.Action{0: down}, winner: -1, queued: "in progress"},
		{name: "a finished pool that still wants more holds back a scale-in", pools: []*Pool{pool("cg/a", 9, true), pool("cg/b", 1, false)}, plans: map[int]*api.Action{1: down}, winner: -1, queued: "a scale-out of cg/a goes first"},
		{name: "a scale-out beats an older scale-in", pools: []*Pool{pool("cg/a", 9, false), pool("cg/b", 1, false)}, plans: map[int]*api.Action{0: upPlan, 1: down}, winner: 0, queued: "a scale-out of cg/a goes first"},
		{name: "a pending scale-out does not hold back another scale-out", pools: []*Pool{pool("cg/a", 9, true), pool("cg/b", 1, false)}, plans: map[int]*api.Action{1: upPlan}, winner: 1},
		{name: "the longest waiting scale-in goes first", pools: []*Pool{pool("cg/a", 9, false), pool("cg/b", 1, false)}, plans: map[int]*api.Action{0: down, 1: {From: 4, To: 3}}, winner: 1, queued: "cg/b goes first"},
		{name: "a lone scale-in goes", pools: []*Pool{pool("cg/a", 9, false), pool("cg/b", 1, false)}, plans: map[int]*api.Action{1: down}, winner: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plans := map[*Pool]*api.Action{}
			for i, a := range tc.plans {
				plans[tc.pools[i]] = a
			}
			got := arbitrate(tc.busy, tc.pools, plans)
			want := (*Pool)(nil)
			if tc.winner >= 0 {
				want = tc.pools[tc.winner]
			}
			if got != want {
				t.Fatalf("winner %v, want %v", got, want)
			}
			queued := ""
			for _, p := range tc.pools {
				if p.Status.Reason == "Queued" {
					queued = p.Status.Message
				}
			}
			if !strings.Contains(queued, tc.queued) || tc.queued == "" && queued != "" {
				t.Fatalf("queued message %q, want %q", queued, tc.queued)
			}
		})
	}
}

type failingExecutor struct {
	recordingExecutor
	err error
}

func (x *failingExecutor) Inspect(ctx context.Context, p *Pool) error {
	if x.err != nil {
		return x.err
	}
	return x.recordingExecutor.Inspect(ctx, p)
}

// Paused before any takeover keeps the pool unmanaged, a blocked pool still
// shows the latest recommendation, and a pool waits quietly for its workload.
func TestPausedBeforeTakeoverRecommendationAndMissingWorkload(t *testing.T) {
	ctx := context.Background()
	e, owner, st := testPool(t)
	x := &failingExecutor{}
	e.executor = x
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
	s := run()
	if s.Phase != "Observing" || s.TargetName == "" {
		t.Fatalf("observe %+v", s)
	}
	var target api.DorisScaleTarget
	if err := e.Get(ctx, client.ObjectKey{Namespace: "ns", Name: s.TargetName}, &target); err != nil {
		t.Fatal(err)
	}
	target.Spec.Replicas = 2
	if err := e.Update(ctx, &target); err != nil {
		t.Fatal(err)
	}
	x.err = errors.New("backend 1 is not RUNNING in MS")
	if s = run(); s.Phase != "Blocked" || s.RecommendedReplicas != 2 {
		t.Fatalf("stale recommendation while blocked: %+v", s)
	}
	x.err = nil
	owner.Spec.CnSpec.Elasticity.Mode = api.Paused
	if err := e.Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	run()
	run()
	if s = run(); s.Phase != api.Paused || s.Reason != "NotManaged" || s.TargetName != "" || s.HPAName != "" || s.CommittedReplicas != 0 {
		t.Fatalf("Paused before takeover: %+v", s)
	}
	owner.Spec.CnSpec.Elasticity = nil
	if err := e.Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if s = run(); s != nil {
		t.Fatalf("not released: %+v", s)
	}
	// A new CN component whose StatefulSet does not exist yet.
	owner.Spec.CnSpec.Elasticity = policy()
	if err := e.Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := e.Delete(ctx, st); err != nil {
		t.Fatal(err)
	}
	if s = run(); s.Phase != "WaitingForWorkload" || s.Reason != "WaitingForWorkload" {
		t.Fatalf("missing workload: %+v", s)
	}
	owner.Status.Conditions = []metav1.Condition{{Type: "Reconciled", Status: metav1.ConditionFalse, ObservedGeneration: owner.Generation, Reason: "WaitFEAvailable", Message: "spec.cnSpec: waiting for a ready address"}}
	if err := e.Status().Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if s = run(); s.Phase != "WaitingForWorkload" || !strings.Contains(s.Message, "the cluster controller waits: WaitFEAvailable") {
		t.Fatalf("a normal wait of the cluster controller blocked the pool: %+v", s)
	}
	owner.Status.Conditions = []metav1.Condition{{Type: "Reconciled", Status: metav1.ConditionFalse, ObservedGeneration: owner.Generation, Reason: "InvalidConfiguration", Message: "spec.cnSpec: bad"}}
	if err := e.Status().Update(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if s = run(); s.Phase != "Blocked" || s.Reason != "WorkloadNotCreated" || !strings.Contains(s.Message, "InvalidConfiguration: spec.cnSpec: bad") {
		t.Fatalf("parent block not shown: %+v", s)
	}
}

func TestScaleInAllowed(t *testing.T) {
	p := policy()
	if scaleInAllowed(p) {
		t.Fatal("scale-in is off by default")
	}
	p.ScaleIn.Enabled = true
	if !scaleInAllowed(p) {
		t.Fatal("enabled scale-in refused")
	}
	p.Behavior = nil
	if !scaleInAllowed(p) {
		t.Fatal("nil behavior refused")
	}
}

// Only a missing or old performance window is a wait. A metrics API error,
// such as a missing permission, or a failed window blocks the pool.
func TestPerformanceGateSeparatesWaitsFromFailures(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		wait   bool
		block  bool
	}{
		{200, `{"items":[]}`, true, false},
		{404, `{"kind":"Status"}`, true, false},
		{403, `{"kind":"Status"}`, false, true},
		{200, `{"items":[{"timestamp":"%s","value":"0"}]}`, false, true},
		{200, `{"items":[{"timestamp":"%s","value":"1"}]}`, false, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			body := tc.body
			if strings.Contains(body, "%s") {
				body = fmt.Sprintf(body, time.Now().UTC().Format(time.RFC3339))
			}
			fmt.Fprint(w, body)
		}))
		p := &Pool{engine: &Engine{metrics: metricReader{server.URL, server.Client()}}, now: time.Now().Add(time.Second),
			Owner: &dd.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "c"}}, STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns"}},
			Pods: map[string]*core.Pod{"x": {}}, Status: &api.PoolStatus{Key: "cg/cg1", ComputeGroupID: "id"}}
		err := p.performance(ctx)
		server.Close()
		_, wait := waiting(err)
		var b *blockErr
		if wait != tc.wait || errors.As(err, &b) != tc.block || !tc.wait && !tc.block && err != nil {
			t.Errorf("%d %s: %v", tc.status, tc.body, err)
		}
	}
}

// An unknown warmup submission blocks with the same typed reason and way out
// whether it is noticed at once or after a restart.
func TestUnknownWarmupSubmissionBlocksAtOnce(t *testing.T) {
	p := &Pool{Status: &api.PoolStatus{Key: "cg/cg1", Action: &api.Action{From: 2, To: 3, Stage: "SubmittingWarmup"}}}
	err := p.submissionUnknown("the submission returned no unique JobId")
	if reason, ok := BlockReason(err); !ok || reason != "SubmissionUnknown" || !strings.Contains(err.Error(), "returned no unique JobId") || !strings.Contains(err.Error(), "Set mode to Paused to keep 3 replicas") {
		t.Fatalf("got %v", err)
	}
}

// A member that FE shows decommissioned, or with scheduling disabled, says so;
// a decommissioned one also gets the hint about manual retirement.
func TestNotServingMemberNamesTheCause(t *testing.T) {
	sts := &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "ddc-cg1"}, Spec: app.StatefulSetSpec{ServiceName: "ddc-cg1"}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ddc-cg1-1", Namespace: "ns"}, Status: core.PodStatus{Conditions: []core.PodCondition{
		{Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour))}}}}
	p := &Pool{now: time.Now(), STS: sts, Pods: map[string]*core.Pod{"ddc-cg1-1": pod}, Group: &dd.ComputeGroup{UniqueId: "cg1"}, Status: &api.PoolStatus{Key: "cg/cg1"}}
	be := func(decommissioned, queryOff bool) *mysql.Backend {
		return &mysql.Backend{BackendID: "11", Host: "ddc-cg1-1.ddc-cg1.ns.svc.cluster.local", HeartbeatPort: 9050, Alive: true, LastHeartbeat: ptr.To("2026-12-20 07:00:00"),
			SystemDecommissioned: decommissioned, Status: fmt.Sprintf(`{"currentFragmentNum":0,"isLoadDisabled":false,"isQueryDisabled":%t}`, queryOff)}
	}
	err := p.CheckBackend(1, be(true, false), false)
	if err == nil || !strings.Contains(err.Error(), "FE shows it decommissioned") || !strings.Contains(err.Error(), "retiring it by hand") {
		t.Fatalf("decommissioned: %v", err)
	}
	err = p.CheckBackend(1, be(false, true), false)
	if err == nil || !strings.Contains(err.Error(), "with queries disabled") || strings.Contains(err.Error(), "retiring it by hand") {
		t.Fatalf("queries disabled: %v", err)
	}
	if err := p.CheckBackend(1, be(false, false), false); err != nil {
		t.Fatalf("serving member: %v", err)
	}
}

// Stage events of different steps differ, so that the parent's recorder,
// which drops an identical event for ten minutes, keeps all of them.
func TestEventMessagesNameTheStep(t *testing.T) {
	until := metav1.NewTime(time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC))
	later := metav1.NewTime(until.Add(5 * time.Minute))
	up := eventMessage(&api.PoolStatus{Key: "cg/cg1", Phase: "Verifying", Reason: "WaitingForPods", Action: &api.Action{From: 2, To: 3, StartedAt: until}})
	down := eventMessage(&api.PoolStatus{Key: "cg/cg1", Phase: "Verifying", Reason: "WaitingForPods", Action: &api.Action{From: 3, To: 2, StartedAt: until}})
	again := eventMessage(&api.PoolStatus{Key: "cg/cg1", Phase: "Verifying", Reason: "WaitingForPods", Action: &api.Action{From: 2, To: 3, StartedAt: later}})
	if up == down || up == again || up != "cg/cg1 step 2->3 started 2026-12-20T07:00:00Z WaitingForPods" {
		t.Fatalf("step events: %q %q %q", up, down, again)
	}
	if got := eventMessage(&api.PoolStatus{Key: "cg/cg1", Phase: "CoolingDown", NextActionAt: &until}); got != "cg/cg1 until 2026-12-20T07:00:00Z" {
		t.Fatalf("cooldown event: %q", got)
	}
	if got := eventMessage(&api.PoolStatus{Key: "cn", Phase: "Blocked", Reason: "SafetyCheckFailed", Message: "x"}); got != "cn SafetyCheckFailed x" {
		t.Fatalf("block event: %q", got)
	}
}
