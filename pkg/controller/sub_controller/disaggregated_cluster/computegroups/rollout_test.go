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
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// with returns how the BE fails in Pods that run an image, or in some of them.
func with(image string, f failure, pods ...string) func(*corev1.Pod) failure {
	return func(pod *corev1.Pod) failure {
		if pod.Spec.Containers[0].Image == image && (len(pods) == 0 || slices.Contains(pods, pod.Name)) {
			return f
		}
		return ""
	}
}

// expectStarts checks how many Pods each node has had, the first node first.
func (w *world) expectStarts(want ...int) {
	w.t.Helper()
	for n, want := range want {
		if pod := "d-cg1-" + string(rune('0'+n)); w.starts[pod] != want {
			w.t.Errorf("%s has started %d times, want %d", pod, w.starts[pod], want)
		}
	}
}

// expectBlocked checks that the rollout of the first group has stopped, and says why.
func (w *world) expectBlocked(texts ...string) {
	w.t.Helper()
	w.expectState(texts...)
	if reason := w.reconciled().Reason; reason != "ComputeGroupRolloutBlocked" {
		w.t.Errorf("got the reason %s", reason)
	}
	// Nothing in Kubernetes tells the Operator that FE sees the node again.
	if w.requeue == 0 || w.requeue > 10*time.Second {
		w.t.Errorf("the Operator looks again after %s", w.requeue)
	}
}

// finishWithin checks that the cluster is as its spec says after some steps.
func (w *world) finishWithin(steps int) {
	w.t.Helper()
	for range steps {
		if w.unfinished() == "" {
			break
		}
		w.step()
	}
	if left := w.unfinished(); left != "" {
		w.t.Errorf("not after %d steps: %s\n%s", steps, left, w.reconciled().Message)
	}
	w.finish()
}

// A version or a configuration that does not work must not take one node after the
// other out of service. The corrected one replaces the bad node again.
func TestRolloutStopsAtABadNode(t *testing.T) {
	for _, tc := range []struct {
		fails failure
		text  string
	}{
		{refused, "Kubernetes has not created it. The events of StatefulSet d-cg1 say why"},
		{cannotPull, "container compute is waiting (ImagePullBackOff)"},
		{exitsAtOnce, "container compute is waiting (CrashLoopBackOff)"},
		{exitsSoon, ""},
		{noProcess, "it has not been ready for more than 6m40s"},
		{unreachable, "FE does not report the backend of d-cg1-2 alive since its pod was replaced (alive=false)"},
	} {
		for _, corrected := range []string{oldImage, "doris:3"} {
			t.Run(string(tc.fails)+", corrected to "+corrected, func(t *testing.T) {
				w := newWorld(t, group("cg1", 3))
				w.fails = with(newImage, tc.fails)
				w.change(image(newImage))
				for range 50 {
					w.step()
				}
				w.expectBlocked("d-cg1-2 does not come up: "+tc.text, "correct the compute group or its ConfigMaps")
				last := w.starts["d-cg1-2"]
				w.expectStarts(1, 1, last)

				w.change(image(corrected))
				w.finishWithin(20)
				if corrected == oldImage {
					w.expectStarts(1, 1, last+1)
				} else {
					w.expectStarts(2, 2, last+1)
				}
				w.expectLeast("cg1", 2)
			})
		}
	}

	t.Run("corrected at once", func(t *testing.T) {
		for _, fails := range []failure{refused, cannotPull, exitsSoon, noProcess, unreachable} {
			for steps := range 7 {
				w := newWorld(t, group("cg1", 3))
				w.fails = with(newImage, fails)
				w.change(image(newImage))
				for range steps {
					w.step()
				}
				w.change(image("doris:3"))
				w.finishWithin(25)
				w.expectLeast("cg1", 2)
			}
		}
	})

	t.Run("only node", func(t *testing.T) {
		w := newWorld(t, group("cg1", 1))
		w.fails = with(newImage, exitsSoon)
		w.change(image(newImage))
		for range 50 {
			w.step()
		}
		w.expectBlocked("d-cg1-0 does not come up: ")
		w.change(image(oldImage))
		w.finishWithin(10)
	})

	// FE may report a new node alive at once, and its BE exits some seconds later.
	t.Run("the next node waits for half a minute", func(t *testing.T) {
		w := newWorld(t, group("cg1", 2))
		w.change(image(newImage))
		w.until("d-cg1-1 is replaced", func() bool { return w.starts["d-cg1-1"] == 2 && w.ready("d-cg1-1") })
		seconds := 0
		for ; w.drains["d-cg1-0"] == 0 && seconds < 60; seconds++ {
			w.pass(time.Second)
			w.reconcile()
		}
		if seconds < 28 || seconds > 40 {
			t.Errorf("d-cg1-0 is told to stop %d seconds after d-cg1-1 is ready", seconds)
		}
	})

	t.Run("fails after the next node was replaced", func(t *testing.T) {
		w := newWorld(t, group("cg1", 3))
		w.fails = with(newImage, exitsLater)
		w.change(image(newImage))
		for range 50 {
			w.step()
		}
		w.expectBlocked(" does not come up: ")
		w.expectStarts(1, 2, 2)
		w.change(image(oldImage))
		w.finishWithin(20)
		w.expectStarts(1, 3, 3)
		w.expectLeast("cg1", 1)
	})

	t.Run("recovers by itself", func(t *testing.T) {
		for _, fails := range []failure{refused, cannotPull, exitsAtOnce, noProcess, unreachable} {
			w := newWorld(t, group("cg1", 3))
			w.fails = with(newImage, fails)
			w.change(image(newImage))
			for range 50 {
				w.step()
			}
			w.fails = nil
			w.finishWithin(30)
			w.expectStarts(2, 2, 2)
			w.expectLeast("cg1", 2)
		}
	})
}

