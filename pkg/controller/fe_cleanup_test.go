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
	"testing"

	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		})
	}
}
