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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	app "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func warmupPool(tables ...api.Table) *Pool {
	return &Pool{
		Policy:  &api.Policy{Warmup: &api.Warmup{Mode: "Explicit", Tables: tables}},
		Status:  &api.PoolStatus{Key: "cg/cg1", RecommendedReplicas: 3},
		STS:     &app.StatefulSet{Spec: app.StatefulSetSpec{Replicas: ptr.To(int32(2))}},
		engine:  &Engine{},
		memoKey: "ddc/cg/cg1",
		now:     time.Now(),
	}
}

func tableQuery(db, table string) string {
	return regexp.QuoteMeta("SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = '" + db + "' AND TABLE_NAME = '" + table + "'")
}

// A missing table or partition of the Explicit list stops the scale-out
// before a member is added.
func TestWarmupTablesAreCheckedBeforeAScaleOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tables []api.Table
		expect func(sqlmock.Sqlmock)
		want   string
	}{
		{name: "all present", tables: []api.Table{{Database: "h383", Table: "hot"}, {Database: "h383", Table: "hot", Partition: "p_today"}},
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("hot"))
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("hot"))
				m.ExpectQuery(regexp.QuoteMeta("SHOW PARTITIONS FROM `h383`.`hot` WHERE PartitionName = 'p_today'")).
					WillReturnRows(sqlmock.NewRows([]string{"PartitionId", "PartitionName"}).AddRow("1", "p_today"))
			}},
		{name: "missing table", tables: []api.Table{{Database: "h383", Table: "hot"}, {Database: "h383", Table: "nosuch"}},
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("hot"))
				m.ExpectQuery(tableQuery("h383", "nosuch")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}))
			},
			want: "warmup.tables[1]: FE has no table h383.nosuch"},
		{name: "missing partition", tables: []api.Table{{Database: "h383", Table: "hot", Partition: "p_nosuch"}},
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow("hot"))
				m.ExpectQuery(regexp.QuoteMeta("SHOW PARTITIONS FROM `h383`.`hot` WHERE PartitionName = 'p_nosuch'")).
					WillReturnRows(sqlmock.NewRows([]string{"PartitionId", "PartitionName"}))
			},
			want: "warmup.tables[0]: table h383.hot has no partition p_nosuch"},
		{name: "FE rejects the check", tables: []api.Table{{Database: "h383", Table: "hot"}},
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnError(&gomysql.MySQLError{Number: 1105, Message: "errCode = 2, detailMessage = Access denied"})
			},
			want: "warmup.tables[0] h383.hot: FE answered Error 1105"},
		{name: "no answer leaves the check to the step", tables: []api.Table{{Database: "h383", Table: "hot"}},
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tableQuery("h383", "hot")).WillReturnError(errors.New("connection refused"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			db := &mysql.DB{DB: sqlx.NewDb(conn, "mysql")}
			defer db.Close()
			tc.expect(mock)
			p := warmupPool(tc.tables...)
			p.CheckWarmupTables(context.Background(), db)
			if tc.want == "" && p.warmupProblem != "" || tc.want != "" && !strings.Contains(p.warmupProblem, tc.want) {
				t.Fatalf("problem = %q, want %q", p.warmupProblem, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			// A recent definite answer is reused instead of asking FE again.
			if tc.name != "no answer leaves the check to the step" {
				again := warmupPool(tc.tables...)
				again.engine = p.engine
				again.CheckWarmupTables(context.Background(), db)
				if again.warmupProblem != p.warmupProblem {
					t.Fatalf("cached problem = %q", again.warmupProblem)
				}
			}
		})
	}
}

// Without a pending scale-out, FE is not asked.
func TestWarmupTablesAreNotCheckedWithoutAScaleOut(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db := &mysql.DB{DB: sqlx.NewDb(conn, "mysql")}
	defer db.Close()
	p := warmupPool(api.Table{Database: "h383", Table: "nosuch"})
	p.Status.RecommendedReplicas = 2
	p.CheckWarmupTables(context.Background(), db)
	if p.warmupProblem != "" {
		t.Fatalf("problem %q", p.warmupProblem)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// In the pass in which the HPA raises its recommendation, the status still has
// the previous one. The check reads the scale target, so the step that the
// same pass could approve is held.
func TestWarmupTablesAreCheckedInThePassTheHPARaisesItsRecommendation(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db := &mysql.DB{DB: sqlx.NewDb(conn, "mysql")}
	defer db.Close()
	mock.ExpectQuery(tableQuery("h383", "nosuch")).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}))
	p := warmupPool(api.Table{Database: "h383", Table: "nosuch"})
	p.Owner = &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "ns", UID: "ddc"}}
	p.Status.RecommendedReplicas = 2
	target := &api.DorisScaleTarget{ObjectMeta: p.metadata(), Spec: api.TargetSpec{Replicas: 3}}
	p.Status.TargetName = target.Name
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	p.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(target).Build()
	p.CheckWarmupTables(context.Background(), db)
	if !strings.Contains(p.warmupProblem, "FE has no table h383.nosuch") || p.Status.RecommendedReplicas != 3 {
		t.Fatalf("problem %q, recommendation %d", p.warmupProblem, p.Status.RecommendedReplicas)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
