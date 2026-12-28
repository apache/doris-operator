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
	"slices"
	"strings"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type spec = dv1.DorisDisaggregatedClusterSpec

func count(replicas int32) func(*spec) {
	return func(s *spec) { s.ComputeGroups[0].Replicas = &replicas }
}

func image(image string) func(*spec) { return func(s *spec) { s.ComputeGroups[0].Image = image } }

func handOver(on bool) func(*spec) { return func(s *spec) { s.EnableDecommission = on } }

func both(edits ...func(*spec)) func(*spec) {
	return func(s *spec) {
		for _, edit := range edits {
			edit(s)
		}
	}
}

// prepared reports whether the Operator has recorded what it is going to do with
// the backends of the first group. The first statement comes one reconcile later.
func prepared(w *world) bool {
	return w.statefulSet("d-cg1").Annotations["doris.disaggregated.cluster/decommission-action"] != ""
}

// The account of the documentation has NODE_PRIV and no more. The master FE
// answers SHOW BACKENDS for every FE, so the others are not needed.
func TestScaleInNeedsOnlyTheMaster(t *testing.T) {
	for name, trouble := range map[string]func(*fakeDoris){
		"account with NODE_PRIV": func(d *fakeDoris) { d.nodePriv = true },
		"another FE is down":     func(d *fakeDoris) { d.feDown = true },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, group("cg1", 3))
			trouble(w.doris)
			w.scale(2)
			w.finish()
			w.expectStatements("DECOMMISSION d-cg1-2", "DROPP d-cg1-2")
			w.expectLeast("cg1", 2)
			w.change(image(newImage))
			w.finish()
			w.expectLeast("cg1", 1)
		})
	}
}

// The meta service tells whether a statement took effect. If it did not, the
// statement is sent again, and never otherwise.
func TestDecommissionIsSentUntilItTakesEffect(t *testing.T) {
	const decommission, drop = "DECOMMISSION d-cg1-2", "DROPP d-cg1-2"
	begun := func(w *world) func() bool {
		return func() bool { return w.doris.backend("d-cg1-2").status == ms.Decommissioning }
	}
	t.Run("refused", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.doris.refuse = 3
		w.scale(2)
		w.until("the first statement", func() bool { return w.sent(decommission) == 1 })
		w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2", "failed to alter backends, rpc error", "again after 20s")
		w.finish()
		w.expectStatements(decommission, decommission, decommission, decommission, drop)
	})
	t.Run("refused, and the user takes the scale-in back", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.doris.refuse = 100
		w.scale(2)
		w.once(func() bool { return w.sent(decommission) == 1 }, func() { w.scale(3) })
		w.finish()
		w.expectStatements(decommission)
		w.expectEvents("ScaleInFinishesFirst", 0)
		w.expectLeast("cg1", 3)
	})
	t.Run("the answer is lost", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.doris.lose = 1
		w.scale(2)
		w.finish()
		w.expectStatements(decommission, drop)
	})
	t.Run("the master FE restarts", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.scale(2)
		w.until("the hand-over", begun(w))
		w.doris.restartMaster()
		w.finish()
		w.expectStatements(decommission, drop)
	})
	t.Run("the Operator restarts all the time", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.afterReconcile = w.startOperator
		w.scale(2)
		w.finish()
		w.expectStatements(decommission, drop)
	})
	t.Run("the StatefulSet changes all the time", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.expectEvents("", 0)
		w.conflicts = true
		w.scale(2)
		w.finish()
		w.expectStatements(decommission, drop)
		for len(w.events.Events) != 0 {
			if event := <-w.events.Events; strings.HasPrefix(event, "Warning") {
				t.Errorf("a retry is enough, but there is the event %q", event)
			}
		}
	})
	t.Run("the removal is refused", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.scale(2)
		w.until("the end of the hand-over", func() bool { return w.doris.backend("d-cg1-2").status == ms.Decommissioned })
		w.doris.refuse = 3
		w.until("the removal", func() bool { return w.sent(drop) >= 1 })
		w.expectState("d-cg1 stays at 3 replicas instead of 2", "failed to alter backends", "rpc error")
		w.finish()
		w.expectStatements(decommission, drop, drop, drop, drop)
	})
}

