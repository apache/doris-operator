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

package autoscaling_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	ddcv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dcv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/controller/autoscaling"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eachKind runs a test for a cluster with the compute group a and for one with CNs.
func eachKind(t *testing.T, test func(t *testing.T, w *world)) {
	t.Run("compute group", func(t *testing.T) { test(t, newWorld(t, "a")) })
	t.Run("CN", func(t *testing.T) { test(t, newWorld(t)) })
}

// removal is what FE is asked to do for the removal of the third node.
func (w *world) removal() []string {
	if w.label == "cn" {
		return []string{"DISABLE %s-2", "DECOMMISSION %s-2"}
	}
	return []string{"DECOMMISSION %s-2", "DROPP %s-2"}
}

// beginRemoval waits for the last moment before Doris gets to know that a node leaves.
func (w *world) beginRemoval() {
	w.t.Helper()
	stage := map[bool]string{true: "WaitingForDrain", false: "Draining"}[w.label == "cn"]
	w.until("the removal begins", func() bool { return w.pool().Phase == stage })
}

// A node that restarts is still the same node. Its removal goes on, whichever node of the
// pool restarts, and no other node is removed.
func TestScaleInGoesOnAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before         bool // Doris has not begun to remove the node.
		ordinal, steps int
	}{
		{"the node that leaves", false, 2, minute},
		{"a node that stays", false, 1, minute},
		{"the node that leaves, for good", false, 2, -1},
		{"the node that leaves, before Doris knows", true, 2, minute},
		{"a node that stays, before Doris knows", true, 1, minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, w *world) {
				w.demand(2)
				want := w.removal()
				if tc.before {
					if w.beginRemoval(); w.label == "cn" {
						want = append([]string{"DISABLE %s-2", "ENABLE %s-2"}, want...)
					}
				} else {
					w.until("Doris removes the node", w.sent)
				}
				w.restart(tc.ordinal, tc.steps)
				w.until("two nodes", func() bool { return w.nodes() == 2 && w.idle() })
				w.expect(2, want...)
				w.expectWarnings()
			})
		})
	}
}

// A step that waits for a node that never returns says so and how to end it.
func TestPausedEndsAStepThatWaits(t *testing.T) {
	eachKind(t, func(t *testing.T, w *world) {
		w.demand(2)
		w.until("Doris removes the node", w.sent)
		w.restart(1, -1)
		w.until("two nodes", func() bool { return w.nodes() == 2 })
		w.steps(minute)
		w.expectState("Verifying", "WaitingForPods", w.set+"-1 is not ready")
		w.expectWarnings()
		w.older(15 * time.Minute)
		w.step()
		w.expectState("Verifying", "ProgressDeadlineExceeded", w.set+"-1 is not ready", "Mode Paused ends the step and keeps the count")
		w.expectWarnings("ProgressDeadlineExceeded")
		w.pause()
		w.steps(2)
		w.expectState(api.Paused, "")
		w.away[w.set+"-1"] = 0
		w.steps(2)
		w.expect(2, w.removal()...)
	})
}

