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
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// clusterCalls counts the calls of the only component of a scripted cluster.
type clusterCalls struct{ syncs, clears int }

// scriptedCluster returns a cluster of either kind and its reconciler.
func scriptedCluster(t *testing.T, kind string, edit func(client.Object), children []client.Object, funcs interceptor.Funcs) (client.Client, client.Object, reconcile.Reconciler, *record.FakeRecorder, *clusterCalls) {
	t.Helper()
	calls, recorder := &clusterCalls{}, record.NewFakeRecorder(100)
	var err error
	var cluster client.Object
	object := metav1.ObjectMeta{Name: "d", Namespace: "test", UID: "cluster-uid", Generation: 1}
	if kind == "DorisCluster" {
		cluster = &dorisv1.DorisCluster{TypeMeta: metav1.TypeMeta{APIVersion: dorisv1.GroupVersion.String(), Kind: kind}, ObjectMeta: object}
	} else {
		cluster = &dv1.DorisDisaggregatedCluster{TypeMeta: metav1.TypeMeta{APIVersion: dv1.GroupVersion.String(), Kind: kind}, ObjectMeta: object,
			Spec: dv1.DorisDisaggregatedClusterSpec{ComputeGroups: []dv1.ComputeGroup{{UniqueId: "cg_1"}}}}
	}
	if edit != nil {
		edit(cluster)
	}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).WithObjects(children...).WithInterceptorFuncs(funcs).Build()
	if kind == "DorisCluster" {
		return c, cluster, &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{
			"be": scriptedDcrController{"beController", &err, &calls.syncs, &calls.clears}}}, recorder, calls
	}
	return c, cluster, &DisaggregatedClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.DisaggregatedSubController{
		"cg": countingDdcController{scriptedDdcController{"disaggregatedComputeGroupsController", &err, &calls.clears}, calls}}}, recorder, calls
}

type countingDdcController struct {
	scriptedDdcController
	calls *clusterCalls
}

func (f countingDdcController) Sync(context.Context, client.Object, *sc.ExpansionReport) error {
	f.calls.syncs++
	return nil
}

var clusterKinds = []string{"DorisCluster", "DorisDisaggregatedCluster"}

// "kubectl delete --cascade=orphan" deletes only the cluster resource. The API
// server then sets the orphan finalizer, and the workloads must keep running.
func TestOrphanDeletionKeepsWorkloads(t *testing.T) {
	for _, kind := range clusterKinds {
		t.Run(kind, func(t *testing.T) {
			_, cluster, r, _, calls := scriptedCluster(t, kind, func(cluster client.Object) {
				now := metav1.Now()
				cluster.SetDeletionTimestamp(&now)
				cluster.SetFinalizers([]string{metav1.FinalizerOrphanDependents})
			}, nil, interceptor.Funcs{})
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
				t.Fatal(err)
			}
			if *calls != (clusterCalls{}) {
				t.Errorf("the Operator touched the workloads: %+v", *calls)
			}
		})
		t.Run(kind+"/not deleted", func(t *testing.T) {
			_, cluster, r, _, calls := scriptedCluster(t, kind, func(cluster client.Object) {
				cluster.SetFinalizers([]string{metav1.FinalizerOrphanDependents})
			}, nil, interceptor.Funcs{})
			for i := 0; i < 2; i++ {
				if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
					t.Fatal(err)
				}
			}
			if calls.syncs == 0 {
				t.Error("the finalizer alone stopped the management of the cluster")
			}
		})
	}
}

