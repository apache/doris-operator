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
	"errors"
	"strings"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

type fakeDisaggregatedSubController struct {
	name      string
	clearErr  error
	statusErr error
}

func (f fakeDisaggregatedSubController) Sync(ctx context.Context, obj client.Object, volumes *sc.ExpansionReport) error {
	return nil
}

func (f fakeDisaggregatedSubController) ClearResources(ctx context.Context, obj client.Object) (bool, error) {
	return true, f.clearErr
}

func (f fakeDisaggregatedSubController) GetControllerName() string {
	return f.name
}

func (f fakeDisaggregatedSubController) UpdateComponentStatus(obj client.Object) error {
	return f.statusErr
}

var _ sc.DisaggregatedSubController = fakeDisaggregatedSubController{}

func TestReorganizeStatusConsidersMetaServiceHealth(t *testing.T) {
	tests := []struct {
		name              string
		metaServiceStatus dv1.MetaServiceStatus
		wantHealth        dv1.Health
	}{
		{
			name: "meta service not fully ready makes cluster yellow",
			metaServiceStatus: dv1.MetaServiceStatus{
				AvailableStatus: dv1.Available,
				Phase:           dv1.Reconciling,
			},
			wantHealth: dv1.Yellow,
		},
		{
			name: "meta service unavailable makes cluster red",
			metaServiceStatus: dv1.MetaServiceStatus{
				AvailableStatus: dv1.UnAvailable,
				Phase:           dv1.Reconciling,
			},
			wantHealth: dv1.Red,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ddc := &dv1.DorisDisaggregatedCluster{}
			ddc.Status.MetaServiceStatus = tt.metaServiceStatus
			ddc.Status.FEStatus.AvailableStatus = dv1.Available
			ddc.Status.FEStatus.Phase = dv1.Ready
			ddc.Status.ClusterHealth.CGCount = 1
			ddc.Status.ClusterHealth.CGAvailableCount = 1
			ddc.Status.ClusterHealth.CGFullAvailableCount = 1

			reconciler := &DisaggregatedClusterReconciler{
				Scs: map[string]sc.DisaggregatedSubController{
					"fake": fakeDisaggregatedSubController{name: "fake"},
				},
			}

			reconciler.reorganizeStatus(ddc, &metav1.Condition{Status: metav1.ConditionTrue})
			if ddc.Status.ClusterHealth.Health != tt.wantHealth {
				t.Fatalf("health = %s, want %s", ddc.Status.ClusterHealth.Health, tt.wantHealth)
			}
		})
	}
}

func TestMapFDBConfigMapToDDCs(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := dv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add DDC scheme: %v", err)
	}

	referencing := newTestDDC("doris-a", "cluster-a", "fdb-system", "fdb-a-config")
	unrelated := newTestDDC("doris-b", "cluster-b", "fdb-system", "fdb-b-config")
	directAddress := newTestDDC("doris-c", "cluster-c", "fdb-system", "fdb-a-config")
	directAddress.Spec.MetaService.FDB.Address = "fdb:direct@127.0.0.1:4500"
	reconciler := &DisaggregatedClusterReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(referencing, unrelated, directAddress).Build(),
	}

	requests := reconciler.mapFDBConfigMapToDDCs(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "fdb-system", Name: "fdb-a-config"},
	})

	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	if requests[0].Namespace != referencing.Namespace || requests[0].Name != referencing.Name {
		t.Fatalf("request = %s/%s, want %s/%s", requests[0].Namespace, requests[0].Name, referencing.Namespace, referencing.Name)
	}
}

