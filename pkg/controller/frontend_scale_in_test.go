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
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eachFrontendWorld runs a test with the FE of both kinds of cluster.
func eachFrontendWorld(t *testing.T, replicas, voters int32, test func(*testing.T, *frontendWorld)) {
	for name, cluster := range map[string]client.Object{"integrated": &dorisv1.DorisCluster{}, "disaggregated": &dv1.DorisDisaggregatedCluster{}} {
		t.Run(name, func(t *testing.T) { test(t, newFrontendWorld(t, cluster, replicas, voters)) })
	}
}

func TestFrontendScaleInKeepsVoters(t *testing.T) {
	eachFrontendWorld(t, 3, 3, func(t *testing.T, w *frontendWorld) {
		claims := w.claims()
		w.change(func() { w.setFE(1, 1) })
		w.reconcile()
		w.reconcile()
		w.expectBlocked(condition.ReasonScaleInBlocked, "replicas = 1 would stop these voting FEs: d-fe-1, d-fe-2 (", "Set replicas to at least 3 and electionNumber to 3")
		w.expectFE(3, 0)
		if got := w.claims(); !slices.Equal(got, claims) {
			t.Errorf("got the claims %q, want %q", got, claims)
		}

		w.change(func() { w.setFE(3, 3) })
		w.reconcile()
		w.expectReconciled()
		w.expectFE(3, 0)

		// The administrator removes the voters in Doris.
		w.change(func() { w.setFE(1, 1) })
		w.reconcile()
		w.expectFE(3, 0)
		w.doris.do(func() { w.doris.frontends = w.doris.frontends[:1] })
		w.reconcile()
		if got := *w.statefulSet().Spec.Replicas; got != 1 {
			t.Errorf("got %d replicas after the voters left, want 1", got)
		}
	})
}

// The Operator must not write another replica count into the spec.
func TestFrontendScaleInBelowElectionNumber(t *testing.T) {
	w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 4, 3)
	w.change(func() { w.setFE(2, 3) })
	w.reconcile()
	w.expectBlocked(condition.ReasonScaleInBlocked, "replicas = 2 would stop these voting FEs: d-fe-2 (", "Set replicas to at least 3 and electionNumber to 3")
	w.expectFE(4, 0)
	if got := *w.cluster.(*dorisv1.DorisCluster).Spec.FeSpec.Replicas; got != 2 {
		t.Errorf("the Operator changed spec.feSpec.replicas to %d", got)
	}
	w.change(func() { w.setFE(3, 3) })
	w.reconcile()
	w.expectReconciled()
	w.expectFE(3, 0, "d-fe-3")
}

func TestFrontendScaleInRemovesObservers(t *testing.T) {
	eachFrontendWorld(t, 5, 3, func(t *testing.T, w *frontendWorld) {
		// Another cluster with the same name registers its FE here too.
		other := "d-fe-3.d-fe-internal.other.svc.cluster.local"
		w.doris.add(other, "OBSERVER", true)
		w.change(func() { w.setFE(3, 3) })
		w.reconcile()
		w.reconcile()
		w.expectReconciled()
		w.expectFE(3, 0, "d-fe-3", "d-fe-4")
		if got := w.claims(); len(got) != 3 {
			t.Errorf("got the claims %q, want those of three Pods", got)
		}
		if !slices.Contains(w.doris.hosts(), other) {
			t.Errorf("the Operator dropped the FE of another cluster, got %q", w.doris.hosts())
		}
	})
}

// Only the replica count waits for Doris.
func TestFrontendScaleInWaitsForDoris(t *testing.T) {
	for name, tc := range map[string]struct {
		set             func(d *fakeDoris, on bool)
		reason, message string
	}{
		"FE does not answer": {func(d *fakeDoris, on bool) { d.down = on },
			condition.ReasonScaleInBlocked, "d-fe stays at 4 replicas instead of 3, because the Operator cannot ask Doris which FEs vote"},
		"wrong password": {func(d *fakeDoris, on bool) { d.denied = on },
			condition.ReasonManagementLoginFailed, "d-fe stays at 4 replicas instead of 3, because the Operator cannot ask Doris which FEs vote: FE rejected the management login"},
		"Doris refuses": {func(d *fakeDoris, on bool) { d.refuses = on },
			condition.ReasonScaleInBlocked, "d-fe stays at 4 replicas instead of 3, because Doris did not remove an observer: drop observer d-fe-3.d-fe-internal.test.svc.cluster.local:9010 failed: Error 1105 (HY000): errCode = 2, detailMessage = not in safe time, try later"},
	} {
		t.Run(name, func(t *testing.T) {
			eachFrontendWorld(t, 4, 3, func(t *testing.T, w *frontendWorld) {
				claims := w.claims()
				w.doris.do(func() { tc.set(w.doris, true) })
				w.change(func() { w.setFE(3, 3); w.setMemory("9Gi") })
				w.reconcile()
				w.expectBlocked(tc.reason, tc.message)
				st := w.statefulSet()
				if got := *st.Spec.Replicas; got != 4 {
					t.Errorf("got %d replicas, want 4", got)
				}
				if got := st.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().String(); got != "9Gi" {
					t.Errorf("got %s of memory, want 9Gi", got)
				}
				if got := w.claims(); !slices.Equal(got, claims) {
					t.Errorf("got the claims %q, want %q", got, claims)
				}
				restarts := w.restarts
				w.reconcile()
				if _, ok := w.cluster.(*dorisv1.DorisCluster); ok && w.restarts != restarts {
					t.Errorf("%d Pods restarted again", w.restarts-restarts)
				}

				w.doris.do(func() { tc.set(w.doris, false) })
				for range 20 {
					w.reconcile()
				}
				w.expectReconciled()
				if got := *w.statefulSet().Spec.Replicas; got != 3 || !slices.Equal(w.doris.dropped, []string{"d-fe-3"}) {
					t.Errorf("got %d replicas and dropped %q, want 3 and d-fe-3", got, w.doris.dropped)
				}
			})
		})
	}
}