// An object whose owner cannot be written, for example because an admission
// policy refuses it, shows up in the status and does not hold back the others.
func TestFailedAdoptionIsReported(t *testing.T) {
	for _, kind := range clusterKinds {
		t.Run(kind, func(t *testing.T) {
			object := func(name string) metav1.ObjectMeta {
				return metav1.ObjectMeta{Name: name, Namespace: "test", Labels: map[string]string{dorisv1.OwnerReference: "d", dv1.DorisDisaggregatedClusterName: "d"}}
			}
			refused := true
			c, cluster, r, recorder, calls := scriptedCluster(t, kind, nil, []client.Object{
				&appsv1.StatefulSet{ObjectMeta: object("d-fe")}, &corev1.Service{ObjectMeta: object("d-fe-internal")},
			}, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if refused && obj.GetName() == "d-fe" {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "statefulsets"}, "d-fe", errors.New("denied by a policy"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			reconcile := func() error {
				_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
				return err
			}
			if err := reconcile(); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "adopt StatefulSet d-fe") {
				t.Errorf("got error %v", err)
			}
			if calls.syncs != 0 {
				t.Error("managed the cluster without its StatefulSet")
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatal(err)
			}
			if reconciled := meta.FindStatusCondition(*clusterConditions(cluster), condition.Reconciled); reconciled == nil || reconciled.Status != metav1.ConditionFalse {
				t.Errorf("the status does not report the failure: %+v", reconciled)
			}
			if events := strings.Join(drainEvents(recorder), "\n"); !strings.Contains(events, "Service d-fe-internal") || strings.Contains(events, "StatefulSet d-fe") {
				t.Errorf("events: %s", events)
			}
			refused = false
			for i := 0; i < 2; i++ {
				if err := reconcile(); err != nil {
					t.Fatal(err)
				}
			}
			if calls.syncs == 0 {
				t.Error("the cluster is still not managed")
			}
		})
	}
}

// Objects of the cluster can lose their owner. The Operator recognizes them by
// their label and name and makes the cluster their owner again before it does
// anything else. It leaves the objects of others alone.
func TestAdoptOwnerlessObjects(t *testing.T) {
	statefulSet := func(object metav1.ObjectMeta) client.Object { return &appsv1.StatefulSet{ObjectMeta: object} }
	service := func(object metav1.ObjectMeta) client.Object { return &corev1.Service{ObjectMeta: object} }
	scaler := func(object metav1.ObjectMeta) client.Object {
		return &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: object}
	}
	dcr, ddc := dorisv1.OwnerReference, dv1.DorisDisaggregatedClusterName
	group := func(id string) map[string]string {
		return map[string]string{ddc: "d", dv1.DorisDisaggregatedComputeGroupUniqueId: id}
	}
	type child struct {
		build  func(metav1.ObjectMeta) client.Object
		name   string
		labels map[string]string
		edit   func(*metav1.ObjectMeta)
	}
	// The elasticity engine of this very cluster holds the replicas.
	pooled := func(object *metav1.ObjectMeta) { object.Annotations[scaling.Marker] = "cluster-uid/pool" }
	owned := map[string][]child{
		"DorisCluster": {
			{statefulSet, "d-fe", map[string]string{dcr: "d"}, nil},
			{statefulSet, "d-cn", map[string]string{dcr: "d"}, pooled},
			{statefulSet, "d-broker", map[string]string{dcr: "d"}, nil},
			{service, "d-fe-internal", map[string]string{dcr: "d"}, nil},
			{service, "d-fe-service", map[string]string{dcr: "d"}, nil},
			{scaler, "d-cn-autoscaler", map[string]string{dcr: "d"}, nil},
		},
		"DorisDisaggregatedCluster": {
			{statefulSet, "d-ms", map[string]string{ddc: "d"}, nil},
			{statefulSet, "d-fe", map[string]string{ddc: "d"}, nil},
			{statefulSet, "d-cg-1", group("cg_1"), pooled},
			// This compute group is not in the cluster any more.
			{statefulSet, "d-cg-2", group("cg_2"), nil},
			{service, "d-ms", map[string]string{ddc: "d"}, nil},
			{service, "d-fe", map[string]string{ddc: "d"}, nil},
			{service, "d-fe-internal", map[string]string{ddc: "d"}, nil},
			{service, "d-cg-2", group("cg_2"), nil},
			{service, "d-cg-2-external", group("cg_2"), nil},
		},
	}
	now := metav1.Now()
	foreign := func(object *metav1.ObjectMeta) {
		object.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Other", Name: "d", UID: "other"}}
	}
	deleting := func(object *metav1.ObjectMeta) {
		object.DeletionTimestamp, object.Finalizers = &now, []string{"test.example/hold"}
	}
	others := map[string][]child{
		"DorisCluster": {
			{service, "copied-labels", map[string]string{dcr: "d"}, nil},
			{service, "d-be-service", map[string]string{dcr: "e"}, nil},
			{statefulSet, "d-be", nil, nil},
			{service, "d-be-internal", map[string]string{dcr: "d"}, foreign},
			{service, "d-cn-service", map[string]string{dcr: "d"}, deleting},
		},
		"DorisDisaggregatedCluster": {
			{service, "copied-labels", group("cg_1"), nil},
			{service, "d-cg-1", map[string]string{ddc: "e", dv1.DorisDisaggregatedComputeGroupUniqueId: "cg_1"}, nil},
			{statefulSet, "d-cg-3", group("cg_1"), nil},
			{statefulSet, "d-cg-4", group("cg_4"), foreign},
			{service, "d-cg-1-external", group("cg_1"), deleting},
		},
	}
	for _, kind := range clusterKinds {
		t.Run(kind, func(t *testing.T) {
			var children []client.Object
			var want []string
			for i, list := range [][]child{owned[kind], others[kind]} {
				for _, child := range list {
					// The annotation names the former cluster.
					object := metav1.ObjectMeta{Name: child.name, Namespace: "test", Labels: child.labels, Annotations: map[string]string{scaling.Marker: "former-uid/cn", "kept": "yes"}}
					if child.edit != nil {
						child.edit(&object)
					}
					children = append(children, child.build(object))
					if i == 0 {
						want = append(want, fmt.Sprintf("%T %s", children[len(children)-1], child.name))
					}
				}
			}
			// The cache does not know yet that one object is gone, and it takes
			// longer to know the last version of another one.
			changed := apierrors.NewConflict(schema.GroupResource{Resource: "objects"}, "d-fe", nil)
			refuse := map[string][]error{
				"d-fe":          {changed, changed, changed},
				"d-fe-internal": {apierrors.NewNotFound(schema.GroupResource{Resource: "objects"}, "d-fe-internal")},
			}
			patched, syncedBefore := 0, false
			var calls *clusterCalls
			c, cluster, r, recorder, counted := scriptedCluster(t, kind, nil, children, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if len(obj.GetOwnerReferences()) != 0 {
						patched++
						syncedBefore = syncedBefore || calls.syncs != 0
						if data, err := patch.Data(obj); err != nil || !strings.Contains(string(data), "resourceVersion") {
							t.Errorf("the write can meet another version of %s: %s, %v", obj.GetName(), data, err)
						}
					}
					if errs := refuse[obj.GetName()]; len(errs) != 0 {
						refuse[obj.GetName()] = errs[1:]
						return errs[0]
					}
					return c.Patch(ctx, obj, patch, opts...)
				}})
			calls = counted
			for i := 0; i < 6; i++ {
				patched = 0
				if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
					t.Fatal(err)
				}
				if patched != 0 && calls.syncs != 0 {
					t.Errorf("round %d wrote the owner of %d objects and managed the cluster as well", i, patched)
				}
			}
			if len(refuse["d-fe"]) != 0 || syncedBefore || calls.syncs == 0 {
				t.Errorf("not refused: %v, managed before the adoption=%t, reconciled %d times", refuse, syncedBefore, calls.syncs)
			}
			var got []string
			for _, list := range []client.ObjectList{&appsv1.StatefulSetList{}, &corev1.ServiceList{}, &autoscalingv2.HorizontalPodAutoscalerList{}} {
				if err := c.List(context.Background(), list); err != nil {
					t.Fatal(err)
				}
				if err := meta.EachListItem(list, func(item runtime.Object) error {
					obj := item.(client.Object)
					if refs := obj.GetOwnerReferences(); len(refs) == 1 && refs[0].UID == cluster.GetUID() {
						annotations := map[string]string{"kept": "yes"}
						if name := obj.GetName(); name == "d-cn" || name == "d-cg-1" {
							annotations[scaling.Marker] = "cluster-uid/pool"
						}
						if !maps.Equal(obj.GetAnnotations(), annotations) {
							t.Errorf("%s has the annotations %v", obj.GetName(), obj.GetAnnotations())
						}
						if refs[0].Kind != kind || refs[0].Name != "d" || refs[0].APIVersion == "" {
							t.Errorf("%s has the owner %+v", obj.GetName(), refs[0])
						}
						got = append(got, fmt.Sprintf("%T %s", obj, obj.GetName()))
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("adopted %q, want %q", got, want)
			}
			var events string
			for _, event := range drainEvents(recorder) {
				if strings.HasPrefix(event, "Normal OwnerRestored ") {
					events += event
				}
			}
			for _, child := range owned[kind] {
				if !strings.Contains(events, child.name) {
					t.Errorf("no event names %s: %q", child.name, events)
				}
			}
		})
	}
}