func TestFDBConfigMapPredicate(t *testing.T) {
	p := fdbConfigMapPredicate()
	oldConfigMap := newTestFDBConfigMap("old-cluster-file")
	newConfigMap := newTestFDBConfigMap("new-cluster-file")
	sameConfigMap := oldConfigMap.DeepCopy()
	sameConfigMap.Annotations = map[string]string{"updated": "true"}
	withoutClusterFile := oldConfigMap.DeepCopy()
	delete(withoutClusterFile.Data, metaservice.FDBClusterFileKey)

	if !p.Create(event.CreateEvent{Object: oldConfigMap}) {
		t.Fatal("create event with cluster-file should pass")
	}
	if p.Update(event.UpdateEvent{ObjectOld: oldConfigMap, ObjectNew: sameConfigMap}) {
		t.Fatal("metadata-only update should not pass")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: oldConfigMap, ObjectNew: newConfigMap}) {
		t.Fatal("cluster-file update should pass")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: oldConfigMap, ObjectNew: withoutClusterFile}) {
		t.Fatal("cluster-file removal should pass")
	}
	if !p.Delete(event.DeleteEvent{Object: oldConfigMap}) {
		t.Fatal("delete event with cluster-file should pass")
	}
}

func newTestDDC(namespace, name, fdbNamespace, fdbConfigMap string) *dv1.DorisDisaggregatedCluster {
	return &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: dv1.DorisDisaggregatedClusterSpec{
			MetaService: dv1.MetaService{
				FDB: dv1.FDB{ConfigMapNamespaceName: dv1.NamespaceName{
					Namespace: fdbNamespace,
					Name:      fdbConfigMap,
				}},
			},
		},
	}
}

func newTestFDBConfigMap(clusterFile string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "fdb-system", Name: "fdb-a-config"},
		Data:       map[string]string{metaservice.FDBClusterFileKey: clusterFile},
	}
}

func TestCleanupErrorsAreReturned(t *testing.T) {
	failure := errors.New("PVC cleanup conflict")
	r := &DisaggregatedClusterReconciler{Scs: map[string]sc.DisaggregatedSubController{
		"compute": fakeDisaggregatedSubController{name: "compute", clearErr: failure},
	}}
	_, err := r.clearUnusedResources(context.Background(), &dv1.DorisDisaggregatedCluster{})
	if !errors.Is(err, failure) {
		t.Fatalf("cleanup error was lost: %v", err)
	}
}

func TestReconcileRefreshesExternalFDBWhileHealthy(t *testing.T) {
	for _, tc := range []struct {
		name, refNamespace, address string
		unhealthy                   bool
		interval                    time.Duration
	}{
		{name: "external reference", refNamespace: "fdb-system", interval: time.Minute},
		{name: "local reference uses existing watch", refNamespace: "doris-system"},
		{name: "direct address takes precedence", refNamespace: "fdb-system", address: "fdb:direct@fdb-0:4500"},
		{name: "unhealthy keeps faster retry", refNamespace: "fdb-system", unhealthy: true, interval: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := dv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "doris-system", Generation: 1,
				Annotations: map[string]string{runtimeconfig.PolicyAnnotation: runtimeconfig.Legacy}}}
			ddc.Spec.MetaService.FDB = dv1.FDB{Address: tc.address, ConfigMapNamespaceName: dv1.NamespaceName{Namespace: tc.refNamespace, Name: "fdb-config"}}
			ddc.Status.ObservedGeneration = 1
			ddc.Status.MetaServiceStatus.AvailableStatus = dv1.Available
			ddc.Status.MetaServiceStatus.Phase = dv1.Ready
			ddc.Status.FEStatus.AvailableStatus = dv1.Available
			ddc.Status.FEStatus.Phase = dv1.Ready
			ddc.Status.ClusterHealth.Health = dv1.Green
			ddc.Status.ClusterHealth.CGCount = 1
			ddc.Status.ClusterHealth.CGAvailableCount = 1
			ddc.Status.ClusterHealth.CGFullAvailableCount = 1
			if tc.unhealthy {
				ddc.Status.MetaServiceStatus.AvailableStatus = dv1.UnAvailable
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ddc).WithObjects(ddc).Build()
			r := &DisaggregatedClusterReconciler{Client: c, Scs: map[string]sc.DisaggregatedSubController{"fake": fakeDisaggregatedSubController{}}}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ddc)})
			if err != nil {
				t.Fatal(err)
			}
			if result.RequeueAfter != tc.interval {
				t.Fatalf("retry=%v, want %v", result.RequeueAfter, tc.interval)
			}
		})
	}
}