// A node that serves nothing is replaced before one that serves, and nobody waits for
// it to finish its loads.
func TestBrokenNodeIsReplacedFirst(t *testing.T) {
	for _, broken := range []string{"d-cg1-0", "d-cg1-1", "d-cg1-2"} {
		for _, fails := range []failure{cannotPull, exitsAtOnce, noProcess} {
			t.Run(broken+" "+string(fails), func(t *testing.T) {
				w := newWorld(t, group("cg1", 3))
				w.fails = with(oldImage, fails, broken)
				w.step()
				w.watch()
				w.change(image(newImage))
				w.finishWithin(25)
				w.expectLeast("cg1", 2)
				for _, pod := range []string{"d-cg1-0", "d-cg1-1", "d-cg1-2"} {
					if pod != broken && w.drains[pod] != 1 {
						t.Errorf("%s was told %d times to finish its loads", pod, w.drains[pod])
					}
				}
			})
		}
	}

	t.Run("every node", func(t *testing.T) {
		for _, fails := range []failure{cannotPull, exitsAtOnce, noProcess} {
			w := newWorld(t, group("cg1", 3))
			w.fails = with(oldImage, fails)
			w.step()
			w.change(image(newImage))
			w.finishWithin(25)
		}
	})
}

// The Operator waits until FE has seen a new start of the backend. A version of Doris
// that reports less must not stop the rollout forever.
func TestRolloutWithoutDetailsFromFE(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeDoris)
		steps  int
	}{
		"starts":         {func(d *fakeDoris) { d.noStarts = true }, 100},
		"compute groups": {func(d *fakeDoris) { d.noGroups = true }, 25},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, group("cg1", 2))
			tc.change(w.doris)
			w.change(image(newImage))
			w.finishWithin(tc.steps)
			w.expectLeast("cg1", 1)
		})
	}
}

// A blocked group does not keep the Operator from its other work.
func TestBlockedRolloutLeavesOtherGroupsAlone(t *testing.T) {
	w := newWorld(t, group("cg1", 3), group("cg2", 1))
	w.fails = with(newImage, cannotPull)
	w.change(image(newImage))
	for range 10 {
		w.step()
	}
	w.expectBlocked("spec.computeGroups[cg1]: d-cg1-2 does not come up: ")

	w.change(func(s *spec) { s.ComputeGroups = append(s.ComputeGroups[:1], group("cg3", 1)) })
	w.until("cg2 is gone and cg3 runs", func() bool {
		return w.statefulSet("d-cg2").UID == "" && w.ready("d-cg3-0")
	})
	w.expectBlocked("d-cg1-2 does not come up: ")

	// The scale-in waits, and says what for.
	w.change(count(2))
	w.expectHeld(3, "d-cg1 stays at 3 replicas instead of 2", "d-cg1-2 does not come up: container compute is waiting (ImagePullBackOff)")
	w.change(image(oldImage))
	w.finishWithin(25)
}