// In IP mode, an FE Pod can leave a registration behind when its IP changes.
func TestFrontendScaleInWithStaleRegistration(t *testing.T) {
	for name, tc := range map[string]struct {
		registered bool
		dropped    []string
	}{
		"registered again": {true, []string{"10.0.1.5"}},
		"not registered":   {false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 5, 3)
			w.useIPMode()
			if !tc.registered {
				w.doris.do(func() { w.doris.frontends = w.doris.frontends[:4] })
			}
			w.doris.add("10.0.0.99", "OBSERVER", false)
			w.change(func() { w.setFE(4, 3) })
			w.reconcile()
			w.expectReconciled()
			w.expectFE(4, w.restarts, tc.dropped...)
			if hosts := w.doris.hosts(); !slices.Contains(hosts, "10.0.1.4") || !slices.Contains(hosts, "10.0.0.99") {
				t.Errorf("got the frontends %q", hosts)
			}
		})
	}
}

// electionNumber does not change the role of an FE that has joined.
func TestDisaggregatedElectionNumberAlone(t *testing.T) {
	w := newFrontendWorld(t, &dv1.DorisDisaggregatedCluster{}, 3, 3)
	w.change(func() { w.setFE(3, 1) })
	for range 3 {
		w.reconcile()
	}
	w.expectBlocked(condition.ReasonFERolloutBlocked, "d-fe-1 is registered as FOLLOWER, which does not match electionNumber = 1", "Set it to the number of FEs with Role FOLLOWER in SHOW FRONTENDS")
	w.expectFE(3, 0)
	w.change(func() { w.setFE(3, 3) })
	for range 3 {
		w.reconcile()
	}
	w.expectReconciled()
	w.expectFE(3, 0)
}

// While the count waits, the FEs are still a group. The Operator replaces them
// one after the other, and Kubernetes must not do so.
func TestDisaggregatedRolloutDuringScaleInToOne(t *testing.T) {
	w := newFrontendWorld(t, &dv1.DorisDisaggregatedCluster{}, 2, 1)
	w.doris.do(func() { w.doris.refuses = true })
	w.change(func() { w.setFE(1, 1); w.setMemory("9Gi") })
	w.reconcile()
	w.expectBlocked(condition.ReasonScaleInBlocked, "d-fe stays at 2 replicas instead of 1")
	w.expectFE(2, 0)
	for range 9 {
		w.reconcile()
	}
	w.expectBlocked(condition.ReasonScaleInBlocked, "d-fe stays at 2 replicas instead of 1")
	w.expectFE(2, 2)

	w.doris.do(func() { w.doris.refuses = false })
	w.reconcile()
	w.reconcile()
	w.expectReconciled()
	w.expectFE(1, 2, "d-fe-1")
}

// A correction of the template must not wait for a scale-in that Doris holds,
// because the rollout that comes before the scale-in waits for the correction.
func TestDisaggregatedCorrectionDuringScaleIn(t *testing.T) {
	w := newFrontendWorld(t, &dv1.DorisDisaggregatedCluster{}, 4, 3)
	// SHOW FRONTENDS can list an observer as not joined although it runs.
	w.doris.do(func() { w.doris.refuses, w.doris.frontends[3]["Join"] = true, "false" })
	w.change(func() { w.setFE(3, 1) })
	for range 3 {
		w.reconcile()
	}
	w.expectBlocked(condition.ReasonFERolloutBlocked, "d-fe-1 is registered as FOLLOWER, which does not match electionNumber = 1")
	w.change(func() { w.setFE(3, 3) })
	w.reconcile()
	w.expectBlocked(condition.ReasonScaleInBlocked, "d-fe stays at 4 replicas instead of 3, because Doris did not remove an observer")
	w.expectFE(4, 0)

	w.doris.do(func() { w.doris.refuses = false })
	w.reconcile()
	w.reconcile()
	w.expectReconciled()
	w.expectFE(3, 0, "d-fe-3")
}