// An image that cannot stop gracefully leaves Doris before the count changes.
func TestRemovalIsRefusedWithoutHandOver(t *testing.T) {
	w := newWorld(t, group("cg1", 3))
	w.legacy = true
	w.change(handOver(false))
	w.finish()
	w.doris.refuse = 100
	w.scale(2)
	w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2", "failed to alter backends", "rpc error")
	w.change(image(newImage))
	w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2")
	if got := w.statefulSet("d-cg1").Spec.Template.Spec.Containers[0].Image; got != newImage {
		t.Error("the new image was not applied")
	}
	w.doris.refuse = 0
	w.finish()
}

// While Doris cannot be asked, no backend stops. Other changes are applied, and
// the user can take the scale-in back. This holds with and without a hand-over.
func TestScaleInWhileDorisCannotBeAsked(t *testing.T) {
	for name, cause := range map[string]struct {
		set  func(d *fakeDoris, on bool)
		text string
	}{
		"FE cannot be reached": {func(d *fakeDoris, on bool) { d.down = on }, "i/o timeout"},
		"wrong password":       {func(d *fakeDoris, on bool) { d.denied = on }, "FE rejected the management login"},
	} {
		for _, on := range []bool{true, false} {
			for _, legacy := range []bool{true, false} {
				for _, back := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/hand-over %t/legacy image %t/taken back %t", name, on, legacy, back), func(t *testing.T) {
						w := newWorld(t, group("cg1", 3))
						w.legacy = legacy
						w.change(handOver(on))
						w.finish()
						w.watch()
						cause.set(w.doris, true)
						w.scale(2)
						w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2", cause.text)
						w.expectLeast("cg1", 3)

						w.change(image(newImage))
						w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2")
						if got := w.statefulSet("d-cg1").Spec.Template.Spec.Containers[0].Image; got != newImage {
							t.Errorf("the new image was not applied")
						}
						if back {
							w.scale(3)
						}
						for range 4 {
							w.step()
						}
						cause.set(w.doris, false)
						w.finish()
						w.expectLeast("cg1", 1)
						if back {
							w.expectStatements()
							w.expectLeast("cg1", 2)
						}
					})
				}
			}
		}
	}
}

// Doris cannot take back a decommission. So the backends that have begun leave
// first, and then the group gets what the user wants now.
func TestSpecChangesDuringScaleIn(t *testing.T) {
	begun := func(w *world) bool { return w.sent("DECOMMISSION d-cg1-2") == 1 }
	dropped := func(w *world) bool { return w.sent("DROPP d-cg1-2") == 1 }
	first := []string{"DECOMMISSION d-cg1-2", "DROPP d-cg1-2"}
	noGroup := func(s *spec) { s.ComputeGroups = s.ComputeGroups[1:] }
	for name, test := range map[string]struct {
		to         int32
		when       func(*world) bool
		edit       func(*spec)
		statements []string
		least      int
		explained  int // events that say why the scale-in goes on
	}{
		"3 again, before a statement":    {2, prepared, count(3), nil, 3, 0},
		"3 again":                        {2, begun, count(3), first, 2, 1},
		"3 again with a new image":       {2, begun, both(count(3), image(newImage)), first, 1, 1},
		"3 again, after the removal":     {2, dropped, count(3), first, 2, 1},
		"5":                              {2, begun, count(5), first, 2, 1},
		"1":                              {2, begun, count(1), append(slices.Clone(first), "DECOMMISSION d-cg1-1", "DROPP d-cg1-1"), 1, 0},
		"2, not 1, before a statement":   {1, prepared, count(2), first, 2, 0},
		"2 instead of 1":                 {1, begun, count(2), []string{"DECOMMISSION d-cg1-2", "DECOMMISSION d-cg1-1", "DROPP d-cg1-2", "DROPP d-cg1-1"}, 1, 1},
		"0":                              {2, begun, count(0), append(slices.Clone(first), "DROPP d-cg1-1", "DROPP d-cg1-0"), 0, 0},
		"a new image":                    {2, begun, image(newImage), first, 1, 0},
		"no hand-over any more":          {2, begun, handOver(false), first, 2, 0},
		"no hand-over any more, 3 again": {2, begun, both(handOver(false), count(3)), first, 2, 1},
		"no group":                       {2, begun, noGroup, []string{"DECOMMISSION d-cg1-2", "DROPP d-cg1-0", "DROPP d-cg1-1", "DROPP d-cg1-2"}, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, group("cg1", 3), group("cg2", 1))
			w.scale(test.to)
			w.once(func() bool { return test.when(w) }, func() { w.change(test.edit) })
			w.finish()
			w.expectStatements(test.statements...)
			w.expectEvents("ScaleInFinishesFirst", test.explained)
			w.expectLeast("cg1", test.least)
			w.expectLeast("cg2", 1)
		})
	}
}