// No machine has room for a new node. The step can be left in every way that the state or
// the documentation names.
func TestNewNodeCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(w *world)
		nodes int32
		phase string // of the pool in the end, or empty if the Operator has none
	}{
		{"less memory", func(w *world) { w.change(func(p part) { *p.resources = memory("4Gi") }) }, 4, "CoolingDown"},
		{"Paused, and then less memory", func(w *world) {
			w.pause()
			w.steps(2)
			w.expectState(api.Paused, "")
			w.change(func(p part) { *p.resources = memory("4Gi") })
		}, 4, api.Paused},
		{"less load", func(w *world) { w.demand(3) }, 3, "CoolingDown"},
		{"lower maximum", func(w *world) { w.change(func(p part) { (*p.policy).MaxReplicas = 3 }) }, 3, "CoolingDown"},
		{"no policy", func(w *world) { w.change(func(p part) { *p.policy = nil }) }, 3, ""},
		{"Paused, and then Auto with less load", func(w *world) {
			w.pause()
			w.steps(2)
			w.expectState(api.Paused, "")
			w.demand(3)
			w.change(func(p part) { (*p.policy).Mode = api.Auto })
		}, 3, "CoolingDown"},
		{"Paused, and then Auto with a lower maximum", func(w *world) {
			w.pause()
			w.steps(2)
			w.expectState(api.Paused, "")
			w.change(func(p part) { (*p.policy).Mode, (*p.policy).MaxReplicas = api.Auto, 3 })
		}, 3, "CoolingDown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachKind(t, func(t *testing.T, w *world) {
				w.full = true
				w.demand(4)
				w.until("a node is added", func() bool { return w.nodes() == 4 })
				w.steps(minute)
				w.expectState("Verifying", "WaitingForPods", w.set+"-3 is not ready", "Insufficient memory")
				tc.leave(w)
				w.until("the end of the step", func() bool {
					return w.pool().Phase == tc.phase && w.nodes() == tc.nodes && w.statefulSet().Status.ReadyReplicas == tc.nodes
				})
				w.expect(tc.nodes)
				w.expectWarnings()
				if children := w.children(); len(children) != 0 && tc.phase == "" {
					t.Errorf("a pool without a policy still has %q", children)
				}
			})
		})
	}
}

// children lists the objects that the Operator has made for its pools.
func (w *world) children() (names []string) {
	w.t.Helper()
	var hpas autoscalingv2.HorizontalPodAutoscalerList
	var targets api.DorisScaleTargetList
	w.must(errors.Join(w.api.List(ctx, &hpas), w.api.List(ctx, &targets)))
	for _, hpa := range hpas.Items {
		names = append(names, "HPA "+hpa.Name)
	}
	for _, target := range targets.Items {
		names = append(names, "target "+target.Name)
	}
	return names
}

// Without permission to remove nodes, a node that cannot start stays, however low the load
// is. After a while the state says how to end the step.
func TestNewNodeStaysWithoutScaleIn(t *testing.T) {
	eachKind(t, func(t *testing.T, w *world) {
		w.change(func(p part) { (*p.policy).ScaleIn.Enabled = false })
		w.full = true
		w.demand(4)
		w.until("a node is added", func() bool { return w.nodes() == 4 })
		w.demand(1)
		w.steps(minute)
		w.older(15 * time.Minute)
		w.step()
		w.expectState("Verifying", "ProgressDeadlineExceeded", "Insufficient memory", "Mode Paused ends the step and keeps the count")
		if w.nodes() != 4 {
			t.Errorf("got %d nodes, want 4", w.nodes())
		}
	})
}

// Users create tables all the time. Only an imbalance keeps a scale-out waiting, not new
// tablets.
func TestNewTabletsWhileANodeIsAdded(t *testing.T) {
	for _, perMinute := range []int{1, 10} {
		t.Run(fmt.Sprintf("%d per minute", perMinute), func(t *testing.T) {
			w := newWorld(t, "a")
			w.doris.newTablets = perMinute
			w.demand(4)
			w.until("a node is added", func() bool { return w.nodes() == 4 })
			if n := w.until("the end of the step", w.idle); n > 5*minute {
				t.Errorf("the step ended %d steps after the node was added", n)
			}
			w.expect(4)
			w.expectWarnings()
		})
	}
	t.Run("imbalance", func(t *testing.T) {
		w := newWorld(t, "a")
		w.doris.unbalanced = true
		w.demand(4)
		w.until("a node is added", func() bool { return w.nodes() == 4 })
		w.steps(10 * minute)
		w.expectState("Balancing", "WaitingForBalance")
		w.doris.unbalanced = false
		if n := w.until("the end of the step", w.idle); n < 3*minute || n > 5*minute {
			t.Errorf("the step ended %d steps after the balance", n)
		}
	})
}

