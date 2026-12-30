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

package cn

import (
	"context"
	"errors"
	"fmt"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"strings"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCNMembershipExcludesOrdinaryBE(t *testing.T) {
	p := &scaling.Pool{Status: &api.PoolStatus{Key: "cn"}, STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-cn"}, Spec: app.StatefulSetSpec{ServiceName: "d-cn-internal", Replicas: ptr.To(int32(1))}}, Pods: map[string]*core.Pod{"d-cn-0": {ObjectMeta: metav1.ObjectMeta{Name: "d-cn-0", Namespace: "ns"}}}}
	valid := mysql.Backend{BackendID: "10", Host: "d-cn-0.d-cn-internal.ns.svc.cluster.local", NodeRole: "computation", Alive: true, HeartbeatPort: 9050, LastHeartbeat: ptr.To("2026-12-17 01:00:00"), Status: `{"isQueryDisabled":false,"isLoadDisabled":false,"currentFragmentNum":0}`}
	be := valid
	be.BackendID = "9"
	be.Host = "d-be-0.d-be-internal.ns.svc.cluster.local"
	view, err := readView(p, []*mysql.Backend{&be, &valid}, false)
	if err != nil || view.last != &valid {
		t.Fatal(view, err)
	}
	for _, change := range []func(*mysql.Backend){
		func(b *mysql.Backend) { b.NodeRole = "mix" },
		func(b *mysql.Backend) { b.NodeRole = "" },
		func(b *mysql.Backend) { b.TabletNum = 1 },
		func(b *mysql.Backend) { b.Host = "d-cn-0.d-cn-internal.other.svc.cluster.local" },
		func(b *mysql.Backend) { b.Alive = false },
		func(b *mysql.Backend) { b.Status = "{}" },
		func(b *mysql.Backend) { b.SystemDecommissioned = true },
	} {
		bad := valid
		change(&bad)
		if _, err := readView(p, []*mysql.Backend{&be, &bad}, false); err == nil {
			t.Fatalf("unsafe CN accepted: %+v", bad)
		}
	}
	p.Status.Action = &api.Action{BackendID: "10", Endpoint: scaling.Endpoint(&valid), RetainedHash: view.retained}
	if _, err := readView(p, []*mysql.Backend{&be}, true); err != nil {
		t.Fatal(err)
	}
	be.BackendID = "99"
	if _, err := readView(p, []*mysql.Backend{&be}, true); err == nil {
		t.Fatal("ordinary BE replacement went unnoticed")
	}
}

func TestShrinkCheckSurvivesEndOfInspection(t *testing.T) {
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db := &mysql.DB{DB: sqlx.NewDb(raw, "mysql")}
	mock.ExpectQuery("ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission'").WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("false"))
	mock.ExpectClose()
	check := shrinkCheck(context.Background(), &scaling.Pool{}, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := check(); err == nil || !strings.Contains(err.Error(), "drop_backend_after_decommission=true") {
		t.Fatalf("missing preflight result: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A saved Disabling or Restoring stage must not depend on its first
// statement. It can fail, for example without NODE privilege, or never run.
func TestSchedulingChangeIsSentAgainUntilAnFEShowsIt(t *testing.T) {
	ctx := context.Background()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{scheme.AddToScheme, v1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	owner := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "ns", UID: "cluster"}}
	st := &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-cn", Namespace: "ns", UID: "workload"}, Spec: app.StatefulSetSpec{Replicas: ptr.To(int32(2)), ServiceName: "d-cn-internal"}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "d-cn-1", Namespace: "ns", UID: "pod"}}
	other := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "d-cn-0", Namespace: "ns", UID: "other"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner, st, pod, other).Build()
	// Guard compares resource versions with this snapshot.
	for _, o := range []client.Object{owner, st, pod, other} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
			t.Fatal(err)
		}
	}
	stays := &mysql.Backend{BackendID: "9", Host: "d-cn-0.d-cn-internal.ns", NodeRole: "computation", Alive: true, HeartbeatPort: 9050, LastHeartbeat: ptr.To("2026-12-17 01:00:00"),
		Status: `{"isQueryDisabled":false,"isLoadDisabled":false,"currentFragmentNum":0}`}
	const endpoint = "d-cn-1.d-cn-internal.ns:9050"
	view := func(disabled bool) []*mysql.Backend {
		leaves := *stays
		leaves.BackendID, leaves.Host = "10", "d-cn-1.d-cn-internal.ns"
		leaves.Status = fmt.Sprintf(`{"isQueryDisabled":%t,"isLoadDisabled":%t,"currentFragmentNum":0}`, disabled, disabled)
		return []*mysql.Backend{stays, &leaves}
	}
	// The list of the master comes first.
	none, all, masterOnly := [][]*mysql.Backend{view(false), view(false)}, [][]*mysql.Backend{view(true), view(true)}, [][]*mysql.Backend{view(true), view(false)}
	modify := func(disabled bool) string {
		return fmt.Sprintf(`ALTER SYSTEM MODIFY BACKEND "10" SET ("disable_query"="%t","disable_load"="%t")`, disabled, disabled)
	}
	const config = "ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission'"
	denied := errors.New("Error 1227 (42000): errCode = 2, detailMessage = Access denied; you need (at least one of) the NODE privilege(s) for this operation")
	for _, tc := range []struct {
		name     string
		stage    string
		approved bool
		views    [][]*mysql.Backend
		sql      func(sqlmock.Sqlmock)
		err      string
		next     string
		saves    int
	}{
		{name: "failed disable is sent again", stage: "Disabling", approved: true, views: none, sql: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(config).WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("true"))
			m.ExpectExec(modify(true)).WillReturnError(denied)
		}, err: "NODE privilege", next: "Disabling"},
		{name: "disable succeeds after the privilege returns", stage: "Disabling", approved: true, views: none, sql: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(config).WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("true"))
			m.ExpectExec(modify(true)).WillReturnResult(sqlmock.NewResult(0, 0))
		}, next: "Disabling"},
		{name: "prerequisite is checked before sending again", stage: "Disabling", approved: true, views: none, sql: func(m sqlmock.Sqlmock) {
			m.ExpectQuery(config).WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow("false"))
		}, err: "drop_backend_after_decommission=true", next: "Disabling"},
		{name: "partial disable waits for the other FEs", stage: "Disabling", approved: true, views: masterOnly, err: "waiting for disabled CN scheduling on all FEs", next: "Disabling"},
		{name: "Paused cancels a disable that never took effect", stage: "Disabling", views: none, sql: func(m sqlmock.Sqlmock) {
			m.ExpectExec(modify(false)).WillReturnError(denied)
		}, err: "NODE privilege", next: "Restoring", saves: 1},
		{name: "Paused cancels a partial disable", stage: "Disabling", views: masterOnly, sql: func(m sqlmock.Sqlmock) {
			m.ExpectExec(modify(false)).WillReturnResult(sqlmock.NewResult(0, 0))
		}, next: "Restoring", saves: 1},
		{name: "failed restore is sent again", stage: "Restoring", views: all, sql: func(m sqlmock.Sqlmock) {
			m.ExpectExec(modify(false)).WillReturnError(denied)
		}, err: "NODE privilege", next: "Restoring"},
		{name: "partial restore waits for the other FEs", stage: "Restoring", views: [][]*mysql.Backend{view(false), view(true)}, next: "Restoring"},
		{name: "restore on every FE cancels", stage: "Restoring", views: none},
		{name: "a later change by someone else is not overridden", stage: "WaitingForDrain", approved: true, views: none},
		{name: "Paused restores after the disable", stage: "WaitingForDrain", views: all, sql: func(m sqlmock.Sqlmock) {
			m.ExpectExec(modify(false)).WillReturnResult(sqlmock.NewResult(0, 0))
		}, next: "Restoring", saves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if tc.sql != nil {
				tc.sql(mock)
			}
			saves := 0
			p := &scaling.Pool{Client: c, Owner: owner.DeepCopy(), STS: st.DeepCopy(), Pods: map[string]*core.Pod{pod.Name: pod.DeepCopy(), other.Name: other.DeepCopy()},
				Status: &api.PoolStatus{Key: "cn", Phase: tc.stage, Action: &api.Action{ID: "a", From: 2, To: 1, Ordinal: 1, Stage: tc.stage, BackendID: "10", Endpoint: endpoint}},
				Save:   func(context.Context) error { saves++; return nil }}
			view, _ := readView(p, tc.views[0], true)
			p.Status.Action.RetainedHash = view.retained
			refusal := ""
			if !tc.approved {
				refusal = "the mode is not Auto any more"
			}
			err = advance(ctx, p, &mysql.DB{DB: sqlx.NewDb(raw, "mysql")}, tc.views, refusal)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if saves != tc.saves {
				t.Fatalf("%d saves, want %d", saves, tc.saves)
			}
			if tc.next == "" {
				if p.Status.Action != nil || p.Status.Phase != "Cancelled" {
					t.Fatalf("not cancelled: %+v", p.Status)
				}
				return
			}
			if p.Status.Action == nil || p.Status.Action.Stage != tc.next || p.Status.Phase != tc.next {
				t.Fatalf("stage %+v, want %s", p.Status, tc.next)
			}
		})
	}
}

