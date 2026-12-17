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
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"strings"
	"testing"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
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