// A compute group that is stuck does not hold back the others.
func TestComputeGroupsScaleOnTheirOwn(t *testing.T) {
	w := newWorld(t, "a", "b")
	w.away["d-a-3"] = -1
	w.demand(4)
	w.until("a waits for its new node", func() bool { return w.pool().Phase == "Verifying" })
	b := func() *api.PoolStatus { return autoscaling.Find(*elasticity(w.cluster()), "cg/b") }
	w.load["b"] = 32
	w.until("b has another node", func() bool { return b().CommittedReplicas == 4 && b().Action == nil })
	w.load["b"] = 24
	w.older(15 * time.Minute) // a pause after each step
	w.until("b has a node less", func() bool { return b().CommittedReplicas == 3 && b().Action == nil })
	if p := w.pool(); p.Phase != "Verifying" || w.nodes() != 4 {
		t.Errorf("a has %d nodes and is %s", w.nodes(), p.Phase)
	}
}

// The HPA keeps its recommendation for a while when the load falls a little. That is
// normal, and not a problem to warn of.
func TestLoadNearTheTarget(t *testing.T) {
	eachKind(t, func(t *testing.T, w *world) {
		w.hpa[w.label], w.load[w.label] = 4, 23
		w.steps(10 * minute)
		w.expectState("Stable", "WaitingForMetrics", "the HPA recommends 4 replicas, but fresh samples do not support this step")
		w.expect(3)
		w.expectWarnings()
	})
}

// FE does not get the statement to remove a node, or refuses it.
func TestStatementFails(t *testing.T) {
	t.Run("lost", func(t *testing.T) {
		eachKind(t, func(t *testing.T, w *world) {
			w.doris.lose = 1
			w.demand(2)
			w.until("two nodes", func() bool { return w.nodes() == 2 && w.idle() })
			want := w.removal()
			if w.label == "cn" {
				w.expect(2, want[0], "lost %s-2", want[1])
			} else {
				w.expect(2, append([]string{"lost %s-2"}, want...)...)
			}
		})
	})
	for _, granted := range []bool{true, false} {
		t.Run(fmt.Sprintf("refused, granted later=%t", granted), func(t *testing.T) {
			eachKind(t, func(t *testing.T, w *world) {
				w.doris.refuse = 1000
				w.demand(2)
				w.until("FE refuses the statement", func() bool { return w.doris.refuse < 1000 })
				for range 2 * minute {
					w.step()
					w.expectState("Blocked", "StatementFailed", "NODE", "Access denied")
				}
				w.expectWarnings("StatementFailed")
				if granted {
					w.doris.refuse, w.doris.statements = 0, nil
					w.until("two nodes", func() bool { return w.nodes() == 2 && w.idle() })
					want := w.removal()
					if w.label == "cn" {
						want = want[1:]
					}
					w.expect(2, want...)
					return
				}
				w.pause()
				w.until("the end of the step", w.idle)
				w.doris.statements = nil
				w.steps(minute)
				w.expect(3)
			})
		})
	}
}

// Paused takes back the beginning of a scale-in although one FE does not run.
func TestPausedWithoutAnFE(t *testing.T) {
	eachKind(t, func(t *testing.T, w *world) {
		w.demand(2)
		w.beginRemoval()
		w.doris.feDown = true
		w.step()
		w.pause()
		w.steps(3)
		w.expectState(api.Paused, "")
		w.doris.statements = nil
		w.expect(3)
	})
}

// remove takes the CNs or the first compute group out of the custom resource, and returns
// how to add them again.
func (w *world) remove() (add func()) {
	w.t.Helper()
	var kept client.Object
	w.edit(func(cluster client.Object) {
		kept = cluster.DeepCopyObject().(client.Object)
		if dcr, ok := cluster.(*dcv1.DorisCluster); ok {
			dcr.Spec.CnSpec = nil
			return
		}
		spec := &cluster.(*ddcv1.DorisDisaggregatedCluster).Spec
		spec.ComputeGroups = spec.ComputeGroups[1:]
	})
	return func() {
		w.t.Helper()
		w.edit(func(cluster client.Object) {
			if dcr, ok := cluster.(*dcv1.DorisCluster); ok {
				dcr.Spec.CnSpec = kept.(*dcv1.DorisCluster).Spec.CnSpec
				return
			}
			spec := &cluster.(*ddcv1.DorisDisaggregatedCluster).Spec
			spec.ComputeGroups = append(kept.(*ddcv1.DorisDisaggregatedCluster).Spec.ComputeGroups[:1:1], spec.ComputeGroups...)
		})
	}
}