// A CN that has just become Ready may still be registering; a dead backend
// outside the pool is named so that a DBA can find it.
func TestCNRegistrationWaitAndStaleBackendMessage(t *testing.T) {
	now := time.Now()
	ready := func(age time.Duration) []core.PodCondition {
		return []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-age))}}
	}
	sts := &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-cn"}, Spec: app.StatefulSetSpec{ServiceName: "d-cn-internal", Replicas: ptr.To(int32(1))}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "d-cn-0", Namespace: "ns"}, Status: core.PodStatus{Conditions: ready(time.Minute)}}
	p := &scaling.Pool{Status: &api.PoolStatus{Key: "cn"}, STS: sts, Pods: map[string]*core.Pod{"d-cn-0": pod}}
	if _, err := readView(p, nil, false); err == nil || !strings.Contains(err.Error(), "is not registered") {
		t.Fatalf("unregistered CN accepted: %v", err)
	} else if reason, ok := scaling.WaitReason(err); !ok || reason != "WaitingForRegistration" {
		t.Fatalf("a joining CN must be a wait: %v", err)
	}
	pod.Status.Conditions = ready(time.Hour)
	if _, err := readView(p, nil, false); err == nil {
		t.Fatal("unregistered CN accepted")
	} else if _, ok := scaling.WaitReason(err); ok {
		t.Fatalf("an old unregistered CN must block: %v", err)
	}
	valid := &mysql.Backend{BackendID: "10", Host: "d-cn-0.d-cn-internal.ns.svc.cluster.local", NodeRole: "computation", Alive: true, HeartbeatPort: 9050, LastHeartbeat: ptr.To("2026-12-17 01:00:00"), Status: `{"isQueryDisabled":false,"isLoadDisabled":false,"currentFragmentNum":0}`}
	// A backend that never sent a heartbeat is still registering, such as
	// the regular BE of a new cluster.
	fresh := &mysql.Backend{BackendID: "12", Host: "d-be-0.d-be-internal.ns.svc.cluster.local", HeartbeatPort: 9050}
	if _, err := readView(p, []*mysql.Backend{valid, fresh}, false); err == nil {
		t.Fatal("registering backend accepted")
	} else if reason, ok := scaling.WaitReason(err); !ok || reason != "WaitingForRegistration" {
		t.Fatalf("a registering backend must be a wait: %v", err)
	}
	stale := &mysql.Backend{BackendID: "11", Host: "d-cn-1.d-cn-internal.ns.svc.cluster.local", HeartbeatPort: 9050, NodeRole: "computation", LastHeartbeat: ptr.To("2026-12-17 00:59:00")}
	_, err := readView(p, []*mysql.Backend{valid, stale}, false)
	if err == nil || !strings.Contains(err.Error(), "BackendId 11 at d-cn-1.d-cn-internal.ns.svc.cluster.local:9050") || !strings.Contains(err.Error(), "ALTER SYSTEM DROPP BACKEND") {
		t.Fatalf("stale backend not named: %v", err)
	}
	if _, ok := scaling.WaitReason(err); ok {
		t.Fatalf("a dead leftover must block: %v", err)
	}
}
