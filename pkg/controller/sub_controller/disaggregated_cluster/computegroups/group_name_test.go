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

package computegroups_test

import (
	"fmt"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func groups(ids ...string) func(*spec) {
	return func(s *spec) {
		s.ComputeGroups = nil
		for _, id := range ids {
			s.ComputeGroups = append(s.ComputeGroups, group(id, 2))
		}
	}
}

// expectUntouched checks that all backends worked all the time.
func (w *world) expectUntouched(group string) {
	w.t.Helper()
	w.expectStatements()
	w.expectLeast(group, 2)
	for pod, starts := range w.starts {
		if starts != 1 {
			w.t.Errorf("%s started %d times", pod, starts)
		}
	}
}

// Operator 26.0.1 accepted cg_1 next to cg-1. Both have the same names in
// Kubernetes and in Doris, so they share one StatefulSet and its backends, and
// each wrote its labels to the Services.
func TestTwoSpellingsOfOneGroup(t *testing.T) {
	for _, spellings := range [][]string{{"cg-1", "cg_1"}, {"cg_1", "cg-1"}} {
		for i, labels := range []string{"cg-1", "cg_1", "cg-1", "cg_1"} {
			legacy := i > 1
			start := func(t *testing.T) *world {
				w := newWorld(t, group("cg-1", 2))
				w.change(groups(spellings...))
				ddc := w.cluster()
				other := ddc.Status.ComputeGroupStatuses[0]
				other.UniqueId = "cg_1"
				ddc.Status.ComputeGroupStatuses = append(ddc.Status.ComputeGroupStatuses, other)
				w.must(w.api.Status().Update(ctx, ddc))
				for _, name := range []string{"d-cg-1", "d-cg-1-external"} {
					var service corev1.Service
					w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &service))
					service.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] = labels
					service.Spec.Selector[dv1.DorisDisaggregatedComputeGroupUniqueId] = labels
					w.must(w.api.Delete(ctx, &service))
					if legacy && name == "d-cg-1-external" {
						continue // Operator 26.0.1 created one Service for each group.
					} else if legacy {
						delete(service.Labels, dv1.ServiceRoleForCluster)
						service.Spec.ClusterIP = "10.96.0.1"
					}
					service.ResourceVersion = ""
					w.must(w.api.Create(ctx, &service))
				}
				w.startOperator()
				w.expectHeld(2, `The running StatefulSet d-cg-1 belongs to compute group "cg-1"`)
				return w
			}
			name := fmt.Sprintf("%v/Services of %s, legacy %t", spellings, labels, legacy)
			t.Run(name+"/the user removes the duplicate", func(t *testing.T) {
				w := start(t)
				w.change(groups("cg-1"))
				w.finish()
				w.expectUntouched("cg_1")
			})
			t.Run(name+"/the user removes the original", func(t *testing.T) {
				w := start(t)
				w.change(groups("cg_1"))
				w.expectHeld(2, `Set uniqueId to "cg-1"`)
				w.expectUntouched("cg_1")
				w.change(groups("cg-1"))
				w.finish()
				w.expectUntouched("cg_1")
			})
		}
	}
}

// Another spelling names the same backends, but the labels of their Pods are
// immutable.
func TestGroupIsSpelledDifferently(t *testing.T) {
	w := newWorld(t, group("cg-1", 2))
	w.change(groups("cg_1"))
	w.expectHeld(2, `Set uniqueId to "cg-1"`)
	w.expectUntouched("cg_1")
	w.change(groups("cg-1"))
	w.finish()
	w.expectUntouched("cg_1")
}

// The access Service of group a has the name of the internal Service of group
// a-external. The new group waits for a name that only the cleanup releases.
func TestServiceNameOfRemovedGroup(t *testing.T) {
	for old, next := range map[string]string{"a": "a-external", "a-external": "a"} {
		w := newWorld(t, group(old, 2), group("b", 2))
		w.change(groups(next, "b"))
		w.finish()
		w.expectLeast("b", 2)
	}
}

// The Pods of a group that returns at once do not join Doris if FE still lists
// their backends when they start.
func TestGroupReturnsAtOnce(t *testing.T) {
	w := newWorld(t, group("cg1", 2), group("cg2", 2))
	w.change(groups("cg1"))
	w.once(func() bool { return w.sent("DROPP d-cg2-0") == 1 }, func() {
		w.doris.stale = true
		w.change(groups("cg1", "cg2"))
	})
	for range 5 {
		w.step()
	}
	w.doris.stale = false
	w.finish()
	w.expectLeast("cg1", 2)
}

// FE cannot start while its Service still belongs to a removed group, and the
// cleanup runs only after FE has started.
func TestFrontendNeedsServiceNameOfRemovedGroup(t *testing.T) {
	w := newWorld(t, group("cg1", 2))
	ddc := w.cluster()
	var service corev1.Service
	w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: "d-cg1"}, &service))
	service.Name, service.ResourceVersion = ddc.GetFEInternalServiceName(), ""
	service.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] = "fe-internal"
	service.Spec.Selector[dv1.DorisDisaggregatedComputeGroupUniqueId] = "fe-internal"
	w.must(w.api.Create(ctx, &service))
	w.must(w.api.Delete(ctx, &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: ddc.GetFEServiceName()}}))
	w.reconcile()
	if err := w.api.Get(ctx, client.ObjectKeyFromObject(&service), &service); !apierrors.IsNotFound(err) {
		t.Errorf("Service %s is left: %v", service.Name, err)
	}
	w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: "d-cg1"}, &service))
}

// Removing a group must still remove all that belongs to it.
func TestGroupIsRemoved(t *testing.T) {
	for _, on := range []bool{true, false} {
		w := newWorld(t, group("cg-1", 2), group("cg-10", 2))
		w.change(handOver(on))
		w.finish()
		w.watch()
		w.change(func(s *spec) { s.ComputeGroups = s.ComputeGroups[1:] })
		w.finish()
		w.expectStatements("DROPP d-cg-1-0", "DROPP d-cg-1-1")
		w.expectLeast("cg_10", 2)
		for _, name := range []string{"d-cg-1", "d-cg-1-external"} {
			if err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &corev1.Service{}); err == nil {
				t.Errorf("Service %s is left", name)
			}
		}
	}
}