// moments are the states in which a user can change something.
var moments = map[string]func(w *world){
	"no step": func(w *world) {},
	"a new node cannot start": func(w *world) {
		w.away[w.set+"-3"] = -1
		w.demand(4)
		w.until("a node is added", func() bool { return w.nodes() == 4 })
		w.steps(2)
	},
	"Doris removes a node": func(w *world) {
		w.demand(2)
		w.until("Doris removes the node", w.sent)
	},
}

// CNs or a compute group that leave the custom resource are deleted, and so is everything
// that the Operator has made for them.
func TestRemovedPoolIsDeleted(t *testing.T) {
	for moment, prepare := range moments {
		t.Run(moment, func(t *testing.T) {
			for _, groups := range [][]string{{"a", "b"}, nil} {
				w := newWorld(t, groups...)
				prepare(w)
				w.remove()
				w.until("the StatefulSet is deleted", func() bool { return w.statefulSet() == nil })
				w.steps(minute)
				if children := w.children(); len(children) != max(0, 2*(len(groups)-1)) {
					t.Errorf("the Operator has left %q", children)
				}
			}
		})
	}
}

// growTo waits until the first pool has got this number of nodes. Doris can still remove a
// CN of a former StatefulSet. Then the new one has to start again, as the state says.
func (w *world) growTo(nodes int) {
	w.t.Helper()
	w.demand(nodes)
	w.older(15 * time.Minute) // a pause after each step
	w.until(fmt.Sprintf("%d nodes", nodes), func() bool {
		if strings.Contains(w.pool().Message, "CN 2 (Pod d-cn-2) is not registered in FE. A CN registers when its container starts, so delete the Pod") {
			w.restart(2, 1)
		}
		return w.pool().CommittedReplicas == int32(nodes) && w.idle() && w.statefulSet().Status.ReadyReplicas == int32(nodes)
	})
	w.doris.statements = nil
	w.expect(int32(nodes))
}

// CNs or a compute group that come back before their deletion scale again. The deletion of a
// compute group waits while another one cannot be reconciled.
func TestPoolComesBack(t *testing.T) {
	for moment, prepare := range moments {
		t.Run(moment, func(t *testing.T) {
			for _, groups := range [][]string{{"a", "b"}, nil} {
				w := newWorld(t, groups...)
				prepare(w)
				if len(groups) != 0 {
					w.edit(func(cluster client.Object) {
						b := &cluster.(*ddcv1.DorisDisaggregatedCluster).Spec.ComputeGroups[1]
						b.PersistentVolumes = []ddcv1.PersistentVolume{{MountPaths: []string{"/opt/apache-doris/be/log"}}}
					})
				}
				add := w.remove()
				w.steps(2)
				add()
				w.away = map[string]int{}
				w.growTo(4)
			}
		})
	}
}

// An account that must not read the configuration of FE stops the pool before anything
// changes, and the pool goes on as soon as the account may.
func TestMissingAdminPrivilege(t *testing.T) {
	w := newWorld(t, "a")
	w.edit(func(cluster client.Object) {
		cluster.(*ddcv1.DorisDisaggregatedCluster).Spec.ComputeGroups[0].Elasticity = nil
	})
	w.steps(minute)
	w.doris.nodeOnly = true
	w.demand(5)
	w.edit(func(cluster client.Object) {
		cluster.(*ddcv1.DorisDisaggregatedCluster).Spec.ComputeGroups[0].Elasticity = policy("a")
	})
	w.steps(5 * minute)
	w.expect(3)
	w.expectState("Blocked", "SafetyCheckFailed", "ADMIN")
	w.doris.nodeOnly = false
	w.until("the pool grows", func() bool { return w.nodes() > 3 })
}