func TestDDCRolloutBetweenReplacements(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Generation: 5}}
	s := &ddc.Status
	s.MetaServiceStatus = dv1.MetaServiceStatus{Phase: dv1.Ready, AvailableStatus: dv1.Available}
	s.FEStatus = dv1.FEStatus{Phase: dv1.Ready, AvailableStatus: dv1.Available}
	s.ClusterHealth = dv1.ClusterHealth{CGCount: 2, CGAvailableCount: 2, CGFullAvailableCount: 1}
	s.ComputeGroupStatuses = []dv1.ComputeGroupStatus{
		{UniqueId: "stable", Phase: dv1.Ready},
		{UniqueId: "rolling", Phase: dv1.GracefulRolling, Replicas: 3, AvailableReplicas: 3, UpdatedReplicas: 1},
	}
	r := &DisaggregatedClusterReconciler{}
	applied := &metav1.Condition{Type: condition.Reconciled, Status: metav1.ConditionTrue, ObservedGeneration: 5}
	check := func(result *metav1.Condition, health dv1.Health, state metav1.ConditionStatus, reason, detail string) {
		t.Helper()
		r.reorganizeStatus(ddc, result)
		got := meta.FindStatusCondition(s.Conditions, condition.RolloutComplete)
		if got == nil || got.ObservedGeneration != ddc.Generation || got.Status != state || got.Reason != reason ||
			!strings.Contains(got.Message, detail) || s.ClusterHealth.Health != health {
			t.Fatalf("unexpected health %s, condition %+v", s.ClusterHealth.Health, got)
		}
	}
	check(applied, dv1.Yellow, metav1.ConditionFalse, "Progressing", "rolling: 1/3 updated, 3/3 ready")
	check(nil, dv1.Yellow, metav1.ConditionFalse, "Progressing", "1/3 updated")
	s.ComputeGroupStatuses[1].UpdatedReplicas = 3
	check(applied, dv1.Yellow, metav1.ConditionFalse, "Progressing", "GracefulRolling")
	s.ClusterHealth.CGFullAvailableCount = 2
	s.ComputeGroupStatuses[1].Phase = dv1.Ready
	s.FEStatus.Phase = dv1.GracefulRolling
	check(applied, dv1.Yellow, metav1.ConditionFalse, "Progressing", "frontends")
	s.FEStatus.Phase = dv1.Ready
	check(applied, dv1.Green, metav1.ConditionTrue, "Completed", "")
	r.Scs = map[string]sc.DisaggregatedSubController{"cg": fakeDisaggregatedSubController{statusErr: errors.New("read failed")}}
	check(applied, dv1.Yellow, metav1.ConditionUnknown, "ObservationFailed", "")
	r.Scs = nil
	check(nil, dv1.Yellow, metav1.ConditionUnknown, "ObservationFailed", "")
	check(&metav1.Condition{Status: metav1.ConditionFalse, Reason: condition.ReasonFERolloutBlocked, Message: "no quorum"}, dv1.Yellow, metav1.ConditionFalse, "Blocked", "no quorum")
	check(applied, dv1.Green, metav1.ConditionTrue, "Completed", "")
	s.ClusterHealth.CGAvailableCount = 1
	s.ClusterHealth.CGFullAvailableCount = 1
	check(applied, dv1.Red, metav1.ConditionFalse, "Progressing", "compute groups")
}

func TestDDCRolloutBlockedBeforeSync(t *testing.T) {
	ctx := context.Background()
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "warehouse", Generation: 3}}
	ddc.Status.ClusterHealth.Health = dv1.Green
	ddc.Status.Conditions = []metav1.Condition{{Type: condition.RolloutComplete, ObservedGeneration: 3, Status: metav1.ConditionTrue}}
	ddc.Spec.AuthSecretProviderClass = "unbound"
	api := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(ddc).WithObjects(ddc).Build()
	r := &DisaggregatedClusterReconciler{Client: api}
	key := client.ObjectKeyFromObject(ddc)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, key, ddc); err != nil {
		t.Fatal(err)
	}
	got := meta.FindStatusCondition(ddc.Status.Conditions, condition.RolloutComplete)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != "Blocked" || ddc.Status.ClusterHealth.Health == dv1.Green {
		t.Fatalf("old completion retained: %+v", ddc.Status)
	}
}