// Both changes are one edit of the user. The Pods that stay get the new image
// one after the other, and none waits for a Pod that has left for good.
func TestCountAndImageChangeTogether(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, to := range []int32{2, 4} {
			t.Run(fmt.Sprintf("hand-over %t/%d replicas", on, to), func(t *testing.T) {
				w := newWorld(t, group("cg1", 3))
				w.change(handOver(on))
				w.finish()
				w.watch()
				w.change(both(count(to), image(newImage)))
				w.finish()
				w.expectLeast("cg1", int(min(to, 3))-1)
				for n := range min(to, 3) {
					if pod := fmt.Sprintf("d-cg1-%d", n); w.starts[pod] != 2 {
						t.Errorf("%s started %d times, want 2", pod, w.starts[pod])
					}
				}
			})
		}
	}
}

// When the whole group stops, nobody can take over the work, and Doris would
// never finish. The backends leave as without a hand-over.
func TestGroupStopsAndReturns(t *testing.T) {
	w := newWorld(t, group("cg1", 3))
	stop := []string{"DROPP d-cg1-2", "DROPP d-cg1-1", "DROPP d-cg1-0"}
	w.scale(0)
	w.finish()
	w.expectStatements(stop...)
	w.scale(3)
	w.finish()
	w.expectStatements()

	w.scale(0)
	w.until("the first backend left", func() bool { return w.sent(stop[0]) == 1 })
	w.scale(3)
	w.finish()
}

// A Pod does not join Doris again if FE still lists it when it starts, or if it
// has not stopped since its backend was removed.
func TestScaleInIsTakenBackAtOnce(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, legacy := range []bool{true, false} {
			t.Run(fmt.Sprintf("FE still lists the backend/hand-over %t/legacy image %t", on, legacy), func(t *testing.T) {
				w := newWorld(t, group("cg1", 3))
				w.legacy = legacy
				w.change(handOver(on))
				w.finish()
				w.scale(2)
				w.once(func() bool { return w.sent("DROPP d-cg1-2") == 1 }, func() {
					w.doris.stale = true
					w.scale(3)
				})
				for range 3 {
					w.step()
				}
				w.doris.stale = false
				w.finish()
			})
			t.Run(fmt.Sprintf("the Pod still runs/hand-over %t/legacy image %t", on, legacy), func(t *testing.T) {
				w := newWorld(t, group("cg1", 3))
				w.legacy = legacy
				w.change(handOver(on))
				w.finish()
				w.scale(2)
				w.once(func() bool { return *w.statefulSet("d-cg1").Spec.Replicas == 2 }, func() { w.scale(3) })
				w.finish()
			})
		}
	}
}

