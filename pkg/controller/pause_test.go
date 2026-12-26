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
	"fmt"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Both kinds of clusters stay as they are while the pause annotation is true.
// A cluster that is being deleted is cleaned up all the same.
func TestPausedCluster(t *testing.T) {
	for _, kind := range clusterKinds {
		for _, key := range []string{dorisv1.AnnotationReconcilePaused, dorisv1.AnnotationReconcilePausedLegacy} {
			for _, tc := range []struct {
				value    string
				deleting bool
				paused   bool
				event    string
			}{
				{value: "true", paused: true, event: "Normal ReconcilePaused"},
				{value: "true", deleting: true},
				{value: "false"},
				{value: ""},
				{value: "True", event: "Warning InvalidPauseAnnotation"},
				{value: "yes", event: "Warning InvalidPauseAnnotation"},
			} {
				t.Run(fmt.Sprintf("%s/%s=%s/deleting=%t", kind, key, tc.value, tc.deleting), func(t *testing.T) {
					fe := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-fe", Namespace: "test", Labels: map[string]string{dorisv1.OwnerReference: "d", dv1.DorisDisaggregatedClusterName: "d"}}}
					var children []client.Object
					if tc.paused {
						children = append(children, fe)
					}
					c, cluster, r, recorder, calls := scriptedCluster(t, kind, func(cluster client.Object) {
						cluster.SetAnnotations(map[string]string{key: tc.value})
						if tc.deleting {
							now := metav1.Now()
							cluster.SetDeletionTimestamp(&now)
							cluster.SetFinalizers([]string{"test.example/hold"})
						}
					}, children, interceptor.Funcs{})
					result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
					if err != nil {
						t.Fatal(err)
					}
					if paused := calls.syncs+calls.clears == 0; paused != tc.paused {
						t.Fatalf("paused = %t, want %t: %+v", paused, tc.paused, *calls)
					}
					if tc.paused && !result.IsZero() {
						t.Errorf("a paused cluster is reconciled again: %+v", result)
					}
					if tc.paused {
						if err := c.Get(context.Background(), client.ObjectKeyFromObject(fe), fe); err != nil || len(fe.OwnerReferences) != 0 {
							t.Errorf("a paused cluster adopted its StatefulSet: %+v, %v", fe.OwnerReferences, err)
						}
					}
					var events []string
					for _, event := range drainEvents(recorder) {
						if strings.Contains(event, "Pause") {
							events = append(events, event)
						}
					}
					if tc.event == "" && len(events) != 0 || tc.event != "" && (len(events) != 1 || !strings.HasPrefix(events[0], tc.event+" ") || !strings.Contains(events[0], key)) {
						t.Errorf("events = %q, want %q", events, tc.event)
					}
				})
			}
		}
	}
}
