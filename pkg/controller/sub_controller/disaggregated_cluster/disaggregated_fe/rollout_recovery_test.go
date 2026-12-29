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

package disaggregated_fe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// With a known user, the rendering does not have to look into the image.
var root = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}

type podState func(*corev1.PodStatus)

func crashLoop(s *corev1.PodStatus) {
	s.ContainerStatuses[0].RestartCount = 3
	s.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}
}

// Since Kubernetes 1.35, a container that failed again stays Terminated for up to
// a minute before it is in CrashLoopBackOff.
func terminated(s *corev1.PodStatus) {
	s.ContainerStatuses[0].RestartCount = 3
	s.ContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
}

func firstExit(s *corev1.PodStatus) {
	s.ContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
}

func noImage(s *corev1.PodStatus) {
	s.Phase = corev1.PodPending
	s.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}
}

func initFails(s *corev1.PodStatus) {
	s.Phase = corev1.PodPending
	s.InitContainerStatuses = []corev1.ContainerStatus{{Name: "check-volume-permissions", RestartCount: 2,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	s.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "PodInitializing"}
}

func unschedulable(s *corev1.PodStatus) {
	s.Phase, s.ContainerStatuses = corev1.PodPending, nil
	s.Conditions = append(s.Conditions, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available: 3 Insufficient memory."})
}

func starting(s *corev1.PodStatus) {
	s.ContainerStatuses[0].Started = ptr.To(false)
	s.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{}
}

func unready(s *corev1.PodStatus) {
	s.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{}
}

// set gives an FE Pod another state. Without one, the FE is Ready.
func (f *rolloutTest) set(i int, state podState) {
	f.Helper()
	var p corev1.Pod
	f.must(f.api.Get(context.Background(), client.ObjectKeyFromObject(f.pods[i]), &p))
	p.Status = *f.pods[i].Status.DeepCopy()
	if state != nil {
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		p.Status.ContainerStatuses[0].Ready = false
		state(&p.Status)
	}
	f.must(f.api.Status().Update(context.Background(), &p))
}

// recreate plays the StatefulSet controller, and Doris if the FE is Ready.
func (f *rolloutTest) recreate(i int, state podState) {
	f.Helper()
	p := f.pods[i].DeepCopy()
	p.UID, p.ResourceVersion = types.UID(fmt.Sprintf("%s-%d", p.Name, len(f.deleted))), ""
	p.Labels[revisionLabel] = f.live().Status.UpdateRevision
	f.must(f.api.Create(context.Background(), p))
	f.set(i, state)
	f.rows[i].LastStartTime = ptr.To(fmt.Sprintf("2026-10-01 11:00:%02d", len(f.deleted)))
	other := slices.IndexFunc(f.rows, func(r *mysql.Frontend) bool { return r != f.rows[i] && r.Role == mysql.FE_FOLLOWER_ROLE })
	if f.rows[i].IsMaster && other >= 0 {
		f.elect(other)
	}
}

func (f *rolloutTest) reconcile() error {
	f.Helper()
	before := len(f.deleted)
	_, err := f.c.reconcileStatefulset(context.Background(), f.desired.DeepCopy(), f.ddc)
	if _, held := condition.From(err); err != nil && !held {
		f.Fatal(err)
	}
	if len(f.deleted) > before+1 {
		f.Fatalf("several deletions at once: %v", f.deleted[before:])
	}
	return err
}

// wantDeleted reconciles until an FE is deleted, but not forever.
func (f *rolloutTest) wantDeleted(want ...int) error {
	f.Helper()
	before := len(f.deleted)
	var err error
	for n := 0; n < 4 && len(f.deleted) == before; n++ {
		err = f.reconcile()
	}
	var got []int
	for _, uid := range f.deleted[before:] {
		got = append(got, slices.IndexFunc(f.pods, func(p *corev1.Pod) bool { return strings.HasPrefix(string(uid), p.Name+"-") }))
	}
	if !slices.Equal(got, want) {
		f.Fatalf("deleted FEs %v, want %v, result: %v", got, want, err)
	}
	return err
}

func (f *rolloutTest) observe(revision string) {
	f.Helper()
	sts := f.live()
	sts.Status.UpdateRevision = revision
	f.must(f.api.Status().Update(context.Background(), sts))
}

func (f *rolloutTest) render() *appsv1.StatefulSet {
	f.Helper()
	sts, err := f.c.RenderStatefulSet(context.Background(), f.ddc, nil)
	f.must(err)
	return sts
}

// change edits the cluster. The StatefulSet gets the new template at once.
func (f *rolloutTest) change(revision string, edit func(*v1.FeSpec)) {
	f.Helper()
	edit(&f.ddc.Spec.FeSpec)
	f.desired = f.render()
	want := f.desired.Spec.Template.Spec
	if err := f.reconcile(); f.live().Spec.Template.Spec.Containers[0].Image != want.Containers[0].Image ||
		f.live().Spec.Template.Spec.PriorityClassName != want.PriorityClassName {
		f.Fatalf("the change of the cluster is not in the StatefulSet: %v", err)
	}
	f.observe(revision)
}

func image(name string) func(*v1.FeSpec) { return func(s *v1.FeSpec) { s.Image = name } }

// finish replaces the FEs in this order, each after the previous one has joined.
func (f *rolloutTest) finish(order ...int) {
	f.Helper()
	for _, i := range order {
		_ = f.wantDeleted(i)
		f.recreate(i, starting)
		_ = f.wantDeleted()
		f.set(i, nil)
	}
	_ = f.wantDeleted()
	if a := f.action(); a != nil {
		f.Fatalf("the rollout has not finished: %+v", a)
	}
}

// start uses the current feSpec for the existing FEs.
func (f *rolloutTest) start() {
	f.Helper()
	f.ddc.Spec.FeSpec.ContainerSecurityContext = root
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	for range 2 {
		sts := f.live()
		sts.Spec = *f.desired.Spec.DeepCopy()
		f.must(f.api.Update(context.Background(), sts))
		f.desired = f.render()
	}
	f.observe("old")
}

// The FEs that failed are down, so nothing is lost with their Pods. They can need
// each other for a majority, and Doris cannot answer without one.
func TestCorrectionReplacesFailedFEs(t *testing.T) {
	for name, state := range map[string]podState{"crash loop": crashLoop, "terminated": terminated, "no image": noImage, "init container": initFails, "unschedulable": unschedulable} {
		for _, tc := range []struct{ failed, healthy []int }{
			{[]int{0}, []int{2, 1}}, {[]int{1}, []int{2, 0}}, {[]int{2}, []int{0, 1}},
			{[]int{1, 0}, []int{2}}, {[]int{2, 1}, []int{0}}, {[]int{2, 1, 0}, nil},
		} {
			t.Run(fmt.Sprint(name, tc.failed), func(t *testing.T) {
				f := newRollout(t, 3, 1)
				f.start()
				for _, i := range tc.failed {
					f.set(i, state)
				}
				f.change("fixed", image("fe:fixed"))
				f.sqlErr = errors.New("no majority")
				for _, i := range tc.failed {
					_ = f.wantDeleted(i)
					f.recreate(i, starting)
				}
				_ = f.wantDeleted() // a healthy FE waits until all others are Ready
				for _, i := range tc.failed {
					f.set(i, nil)
				}
				f.sqlErr = nil
				if len(tc.healthy) != 0 {
					f.elect(tc.healthy[len(tc.healthy)-1])
				}
				f.finish(tc.healthy...)
			})
		}
	}
}

// An FE that is not Ready can still vote.
func TestFailedFEBeforeUnreadyFE(t *testing.T) {
	for _, failed := range []int{1, 2} {
		other := 3 - failed
		f := newRollout(t, 3, 0)
		f.start()
		f.set(failed, crashLoop)
		f.set(other, unready)
		f.change("fixed", image("fe:fixed"))
		_ = f.wantDeleted(failed)
		f.recreate(failed, starting)
		_ = f.wantDeleted()
		f.set(failed, nil)
		_ = f.wantDeleted(other)
		f.recreate(other, nil)
		f.finish(0)
	}
}

// All of them can hold the majority together, although none is Ready.
func TestUnreadyFEsOneByOne(t *testing.T) {
	f := newRollout(t, 3, 0)
	f.start()
	for i := range f.pods {
		f.set(i, unready)
	}
	f.change("fixed", image("fe:fixed"))
	for _, i := range []int{2, 1, 0} {
		_ = f.wantDeleted(i)
		f.recreate(i, starting)
		_ = f.wantDeleted()
		f.set(i, nil)
	}
}

// The master exits once if it loses the majority, and starts again at once.
func TestStartingFEIsNotReplaced(t *testing.T) {
	for _, state := range []podState{starting, firstExit} {
		f := newRollout(t, 3, 0)
		f.start()
		f.set(1, state)
		f.change("fixed", image("fe:fixed"))
		if err := f.wantDeleted(); err == nil || !strings.Contains(err.Error(), "waiting for db-fe-1 to be Ready") {
			t.Fatal(err)
		}
		f.set(1, nil)
		f.finish(2, 1, 0)
	}
}

func TestReplacementDoesNotStart(t *testing.T) {
	for reason, state := range map[string]podState{
		"container fe is waiting (CrashLoopBackOff)":                            crashLoop,
		"container fe is waiting (ImagePullBackOff)":                            noImage,
		"init container check-volume-permissions is waiting (CrashLoopBackOff)": initFails,
		"unschedulable: 0/3 nodes are available: 3 Insufficient memory":         unschedulable,
	} {
		t.Run(reason, func(t *testing.T) {
			f := newRollout(t, 3, 1)
			f.start()
			f.change("bad", image("fe:bad"))
			_ = f.wantDeleted(2)
			f.recreate(2, state)
			want := "db-fe-2 does not start: " + reason + ". The rollout goes on when it starts, or when you correct feSpec or its ConfigMaps. The other FEs keep running until then"
			if err := f.wantDeleted(); err == nil || err.Error() != want {
				t.Fatalf("got  %v\nwant %s", err, want)
			}
			// The first correction is wrong as well.
			f.change("worse", image("fe:worse"))
			_ = f.wantDeleted(2)
			f.recreate(2, terminated)
			if err := f.wantDeleted(); err == nil || !strings.Contains(err.Error(), "container fe is waiting (CrashLoopBackOff)") {
				t.Fatal(err)
			}
			f.change("fixed", image("fe:fixed"))
			_ = f.wantDeleted(2)
			f.recreate(2, nil)
			f.finish(0, 1)
		})
	}
}

// db-fe-2 cannot come back, for example because its node is gone with its volume. The
// correction still has to reach db-fe-1, so that Doris has a majority again.
func TestFailedFEDoesNotHoldTheOthers(t *testing.T) {
	f := newRollout(t, 3, 0)
	f.start()
	f.set(2, crashLoop)
	f.set(1, crashLoop)
	f.change("fixed", image("fe:fixed"))
	_ = f.wantDeleted(2)
	f.recreate(2, unschedulable)
	_ = f.wantDeleted(1)
	f.recreate(1, nil)
	if err := f.wantDeleted(); err == nil || !strings.Contains(err.Error(), "db-fe-2 does not start") {
		t.Fatal(err)
	}
}

func TestFEProcess(t *testing.T) {
	exit := func(started, finished int64) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, StartedAt: metav1.Unix(started, 0), FinishedAt: metav1.Unix(finished, 0)}}
	}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	const now = 1_800_000_000
	for name, tc := range map[string]struct {
		phase  corev1.PodPhase
		status corev1.ContainerStatus
		want   sc.FEProcess
	}{
		"no process yet":           {corev1.PodPending, corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}, sc.FENew},
		"after a node restart":     {corev1.PodPending, corev1.ContainerStatus{State: waiting, LastTerminationState: exit(now, now+9)}, sc.FEDown},
		"in backoff":               {corev1.PodRunning, corev1.ContainerStatus{State: waiting, RestartCount: 4}, sc.FEDown},
		"fails again":              {corev1.PodRunning, corev1.ContainerStatus{State: exit(now, now+30), RestartCount: 1}, sc.FEDown},
		"cannot be started":        {corev1.PodRunning, corev1.ContainerStatus{State: exit(0, now), RestartCount: 1}, sc.FEDown},
		"first exit":               {corev1.PodRunning, corev1.ContainerStatus{State: exit(now, now+30)}, sc.FEStarting},
		"exit after a long run":    {corev1.PodRunning, corev1.ContainerStatus{State: exit(now, now+3600), RestartCount: 4}, sc.FEStarting},
		"port not open":            {corev1.PodRunning, corev1.ContainerStatus{State: running, RestartCount: 4, Started: ptr.To(false)}, sc.FEStarting},
		"port open":                {corev1.PodRunning, corev1.ContainerStatus{State: running, RestartCount: 4, Started: ptr.To(true)}, sc.FEUp},
		"container never reported": {corev1.PodPending, corev1.ContainerStatus{}, sc.FENew},
		"evicted":                  {corev1.PodFailed, corev1.ContainerStatus{}, sc.FEDown},
	} {
		tc.status.Name = "fe"
		sidecar := corev1.ContainerStatus{Name: "sidecar", State: waiting, RestartCount: 9}
		pod := &corev1.Pod{Status: corev1.PodStatus{Phase: tc.phase, ContainerStatuses: []corev1.ContainerStatus{sidecar, tc.status}}}
		if got := sc.FEProcessOf(pod); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

// Every change goes on with the newest template. An FE that was replaced has to
// join first, on whichever revision it started.
func TestSecondChangeDuringRollout(t *testing.T) {
	for name, tc := range map[string]struct {
		play func(*rolloutTest)
		then []int
	}{
		"before the first deletion": {func(f *rolloutTest) {
			_ = f.reconcile()
			f.observe("restart")
		}, []int{2, 0, 1}},
		"while an FE is absent": {func(f *rolloutTest) {
			_ = f.wantDeleted(2)
			f.observe("restart")
			f.recreate(2, nil)
		}, []int{0, 1}},
		"after an FE came back": {func(f *rolloutTest) {
			_ = f.wantDeleted(2)
			f.recreate(2, starting)
			f.observe("restart")
			_ = f.wantDeleted()
			f.set(2, nil)
		}, []int{2, 0, 1}},
		"undone": {func(f *rolloutTest) {
			_ = f.wantDeleted(2)
			f.observe("restart")
			f.recreate(2, nil)
			f.observe("new")
		}, []int{2, 0, 1}},
		"image": {func(f *rolloutTest) {
			_ = f.wantDeleted(2)
			f.recreate(2, nil)
			f.change("image", image("fe:next"))
		}, []int{2, 0, 1}},
		"priority class while an FE is absent": {func(f *rolloutTest) {
			_ = f.wantDeleted(2)
			f.recreate(2, nil) // still with the previous template
			f.change("class", func(s *v1.FeSpec) { s.PriorityClassName = "" })
		}, []int{2, 0, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRollout(t, 3, 1)
			f.ddc.Spec.FeSpec.PriorityClassName = "deleted"
			f.start()
			f.observe("new")
			tc.play(f)
			f.finish(tc.then...)
		})
	}
}

func TestOnlyTheCountWaitsForTheRollout(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.start()
	f.change("new", image("fe:new"))
	_ = f.wantDeleted(2)
	f.change("next", func(s *v1.FeSpec) { s.Image, s.Replicas = "fe:next", ptr.To(int32(5)) })
	if n := *f.live().Spec.Replicas; n != 3 {
		t.Fatalf("%d FEs in the middle of the rollout", n)
	}
	f.recreate(2, nil)
	f.finish(0, 1)
	if n := *f.live().Spec.Replicas; n != 5 {
		t.Fatalf("%d FEs after the rollout", n)
	}
}

// The observer that fails is the one that has to go. Neither waits for the other.
func TestFailedFEThatLeaves(t *testing.T) {
	f := newRollout(t, 4, 1)
	_ = f.wantDeleted(3)
	f.recreate(3, crashLoop)
	if err := f.wantDeleted(); err == nil {
		t.Fatal("db-fe-3 fails, but nothing is reported")
	}
	f.ddc.Spec.FeSpec.Replicas = ptr.To(int32(3))
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	if err := f.c.reconcileRollout(context.Background(), f.ddc, f.desired.DeepCopy(), f.live()); err != nil {
		t.Fatalf("the scale-in waits for the FE that it removes: %v", err)
	}
	f.observe("newer") // the FE that leaves is not replaced first either
	if err := f.c.reconcileRollout(context.Background(), f.ddc, f.desired.DeepCopy(), f.live()); err != nil || len(f.deleted) != 1 {
		t.Fatalf("deleted %v: %v", f.deleted, err)
	}
	f.observe("new")
	sts := f.live()
	sts.Spec.Replicas = ptr.To(int32(3))
	f.must(f.api.Update(context.Background(), sts))
	f.must(f.api.Delete(context.Background(), f.pods[3]))
	f.rows, f.pods = f.rows[:3], f.pods[:3]
	f.finish(2, 0, 1)
}

func TestTwoVoters(t *testing.T) {
	for master, order := range [][]int{{2, 1, 0}, {2, 0, 1}} {
		f := newRollout(t, 3, master)
		f.ddc.Spec.FeSpec.ElectionNumber = ptr.To(int32(2))
		f.rows[2].Role = mysql.FE_OBSERVE_ROLE
		f.start()
		f.change("new", image("fe:next"))
		f.finish(order...)
	}
}

// A role is fixed when an FE joins. Only the number of voting FEs has to be right.
func TestVotingFEs(t *testing.T) {
	const roles = `. electionNumber does not change the role of an FE that has joined. Set it to %d, or first change the roles as described in https://github.com/apache/doris-operator/blob/master/doc/operation/scale_up_down.md#change-the-role-of-an-fe`
	for _, tc := range []struct {
		voters  []int
		wrong   int32
		message string
		order   []int
	}{
		{[]int{0}, 3, "electionNumber = 3, but in Doris only db-fe-0 votes, and db-fe-1, db-fe-2 do not", []int{2, 1, 0}},
		{[]int{0, 2}, 3, "electionNumber = 3, but in Doris 2 FEs vote (db-fe-0, db-fe-2), and db-fe-1 does not", []int{1, 2, 0}},
		{[]int{0, 1, 2}, 1, "electionNumber = 1, but in Doris 3 FEs vote (db-fe-0, db-fe-1, db-fe-2)", []int{2, 1, 0}},
	} {
		f := newRollout(t, 3, 0)
		for i, row := range f.rows {
			if !slices.Contains(tc.voters, i) {
				row.Role = mysql.FE_OBSERVE_ROLE
			}
		}
		f.ddc.Spec.FeSpec.ElectionNumber = ptr.To(tc.wrong)
		f.start()
		f.change("new", image("fe:next"))
		want := tc.message + fmt.Sprintf(roles, len(tc.voters))
		if err := f.wantDeleted(); err == nil || err.Error() != want {
			t.Fatalf("got  %v\nwant %s", err, want)
		}
		f.ddc.Spec.FeSpec.ElectionNumber = ptr.To(int32(len(tc.voters)))
		f.change("right", func(*v1.FeSpec) {})
		f.finish(tc.order...)
	}
}

// The FEs that have to vote can be the ones that a change of the count adds.
func TestCountDoesNotWaitForRoles(t *testing.T) {
	f := newRollout(t, 2, 0)
	f.ddc.Spec.FeSpec.ElectionNumber = nil
	f.rows[1].Role = mysql.FE_OBSERVE_ROLE
	f.start()
	f.change("new", image("fe:next"))
	_ = f.wantDeleted(1)
	f.recreate(1, starting)
	f.change("three", func(s *v1.FeSpec) { s.Replicas, s.ElectionNumber = ptr.To(int32(3)), ptr.To(int32(3)) })
	if err := f.wantDeleted(); err == nil || *f.live().Spec.Replicas != 2 {
		t.Fatalf("db-fe-1 is not back, but there are %d FEs: %v", *f.live().Spec.Replicas, err)
	}
	f.set(1, nil)
	_ = f.wantDeleted()
	if n := *f.live().Spec.Replicas; n != 3 {
		t.Fatalf("%d FEs, although another one has to vote", n)
	}
}

func TestFEsWithoutPersistentVolume(t *testing.T) {
	const want = `the FE metadata (meta_dir = /opt/apache-doris/fe/doris-meta) is not on a persistent volume. An FE loses it with its Pod, and can then start a new, empty cluster. ` +
		`The Operator therefore does not replace the FEs. Do not delete their Pods. For the steps of this change, see https://github.com/apache/doris-operator/blob/master/doc/operation/upgrade_order.md#fes-without-a-persistent-volume`
	for _, replicas := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(replicas), func(t *testing.T) {
			f := newRollout(t, replicas, 0)
			f.ddc.Spec.FeSpec.PersistentVolume, f.ddc.Spec.FeSpec.ElectionNumber = nil, nil
			f.start()
			f.change("new", image("fe:next"))
			for _, state := range []podState{nil, crashLoop, unready} {
				f.set(0, state)
				err := f.wantDeleted()
				if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonFERolloutBlocked || err.Error() != want {
					t.Fatalf("got  %v\nwant %s", err, want)
				}
			}
			// More FEs join without a restart of the others, if these work.
			f.ddc.Spec.FeSpec.Replicas = ptr.To(int32(replicas + 1))
			f.desired = f.render()
			for want, state := range []podState{unready, nil} {
				f.set(0, state)
				if err := f.reconcile(); (err == nil) != (state == nil) || *f.live().Spec.Replicas != int32(replicas+want) {
					t.Fatalf("%d FEs, want %d: %v", *f.live().Spec.Replicas, replicas+want, err)
				}
			}
		})
	}
}