// Somebody has deleted the StatefulSet. The Operator creates it again with the number of
// nodes that it had, and goes on to scale it. It adds a backend that Doris has just removed
// again only with enableDecommission, because an administrator can also remove one.
func TestDeletedStatefulSetComesBack(t *testing.T) {
	for moment, prepare := range moments {
		t.Run(moment, func(t *testing.T) {
			eachKind(t, func(t *testing.T, w *world) {
				w.edit(func(cluster client.Object) {
					if ddc, ok := cluster.(*ddcv1.DorisDisaggregatedCluster); ok {
						ddc.Spec.EnableDecommission = true
					}
				})
				prepare(w)
				nodes := w.nodes()
				w.must(w.api.Delete(ctx, w.statefulSet()))
				w.away, w.warnings = map[string]int{}, nil
				w.steps(2)
				w.expectWarnings()
				if got := w.nodes(); got != nodes {
					t.Fatalf("got %d nodes, want %d as before", got, nodes)
				}
				w.growTo(5)
			})
		})
	}
}

// The mark that keeps an older Operator away from a StatefulSet comes back.
func TestMarkComesBack(t *testing.T) {
	eachKind(t, func(t *testing.T, w *world) {
		st := w.statefulSet()
		if st.Annotations[autoscaling.Marker] == "" {
			t.Fatal("the StatefulSet has no mark")
		}
		delete(st.Annotations, autoscaling.Marker)
		w.must(w.api.Update(ctx, st))
		w.demand(4)
		w.until("four nodes", func() bool { return w.nodes() == 4 && w.idle() })
		if w.statefulSet().Annotations[autoscaling.Marker] == "" {
			t.Error("the mark is still missing")
		}
		w.expectWarnings()
	})
}

func (w *world) reconciled() metav1.Condition {
	w.t.Helper()
	conditions := []metav1.Condition{}
	switch c := w.cluster().(type) {
	case *dcv1.DorisCluster:
		conditions = c.Status.Conditions
	case *ddcv1.DorisDisaggregatedCluster:
		conditions = c.Status.Conditions
	}
	return ptr.Deref(meta.FindStatusCondition(conditions, "Reconciled"), metav1.Condition{})
}

// The older autoScalingPolicy of a CN is not used together with elasticity. The cluster says
// so, and also if the API server refuses the HPA of the older policy.
func TestOlderPolicyOfCN(t *testing.T) {
	w := newWorld(t)
	older := func(change func(cn *dcv1.CnSpec)) {
		w.edit(func(cluster client.Object) { change(cluster.(*dcv1.DorisCluster).Spec.CnSpec) })
		w.steps(4)
	}
	expect := func(status metav1.ConditionStatus, text string) {
		t.Helper()
		if c := w.reconciled(); c.Status != status || !strings.Contains(c.Message, text) {
			t.Errorf("got Reconciled=%s %s: %s, want %s with %q", c.Status, c.Reason, c.Message, status, text)
		}
	}
	former := &dcv1.AutoScalingPolicy{Version: dcv1.AutoSclaerV2, HPAPolicy: &dcv1.HPAPolicy{}, MinReplicas: ptr.To(int32(5)), MaxReplicas: 4}
	older(func(cn *dcv1.CnSpec) { cn.AutoScalingPolicy = former })
	expect(metav1.ConditionFalse, "autoScalingPolicy and elasticity are both set; remove one of them")

	w.refuse = func(obj client.Object) error {
		if hpa, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok && *hpa.Spec.MinReplicas > hpa.Spec.MaxReplicas {
			return apierrors.NewInvalid(autoscalingv2.SchemeGroupVersion.WithKind("HorizontalPodAutoscaler").GroupKind(), hpa.Name, field.ErrorList{
				field.Invalid(field.NewPath("spec", "maxReplicas"), hpa.Spec.MaxReplicas, "must be greater than or equal to `minReplicas`")})
		}
		return nil
	}
	older(func(cn *dcv1.CnSpec) { cn.Elasticity = nil })
	expect(metav1.ConditionFalse, "API error Invalid: spec.maxReplicas")
	older(func(cn *dcv1.CnSpec) { cn.AutoScalingPolicy.MaxReplicas = 6 })
	expect(metav1.ConditionTrue, "")
	if children := w.children(); len(children) != 1 {
		t.Errorf("got %q, want the HPA of the older policy", children)
	}
}