// Operator 26.0.1 leaves backends behind that Doris has retired, although their
// Pods are ready: it does not finish a scale-in, and the user takes it back.
func TestRetiredBackendsJoinAgain(t *testing.T) {
	const minutes = 11 * time.Minute
	retire := func(w *world, status ms.NodeStatus, pods ...string) {
		for _, pod := range pods {
			b := w.doris.backend(pod)
			b.status, b.listed, b.reported = status, status, true
			b.tablets = 0
		}
	}
	restarted := func(t *testing.T, w *world, pods ...string) {
		t.Helper()
		for pod, starts := range w.starts {
			if want := slices.Contains(pods, pod); (starts == 2) != want || starts > 2 {
				t.Errorf("%s started %d times", pod, starts)
			}
		}
	}
	t.Run("one", func(t *testing.T) {
		for _, pod := range []string{"d-cg1-2", "d-cg1-0"} {
			w := newWorld(t, group("cg1", 3))
			retire(w, ms.Decommissioned, pod)
			w.startOperator()
			w.finish()
			w.expectStatements("DROPP " + pod)
			w.expectEvents("RetiredBackendRejoins", 1)
			w.expectLeast("cg1", 2)
			restarted(t, w, pod)
		}
	})
	t.Run("one whose Pod starts slowly", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		retire(w, ms.Decommissioned, "d-cg1-2")
		w.startOperator()
		w.hold = true
		w.until("the restart", func() bool { return w.starts["d-cg1-2"] == 2 })
		for range 5 {
			w.step()
		}
		restarted(t, w, "d-cg1-2")
		if phase := w.cluster().Status.ComputeGroupStatuses[0].Phase; phase != dv1.Reconciling {
			t.Errorf("the group waits for a Pod in the phase %s", phase)
		}
		w.startContainer(w.pod("d-cg1-2"), w.statefulSet("d-cg1").Spec.ServiceName)
		w.finish()
		restarted(t, w, "d-cg1-2")
	})
	t.Run("one whose end FE does not report again", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		retire(w, ms.Decommissioning, "d-cg1-1")
		w.startOperator()
		for range 10 {
			w.step()
		}
		w.expectStatements() // It may still have work.
		w.pass(minutes)
		w.finish()
		w.expectStatements("DROPP d-cg1-1")
		restarted(t, w, "d-cg1-1")
	})
	t.Run("the whole group", func(t *testing.T) {
		w := newWorld(t, group("cg1", 4))
		retire(w, ms.Decommissioning, "d-cg1-3", "d-cg1-2", "d-cg1-1", "d-cg1-0")
		w.doris.restartMaster()
		w.startOperator()
		w.until("half of them work", func() bool {
			return w.starts["d-cg1-0"] == 2 && w.usable(w.doris.backend("d-cg1-0")) && w.usable(w.doris.backend("d-cg1-1"))
		})
		w.expectStatements("DROPP d-cg1-0", "DROPP d-cg1-1")
		w.watch()
		w.finish()
		w.expectStatements("DROPP d-cg1-2", "DROPP d-cg1-3")
		w.expectLeast("cg1", 2)
		restarted(t, w, "d-cg1-3", "d-cg1-2", "d-cg1-1", "d-cg1-0")
	})
	t.Run("while the count changes", func(t *testing.T) {
		for _, to := range []int32{2, 4} {
			w := newWorld(t, group("cg1", 3))
			retire(w, ms.Decommissioned, "d-cg1-2")
			w.startOperator()
			w.scale(to)
			w.finish()
			w.expectLeast("cg1", 2)
		}
	})
	t.Run("the count changes before one has left Doris", func(t *testing.T) {
		// One that the user does not need any more only leaves.
		for to, starts := range map[int32]int{2: 1, 4: 2} {
			w := newWorld(t, group("cg1", 3))
			retire(w, ms.Decommissioned, "d-cg1-2")
			w.startOperator()
			w.once(func() bool { return prepared(w) }, func() { w.scale(to) })
			w.finish()
			w.expectStatements("DROPP d-cg1-2")
			w.expectLeast("cg1", 2)
			if got := w.starts["d-cg1-2"]; got != starts {
				t.Errorf("with %d replicas, d-cg1-2 started %d times, want %d", to, got, starts)
			}
		}
	})
	t.Run("Doris cannot be reached any more", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		retire(w, ms.Decommissioned, "d-cg1-1", "d-cg1-0")
		w.startOperator()
		w.scale(2) // These two stay, so they join again first.
		w.once(func() bool { return prepared(w) }, func() { w.doris.down = true })
		w.expectHeld(3, "Doris has retired backends that d-cg1 needs, and they cannot join again now, because the Operator cannot ask Doris about its backends")
		w.expectStatements()
		if action := w.statefulSet("d-cg1").Annotations["doris.disaggregated.cluster/graceful-action"]; action != "" {
			t.Errorf("the scale-in to 2 begins meanwhile: %s", action)
		}
		w.doris.down = false
		w.finish()
		w.expectStatements("DROPP d-cg1-0", "DROPP d-cg1-1", "DECOMMISSION d-cg1-2", "DROPP d-cg1-2")
		w.expectLeast("cg1", 1)
	})
	t.Run("the whole group, of which the user wants less", func(t *testing.T) {
		for _, to := range []int32{0, 1, 2, 3} {
			w := newWorld(t, group("cg1", 4))
			retire(w, ms.Decommissioning, "d-cg1-3", "d-cg1-2", "d-cg1-1", "d-cg1-0")
			w.doris.restartMaster()
			w.startOperator()
			w.scale(to)
			w.finish()
		}
	})
	t.Run("the Operator cannot look for them", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		retire(w, ms.Decommissioned, "d-cg1-2")
		w.doris.down = true
		w.startOperator()
		w.step()
		if c := w.reconciled(); c.Status != metav1.ConditionTrue {
			t.Errorf("a cluster that works got Reconciled=%s %s", c.Status, c.Message)
		}
		w.doris.down = false
		w.startOperator()
		w.finish()
		w.expectStatements("DROPP d-cg1-2")
	})
	t.Run("only when the Operator starts", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.finish() // An administrator retires a backend after that.
		retire(w, ms.Decommissioned, "d-cg1-2")
		for range 10 {
			w.step()
		}
		w.expectStatements()
	})
	t.Run("not without a hand-over", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.change(handOver(false))
		w.finish()
		retire(w, ms.Decommissioned, "d-cg1-2")
		w.startOperator()
		for range 10 {
			w.step()
		}
		w.expectStatements()
	})
}