// An FE that has never started has no metadata to lose. Its Pod can wait for an
// image or a node that the first feSpec of a new cluster named wrongly.
func TestNewFEsWithoutPersistentVolume(t *testing.T) {
	for name, state := range map[string]podState{"no image": noImage, "init container": initFails, "unschedulable": unschedulable} {
		for _, replicas := range []int{1, 3} {
			t.Run(fmt.Sprint(name, replicas), func(t *testing.T) {
				f := newRollout(t, replicas, 0)
				f.ddc.Spec.FeSpec.PersistentVolume, f.ddc.Spec.FeSpec.ElectionNumber = nil, nil
				f.start()
				for i := range f.pods {
					f.set(i, state)
				}
				f.change("wrong", image("fe:wrong"))
				for i := replicas - 1; i >= 0; i-- {
					_ = f.wantDeleted(i)
					f.recreate(i, state)
				}
				f.change("fixed", image("fe:fixed"))
				for i := replicas - 1; i >= 0; i-- {
					_ = f.wantDeleted(i)
					f.recreate(i, nil)
				}
				if err := f.wantDeleted(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// Kubernetes replaces a single FE whose metadata outlives the Pod. It is the
// configuration that Doris reads that names the directory of the metadata.
func TestStrategyFollowsTheMetadata(t *testing.T) {
	conf := map[string]interface{}{sc.FEMetaPathKey: "/data/fe/meta"}
	for _, tc := range []struct {
		name    string
		volumes []v1.PersistentVolume
		edit    func(*appsv1.StatefulSet)
		safe    bool
	}{
		{name: "none"},
		{name: "other directory", volumes: []v1.PersistentVolume{{MountPaths: []string{"/data/fe/met", "/data/fe/meta/image"}}}},
		{name: "metadata", volumes: []v1.PersistentVolume{{MountPaths: []string{"/data/fe/meta"}}}, safe: true},
		{name: "parent directory", volumes: []v1.PersistentVolume{{MountPaths: []string{"/data/"}}}, safe: true},
		{name: "every directory", volumes: []v1.PersistentVolume{{}}, safe: true},
		{name: "volumes of an earlier release", volumes: []v1.PersistentVolume{{}}, edit: func(live *appsv1.StatefulSet) {
			resource.RecordTemplate(live, live, live)
			resource.MarkDefaultVolumes(live, true)
		}},
	} {
		for _, replicas := range []int32{1, 3} {
			f := newRollout(t, 3, 1)
			spec := &f.ddc.Spec.FeSpec
			spec.PersistentVolume, spec.PersistentVolumes, spec.Replicas, spec.ElectionNumber = nil, tc.volumes, &replicas, nil
			spec.ContainerSecurityContext = root
			f.must(f.api.Delete(context.Background(), f.live()))
			if tc.edit != nil {
				live := f.c.NewStatefulset(f.ddc, nil)
				tc.edit(live)
				f.must(f.api.Create(context.Background(), live))
			}
			sts, err := f.c.RenderStatefulSet(context.Background(), f.ddc, conf)
			f.must(err)
			want := appsv1.OnDeleteStatefulSetStrategyType
			if tc.safe && replicas == 1 {
				want = appsv1.RollingUpdateStatefulSetStrategyType
			}
			if got := sts.Spec.UpdateStrategy.Type; got != want {
				t.Errorf("volume for %s, %d FEs: %s, want %s", tc.name, replicas, got, want)
			}
		}
	}
}

func TestSamplesPersistTheMetadata(t *testing.T) {
	files, err := filepath.Glob("../../../../../doc/examples/disaggregated/cluster/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no samples: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, document := range strings.Split(string(data), "\n---") {
			var sample struct {
				Kind string `json:"kind"`
				Spec struct {
					FeSpec v1.FeSpec `json:"feSpec"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal([]byte(document), &sample); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if sample.Kind != "DorisDisaggregatedCluster" {
				continue
			}
			found = true
			ddc, dfc := &v1.DorisDisaggregatedCluster{}, &DisaggregatedFEController{}
			ddc.Spec.FeSpec = sample.Spec.FeSpec
			if !sc.PersistentMetadata(dfc.NewStatefulset(ddc, nil), dfc.GetFEMetaPath(nil)) {
				t.Errorf("%s has no volume for the FE metadata", filepath.Base(file))
			}
		}
		if !found {
			t.Errorf("%s has no cluster", filepath.Base(file))
		}
	}
}
