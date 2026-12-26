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
	"slices"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileRemovedFE(t *testing.T) {
	for _, tc := range []struct {
		name            string
		deleting, retry bool
	}{
		{name: "remove FE"},
		{name: "retry partial cleanup", retry: true},
		{name: "delete cluster", deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cluster := availableDorisCluster()
			cluster.Spec.FeSpec = nil
			if tc.deleting {
				now := metav1.Now()
				cluster.DeletionTimestamp = &now
				cluster.Finalizers = []string{"test.example/hold"}
			}
			meta := func(name string) metav1.ObjectMeta {
				return metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{{Name: cluster.Name, UID: cluster.UID}}}
			}
			children := []client.Object{
				&appsv1.StatefulSet{ObjectMeta: meta("test-fe")},
				&corev1.Service{ObjectMeta: meta("test-fe-internal")},
				&corev1.Service{ObjectMeta: meta("test-fe-service")},
			}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: meta("test-fe-0")}
			fail := tc.retry
			denied := errors.New("service deletion denied")
			c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pvc).WithObjects(children...).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if fail && obj.GetName() == "test-fe-internal" {
						return denied
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			recorder := record.NewFakeRecorder(10)
			r := &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{feControllerName: fe.New(c, recorder)}}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			if fail {
				if _, err := r.Reconcile(ctx, req); !errors.Is(err, denied) {
					t.Fatalf("expected cleanup failure, got %v", err)
				}
				if err := c.Get(ctx, req.NamespacedName, cluster); err != nil || cluster.Status.FEStatus == nil {
					t.Fatalf("failed cleanup lost the previous FE status: %v", err)
				}
				fail = false
			}
			// The second pass must also work with no FE spec, status or children.
			for i := 0; i < 2; i++ {
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				if !tc.deleting {
					if err := c.Get(ctx, req.NamespacedName, cluster); err != nil || cluster.Status.FEStatus != nil {
						t.Fatalf("stale FE status after cleanup: %v", err)
					}
				}
				for _, child := range children {
					if err := c.Get(ctx, client.ObjectKeyFromObject(child), child); !apierrors.IsNotFound(err) {
						t.Errorf("%s still present: %v", child.GetName(), err)
					}
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err != nil {
					t.Fatalf("FE PVC not retained: %v", err)
				}
			}
			var events []string
			for _, event := range drainEvents(recorder) {
				if strings.HasPrefix(event, "Warning ComponentRemoved ") {
					events = append(events, event)
				}
			}
			if tc.deleting && len(events) != 0 {
				t.Errorf("the deletion of the cluster warns about its components: %q", events)
			}
			if !tc.deleting && (len(events) != 1 || !strings.Contains(events[0], "test-fe ") || !strings.Contains(events[0], "feSpec")) {
				t.Errorf("events about the removed FE: %q", events)
			}
		})
	}
}

// A cluster that was created again has no status. Its definition still decides
// which of the components that it left behind are deleted. Objects of others
// with the same names stay.
func TestReconcileRemovedComponentWithoutStatus(t *testing.T) {
	ctx := context.Background()
	names := map[string][]string{
		"fe":     {"test-fe", "test-fe-internal", "test-fe-service"},
		"be":     {"test-be", "test-be-internal", "test-be-service"},
		"cn":     {"test-cn", "test-cn-internal", "test-cn-service", "test-cn-autoscaler"},
		"broker": {"test-broker", "test-broker-internal"},
	}
	for component, names := range names {
		for _, owner := range []string{"test-uid", "other"} {
			t.Run(component+"/"+owner, func(t *testing.T) {
				cluster := availableDorisCluster()
				cluster.Spec, cluster.Status = dorisv1.DorisClusterSpec{}, dorisv1.DorisClusterStatus{}
				var children []client.Object
				for i, name := range names {
					object := metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{{Name: cluster.Name, UID: types.UID(owner)}}}
					switch {
					case i == 0:
						// Its Pods still stop while the Operator comes back.
						object.Finalizers = []string{"test.example/hold"}
						children = append(children, &appsv1.StatefulSet{ObjectMeta: object, Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}}})
					case strings.HasSuffix(name, "-autoscaler"):
						children = append(children, &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: object})
					default:
						children = append(children, &corev1.Service{ObjectMeta: object})
					}
				}
				c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).WithObjects(children...).Build()
				recorder := record.NewFakeRecorder(10)
				r := &DorisClusterReconciler{Client: c, Recorder: recorder, Scs: map[string]sc.SubController{
					feControllerName: fe.New(c, recorder), beControllerName: be.New(c, recorder), cnControllerName: cn.New(c, recorder), brokerControllerName: broker.New(c, recorder)}}
				for i := 0; i < 2; i++ {
					if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
						t.Fatal(err)
					}
				}
				for _, child := range children {
					err := c.Get(ctx, client.ObjectKeyFromObject(child), child)
					deleted := apierrors.IsNotFound(err) || err == nil && !child.GetDeletionTimestamp().IsZero()
					if deleted != (owner != "other") {
						t.Errorf("deleted %s: %t, %v", child.GetName(), deleted, err)
					}
				}
				events := slices.DeleteFunc(drainEvents(recorder), func(event string) bool { return !strings.HasPrefix(event, "Warning ComponentRemoved ") })
				if owner == "other" && len(events) != 0 {
					t.Errorf("events about objects of another owner: %q", events)
				}
				if owner != "other" && (len(events) != 1 || !strings.Contains(events[0], component+"Spec") || !strings.Contains(events[0], "PVCs are kept")) {
					t.Errorf("events about the removed %s: %q", component, events)
				}
			})
		}
	}
}

// Without autoScalingPolicy, cnSpec sets the replicas of the CN, so an
// autoscaler that an earlier cluster of the same name left behind has to go.
func TestCNWithoutPolicyDropsItsAutoscaler(t *testing.T) {
	ctx := context.Background()
	cluster := availableDorisCluster()
	cluster.Spec.CnSpec = &dorisv1.CnSpec{}
	object := func(name, owner string) *autoscalingv2.HorizontalPodAutoscaler {
		return &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{{Name: cluster.Name, UID: types.UID(owner)}}}}
	}
	for _, tc := range []struct {
		scaler *autoscalingv2.HorizontalPodAutoscaler
		policy bool
		gone   bool
	}{
		{scaler: object("test-cn-autoscaler", "test-uid"), gone: true},
		{scaler: object("test-cn-autoscaler", "test-uid"), policy: true},
		{scaler: object("test-cn-autoscaler", "other")},
		{scaler: object("doris-scale-1", "test-uid")},
	} {
		cluster.Spec.CnSpec.AutoScalingPolicy = nil
		if tc.policy {
			cluster.Spec.CnSpec.AutoScalingPolicy = &dorisv1.AutoScalingPolicy{}
		}
		c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(tc.scaler).Build()
		if _, err := cn.New(c, record.NewFakeRecorder(10)).ClearResources(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(tc.scaler), tc.scaler); apierrors.IsNotFound(err) != tc.gone {
			t.Errorf("%s of %s with policy %t: %v", tc.scaler.Name, tc.scaler.OwnerReferences[0].UID, tc.policy, err)
		}
	}
}