// The Operator never forces a backend out, because only the master FE knows
// whether it still has work. After ten minutes the state says what is missing,
// and the other changes do not wait any longer.
func TestHandOverDoesNotEnd(t *testing.T) {
	w := newWorld(t, group("cg1", 3))
	leaving := w.doris.backend("d-cg1-2")
	w.doris.moves, leaving.loads = 0, true
	w.scale(2)
	w.until("the hand-over", func() bool { return leaving.status == ms.Decommissioning })
	w.change(image(newImage))
	for range 10 {
		w.step()
	}
	if got := w.statefulSet("d-cg1").Spec.Template.Spec.Containers[0].Image; got != oldImage {
		t.Error("the new image did not wait for the hand-over")
	}

	w.pass(10 * time.Minute)
	w.reconcile()
	w.expectState("d-cg1 stays at 3 replicas instead of 2, because Doris still moves the work of a backend: Pod d-cg1-2 still has 10 tablets after more than 10m0s")
	w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2, because its rolling update goes first")
	w.until("the new image", func() bool {
		return !slices.ContainsFunc([]string{"d-cg1-0", "d-cg1-1", "d-cg1-2"}, func(pod string) bool {
			p := w.pod(pod)
			return p == nil || p.Spec.Containers[0].Image != newImage
		})
	})
	w.until("the rollout", func() bool { return w.usable(w.doris.backend("d-cg1-0")) && w.usable(w.doris.backend("d-cg1-1")) })

	w.doris.moves = 5
	w.expectHeld(3, "Pod d-cg1-2 has no tablets left", "loads")

	leaving.loads, leaving.reported = false, true
	w.expectHeld(3, `ALTER SYSTEM DROPP BACKEND "`+leaving.host+`:9050"`)
	w.expectStatements("DECOMMISSION d-cg1-2")
	leaving.status = "" // The user runs the statement.
	w.finish()
	w.expectLeast("cg1", 1)
}