func TestFrontendAddressModeChange(t *testing.T) {
	const noKey, ipMode, fqdnMode = "http_port = 8030\n", "enable_fqdn_mode = false\n", "enable_fqdn_mode = true\n"
	memory := func(w *frontendWorld) string {
		return w.statefulSet().Spec.Template.Spec.Containers[0].Resources.Requests.Memory().String()
	}
	apply := func(w *frontendWorld, conf, memory string) {
		w.setConf(conf)
		w.change(func() { w.setMemory(memory) })
		drainEvents(w.recorder)
		w.reconcile()
	}
	t.Run("an IP cluster", func(t *testing.T) {
		w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 3, 3)
		w.useIPMode()
		w.setConf(noKey)
		w.reconcile()

		// The mode does not change, so FE does not have to answer.
		w.doris.do(func() { w.doris.down = true })
		apply(w, noKey, "9Gi")
		w.expectReconciled()
		if got := memory(w); got != "9Gi" {
			t.Errorf("got %s of memory, want 9Gi", got)
		}
		if events := drainEvents(w.recorder); !slices.ContainsFunc(events, func(e string) bool {
			return strings.HasPrefix(e, "Warning IPModeDeprecated ") && strings.Contains(e, "cannot check how the frontends of this cluster are registered")
		}) {
			t.Errorf("no Warning event says that the registration is unknown, got %q", events)
		}

		restarts := w.restarts
		for _, down := range []bool{true, false} {
			w.doris.do(func() { w.doris.down = down })
			apply(w, fqdnMode, "10Gi")
			w.expectBlocked(condition.ReasonAddressModeMismatch, "set enable_fqdn_mode = false in that fe.conf again")
			if got := memory(w); got != "9Gi" || w.restarts != restarts {
				t.Errorf("got %s of memory and %d restarts, want no change", got, w.restarts-restarts)
			}
		}
		apply(w, ipMode, "10Gi")
		w.expectReconciled()
		if got := memory(w); got != "10Gi" {
			t.Errorf("got %s of memory, want 10Gi", got)
		}

		// The documented migration registers every FE by hostname first.
		w.doris.do(func() {
			for i, fe := range w.doris.frontends {
				fe["Host"] = podHost(i)
			}
		})
		apply(w, fqdnMode, "11Gi")
		w.expectReconciled()
		if got := memory(w); got != "11Gi" {
			t.Errorf("got %s of memory, want 11Gi", got)
		}
	})
	// A wrong fe.conf was applied while FE did not answer, so no FE can start.
	t.Run("an FQDN cluster whose FE fails in IP mode", func(t *testing.T) {
		w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 1, 1)
		w.doris.do(func() { w.doris.down = true })
		apply(w, ipMode, "9Gi")
		setState := func(state corev1.ContainerState) {
			pods := &corev1.PodList{}
			w.must(w.api.List(context.Background(), pods))
			for _, pod := range pods.Items {
				pod.Status.ContainerStatuses[0].Ready, pod.Status.ContainerStatuses[0].State = false, state
				w.must(w.api.Status().Update(context.Background(), &pod))
			}
		}

		// An FE that is still starting tells nothing.
		setState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		apply(w, fqdnMode, "10Gi")
		w.expectBlocked(condition.ReasonAddressModeMismatch, "cannot check how the frontends of this cluster are registered")

		setState(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}})
		w.reconcile()
		w.expectReconciled()
		if got := memory(w); got != "10Gi" {
			t.Errorf("got %s of memory, want 10Gi", got)
		}
	})
	t.Run("an FQDN cluster", func(t *testing.T) {
		w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 3, 3)
		w.doris.do(func() { w.doris.down = true })
		apply(w, fqdnMode, "9Gi")
		w.expectReconciled()
		if got := memory(w); got != "9Gi" {
			t.Errorf("got %s of memory, want 9Gi", got)
		}
	})
	// These releases used the same probe in both modes.
	t.Run("an FQDN cluster of release 25.8.0", func(t *testing.T) {
		w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 3, 3)
		w.useProbeOf25()
		w.doris.do(func() { w.doris.down = true })
		apply(w, fqdnMode, "9Gi")
		w.expectReconciled()
		if got := memory(w); got != "9Gi" {
			t.Errorf("got %s of memory, want 9Gi", got)
		}
	})
}