// The backends that stay must be able to take over the work. The change that
// repairs them is applied.
func TestRetainedPodIsNotReady(t *testing.T) {
	for _, to := range []int32{1, 3} {
		w := newWorld(t, group("cg1", 3))
		w.sick["d-cg1-0"] = w.pod("d-cg1-0").Labels[appsv1.StatefulSetRevisionLabel]
		w.step()
		w.scale(1)
		w.expectHeld(3, "Doris needs a running backend to take over the work: Pod d-cg1-0 is not ready")
		w.expectStatements()
		w.change(both(count(to), func(s *spec) {
			s.ComputeGroups[0].EnvVars = []corev1.EnvVar{{Name: "MORE", Value: "memory"}}
		}))
		w.finish()
		if to == 3 {
			w.expectStatements()
		}
	}
}

// The Pods of a group cannot start, so none of them has joined Doris.
func TestScaleInOfUnregisteredGroup(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, to := range []int32{0, 1} {
			w := newWorld(t, group("cg1", 1))
			w.hold = true
			broken := group("cg2", 3)
			w.change(both(handOver(on), func(s *spec) { s.ComputeGroups = append(s.ComputeGroups, broken) }))
			w.until("the Pods of the new group", func() bool { return w.pod("d-cg2-2") != nil })
			w.change(func(s *spec) { s.ComputeGroups[1].Replicas = &to })
			w.until("the new count", func() bool { return *w.statefulSet("d-cg2").Spec.Replicas == to })
			w.expectStatements()
		}
	}
}

func TestStatefulSetIsScaledByHandDuringScaleIn(t *testing.T) {
	for _, by := range []int32{1, 2, 5} {
		w := newWorld(t, group("cg1", 3))
		w.scale(2)
		w.until("the hand-over", func() bool { return w.sent("DECOMMISSION d-cg1-2") == 1 })
		st := w.statefulSet("d-cg1")
		st.Spec.Replicas = &by
		w.must(w.api.Update(ctx, st))
		w.finish()
	}
}

// The container of a backend that has left restarts before the count is lowered.
func TestBackendRegistersAgainDuringScaleIn(t *testing.T) {
	w := newWorld(t, group("cg1", 3))
	w.scale(2)
	w.until("the removal", func() bool { return w.sent("DROPP d-cg1-2") == 1 })
	w.startContainer(w.pod("d-cg1-2"), w.statefulSet("d-cg1").Spec.ServiceName)
	w.finish()
	w.expectLeast("cg1", 2)
}

// The id of a group is not in its status yet, as after a restore of the custom
// resource. The scale-in still removes the backends from Doris. It waits for an FE
// that has just started, and does not list them yet.
func TestScaleInWithoutRecordedGroupID(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, legacy := range []bool{true, false} {
			w := newWorld(t, group("cg1", 3))
			w.legacy = legacy
			w.change(handOver(on))
			w.finish()
			lose := func() {
				ddc := w.cluster()
				ddc.Status.ComputeGroupStatuses[0].ComputeGroupId = ""
				w.must(w.api.Status().Update(ctx, ddc))
			}
			lose()
			w.scale(2)
			w.reconcile()
			if c := w.reconciled(); c.Status != metav1.ConditionTrue {
				t.Errorf("the FE lists the group, but the scale-in waits: %s", c.Message)
			}
			w.finish()
			w.scale(3)
			w.finish()

			lose()
			w.doris.stale = true
			for _, b := range w.doris.backends {
				b.listed = ""
			}
			w.scale(2)
			w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2", "the FE does not list any of them yet")
			if c := w.reconciled(); c.Reason != condition.ReasonWaitReplicas {
				t.Errorf("a normal wait has the reason %s", c.Reason)
			}
			w.doris.stale = false
			w.step()
			w.watch()
			w.finish()
			w.expectLeast("cg1", 2)
		}
	}
}
