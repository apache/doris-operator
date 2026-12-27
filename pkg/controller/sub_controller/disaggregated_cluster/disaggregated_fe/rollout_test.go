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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const revisionLabel = appsv1.ControllerRevisionHashLabelKey

type rolloutTest struct {
	*testing.T
	ddc     *v1.DorisDisaggregatedCluster
	c       *DisaggregatedFEController
	desired *appsv1.StatefulSet
	rows    []*mysql.Frontend
	pods    []*corev1.Pod
	deleted []types.UID
	sqlErr  error
	queries int
	api     client.WithWatch
}

func newRollout(t *testing.T, replicas, master int) *rolloutTest {
	f := &rolloutTest{T: t}
	f.ddc = &v1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "db", UID: "ddc"},
		Spec: v1.DorisDisaggregatedClusterSpec{FeSpec: v1.FeSpec{
			ElectionNumber: ptr.To(int32(3)), CommonSpec: v1.CommonSpec{
				Replicas: ptr.To(int32(replicas)), Image: "fe:new", PersistentVolume: &v1.PersistentVolume{LogNotStore: true},
			},
		}}}
	f.c = &DisaggregatedFEController{}
	sts := f.c.NewStatefulset(f.ddc, nil)
	f.desired = sts.DeepCopy()
	sts.UID = "sts"
	sts.Generation = 2
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdateRevision: "new", CurrentRevision: "old"}
	objects := []client.Object{sts}
	for i := 0; i < replicas; i++ {
		name := fmt.Sprintf("%s-%d", sts.Name, i)
		labels := f.c.newFEPodsSelector(f.ddc.Name)
		labels[revisionLabel] = "old"
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: sts.Namespace, Name: name, UID: types.UID(name + "-old"), Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: *sts.Spec.Template.Spec.DeepCopy(),
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: fmt.Sprintf("10.0.0.%d", i+1),
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "fe", Ready: true}}},
		}
		f.pods = append(f.pods, p)
		objects = append(objects, p)
		row := &mysql.Frontend{Host: name + "." + sts.Spec.ServiceName + ".ns.svc.cluster.local", EditLogPort: 9010, Role: mysql.FE_FOLLOWER_ROLE,
			ClusterId: "123", Join: true, Alive: true, LastStartTime: ptr.To("2026-10-01 10:00:00"), ReplayedJournalId: "100"}
		if i >= 3 {
			row.Role = mysql.FE_OBSERVE_ROLE
		}
		f.rows = append(f.rows, row)
	}
	f.elect(master)
	f.api = fake.NewClientBuilder().WithObjects(objects...).Build()
	cl := interceptor.NewClient(f.api, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := (&client.DeleteOptions{}).ApplyOptions(opts)
			if o.Preconditions == nil || ptr.Deref(o.Preconditions.UID, "") != obj.GetUID() || ptr.Deref(o.Preconditions.ResourceVersion, "") != obj.GetResourceVersion() || o.GracePeriodSeconds != nil {
				t.Fatalf("unsafe delete for %s: %+v", obj.GetName(), o)
			}
			f.deleted = append(f.deleted, obj.GetUID())
			return c.Delete(ctx, obj, opts...)
		},
	})
	f.c.DisaggregatedSubDefaultController = sc.DisaggregatedSubDefaultController{K8sclient: cl, K8srecorder: record.NewFakeRecorder(50)}
	f.c.showFrontends = func(context.Context, *v1.DorisDisaggregatedCluster) ([]*mysql.Frontend, error) {
		f.queries++
		return f.rows, f.sqlErr
	}
	return f
}

func (f *rolloutTest) elect(master int) {
	for i, row := range f.rows {
		row.IsMaster = i == master
		row.CurrentConnected = "No"
		if row.IsMaster {
			row.CurrentConnected = "Yes"
		}
	}
}

func (f *rolloutTest) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *rolloutTest) live() *appsv1.StatefulSet {
	s := &appsv1.StatefulSet{}
	f.must(f.c.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(f.desired), s))
	return s
}

func (f *rolloutTest) action() *feAction {
	raw := f.live().Annotations[feActionKey]
	if raw == "" {
		return nil
	}
	var a feAction
	f.must(json.Unmarshal([]byte(raw), &a))
	return &a
}

func (f *rolloutTest) step(wantDeletes int) {
	f.Helper()
	_, err := f.c.reconcileStatefulset(context.Background(), f.desired.DeepCopy(), f.ddc)
	if _, held := condition.From(err); err != nil && !held {
		f.Fatal(err)
	}
	if len(f.deleted) != wantDeletes {
		f.Fatalf("deletes=%v, want %d, result=%v", f.deleted, wantDeletes, err)
	}
}

func (f *rolloutTest) replace(i int, revision string, ready bool) *corev1.Pod {
	p := f.pods[i].DeepCopy()
	p.UID += "-new"
	p.ResourceVersion = ""
	p.Labels[revisionLabel] = revision
	if ready {
		p.Status.Conditions[0].Status = corev1.ConditionTrue
		p.Status.ContainerStatuses[0].Ready = true
		p.Status.ContainerStatuses[0].State.Waiting = nil
	} else {
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		p.Status.ContainerStatuses[0].Ready = false
		p.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}
	}
	f.must(f.c.K8sclient.Create(context.Background(), p))
	f.pods[i] = p
	return p
}

func TestMasterLast(t *testing.T) {
	for master, order := range [][]int{{4, 3, 2, 1, 0}, {4, 3, 2, 0, 1}, {4, 3, 1, 0, 2}} {
		f := newRollout(t, 5, master)
		for step, i := range order {
			g, err := frontendGroup(f.pods, f.rows, f.desired.Spec.ServiceName, 3)
			f.must(err)
			if next := g.next("new"); next == nil || next.pod.Name != f.pods[i].Name {
				t.Fatalf("master %d step %d, expected %d, got %+v", master, step, i, next)
			}
			f.pods[i].Labels[revisionLabel] = "new"
		}
		g, err := frontendGroup(f.pods, f.rows, f.desired.Spec.ServiceName, 3)
		f.must(err)
		if g.next("new") != nil {
			t.Fatal("no outdated Pods")
		}
		f.pods[(master+1)%3].Labels[revisionLabel] = "old"
		if g.next("new").row.IsMaster {
			t.Fatal("master already updated")
		}
	}
}

func TestRequireMasterSnapshot(t *testing.T) {
	for name, change := range map[string]func(*rolloutTest){
		"no master":        func(f *rolloutTest) { f.elect(-1) },
		"two masters":      func(f *rolloutTest) { f.rows[0].IsMaster = true },
		"observer master":  func(f *rolloutTest) { f.elect(3) },
		"wrong connection": func(f *rolloutTest) { f.rows[1].CurrentConnected = "No" },
		"wrong namespace":  func(f *rolloutTest) { f.rows[1].Host = "db-fe-1.db-fe-internal.other.svc.cluster.local" },
		"wrong role":       func(f *rolloutTest) { f.rows[0].Role = mysql.FE_OBSERVE_ROLE },
		"port mismatch":    func(f *rolloutTest) { f.rows[0].EditLogPort = 9020 },
		"missing voter":    func(f *rolloutTest) { f.rows = append(f.rows[:2], f.rows[3]) },
		"extra voter": func(f *rolloutTest) {
			f.rows = append(f.rows, &mysql.Frontend{Host: "outside", Role: mysql.FE_FOLLOWER_ROLE})
		},
		"duplicate row":   func(f *rolloutTest) { f.rows = append(f.rows, f.rows[0]) },
		"not joined":      func(f *rolloutTest) { f.rows[2].Join = false },
		"not alive":       func(f *rolloutTest) { f.rows[1].Alive = false },
		"missing startup": func(f *rolloutTest) { f.rows[3].LastStartTime = nil },
		"null startup":    func(f *rolloutTest) { f.rows[3].LastStartTime = ptr.To("NULL") },
		"bad journal":     func(f *rolloutTest) { f.rows[1].ReplayedJournalId = "NaN" },
		"missing journal": func(f *rolloutTest) { f.rows[2].ReplayedJournalId = "" },
		"SQL error":       func(f *rolloutTest) { f.sqlErr = errors.New("timeout") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRollout(t, 4, 1)
			change(f)
			f.step(0)
			if f.queries != 1 || f.action() != nil {
				t.Fatalf("unsafe selection %+v, queries=%d", f.action(), f.queries)
			}
		})
	}
	f := newRollout(t, 4, 1)
	for i, row := range f.rows {
		row.Host = f.pods[i].Status.PodIP
	}
	f.rows[0], f.rows[3] = f.rows[3], f.rows[0]
	f.step(0)
	if a := f.action(); a == nil || a.Pod != "db-fe-3" || a.Master != "db-fe-1" {
		t.Fatalf("IP mapping failed: %+v", a)
	}
}

func TestFERejoinBeforeNextDelete(t *testing.T) {
	f := newRollout(t, 4, 1)
	f.step(0)
	for i, ordinal := range []int{3, 2, 0, 1} {
		a := f.action()
		if a == nil || a.UID != f.pods[ordinal].UID || a.Start != feStart(f.rows[ordinal]) || a.Journal != 100 || a.Revision != "new" {
			t.Fatalf("step %d: bad baseline %+v", i, a)
		}
		if ordinal == 1 {
			// A new fence for the final handoff must include all voters.
			f.rows[0].ReplayedJournalId = "99"
			f.step(i)
			f.rows[0].ReplayedJournalId = "100"
		}
		f.step(i + 1)
		if f.deleted[i] != a.UID {
			t.Fatalf("deleted %v, expected %v", f.deleted[i], a.UID)
		}
		f.step(i + 1) // absent
		// Recreate the controller after the API has accepted the delete.
		f.c = &DisaggregatedFEController{DisaggregatedSubDefaultController: f.c.DisaggregatedSubDefaultController, showFrontends: f.c.showFrontends}
		f.replace(ordinal, "new", true)
		if ordinal == 1 {
			f.elect(2)
		}
		row := f.rows[ordinal]
		checkHeld := func() {
			t.Helper()
			f.step(i + 1)
			f.must(f.c.UpdateComponentStatus(f.ddc))
			if f.ddc.Status.FEStatus.Phase != v1.GracefulRolling || f.action() == nil || f.action().UID != a.UID {
				t.Fatalf("advanced past unconfirmed %s: %+v %s", a.Pod, f.action(), f.ddc.Status.FEStatus.Phase)
			}
		}
		checkHeld() // Ready and Alive, but the old heartbeat
		row.LastStartTime = ptr.To("2026-10-01 10:01:00")
		row.Alive = false
		checkHeld()
		row.Alive = true
		row.Join = false // Doris can list a running observer like this
		if row.Role == mysql.FE_FOLLOWER_ROLE {
			checkHeld()
			row.Join = true
		}
		row.ReplayedJournalId = "99"
		checkHeld()
		row.ReplayedJournalId = "100"
		f.sqlErr = errors.New("connection refused")
		checkHeld()
		f.sqlErr = nil
		f.rows[2].ClusterId = "other"
		if ordinal == 1 {
			checkHeld()
		}
		f.rows[2].ClusterId = "123"
		if ordinal == 1 {
			f.rows[2].ReplayedJournalId = "10500"
		} // moving master
		f.step(i + 1)
	}
	if f.action() != nil {
		t.Fatal("final rejoin did not clear the FE action")
	}
	f.must(f.c.UpdateComponentStatus(f.ddc))
	if f.ddc.Status.FEStatus.Phase != v1.Ready {
		t.Fatal(f.ddc.Status.FEStatus.Phase)
	}
}

func TestRecheckElectionBeforeDeleting(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.step(0)
	f.elect(2)
	f.step(0)
	if a := f.action(); a == nil || a.Pod != "db-fe-1" || a.Master != "db-fe-2" {
		t.Fatalf("did not reselect: %+v", a)
	}
	f.rows[0].Alive = false
	f.step(0)
	f.rows[0].Alive = true
	f.step(1)
	if f.deleted[0] != "db-fe-1-old" {
		t.Fatal(f.deleted)
	}
}

func TestRolloutRejectsDisruptions(t *testing.T) {
	for name, change := range map[string]func(*rolloutTest){
		"missing pod": func(f *rolloutTest) { f.must(f.api.Delete(context.Background(), f.pods[0])) },
		"foreign pod": func(f *rolloutTest) {
			p := f.pods[1]
			f.must(f.c.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(p), p))
			p.OwnerReferences[0].UID = "foreign"
			f.must(f.c.K8sclient.Update(context.Background(), p))
		},
		"selected UID changed": func(f *rolloutTest) {
			f.must(f.api.Delete(context.Background(), f.pods[2]))
			f.replace(2, "new", true)
		},
		"corrupt action": func(f *rolloutTest) {
			sts := f.live()
			sts.Annotations[feActionKey] = "{"
			f.must(f.c.K8sclient.Update(context.Background(), sts))
		},
		"revision drift": func(f *rolloutTest) {
			sts := f.live()
			sts.Status.UpdateRevision = "unknown"
			f.must(f.c.K8sclient.Status().Update(context.Background(), sts))
		},
		"not observed": func(f *rolloutTest) {
			sts := f.live()
			sts.Status.ObservedGeneration--
			f.must(f.c.K8sclient.Status().Update(context.Background(), sts))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRollout(t, 3, 1)
			f.step(0)
			change(f)
			f.step(0)
			f.step(0)
			if f.live().Annotations[feActionKey] == "" {
				t.Fatal("lost rollout state")
			}
		})
	}
}

func TestPriorityCorrectionForMissingFE(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.ddc.Spec.FeSpec.PriorityClassName = "deleted"
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	live := f.live()
	live.Spec = *f.desired.Spec.DeepCopy()
	f.must(f.api.Update(context.Background(), live))
	f.step(0)
	f.step(1)
	selected := f.action()
	// No Pod exists to carry ImagePullBackOff or another startup error.
	// A simultaneous image change must wait for the missing ordinal to rejoin.
	f.ddc.Spec.FeSpec.PriorityClassName = ""
	f.ddc.Spec.FeSpec.Image = "fe:queued"
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	f.step(1)
	live = f.live()
	if live.Spec.Template.Spec.PriorityClassName != "" || live.Spec.Template.Spec.Containers[0].Image != "fe:new" {
		t.Fatal("expected a priority-only correction")
	}
	a := f.action()
	if a == nil || a.UID != selected.UID || a.Journal != selected.Journal || a.ClusterID != selected.ClusterID {
		t.Fatal("lost rejoin baseline")
	}
	live.Status.UpdateRevision = "corrected"
	f.must(f.api.Status().Update(context.Background(), live))
	f.step(1)
	f.replace(2, "corrected", true)
	f.step(1)
	if a := f.action(); a == nil || a.Pod != selected.Pod {
		t.Fatal("advanced without SQL rejoin")
	}
	f.rows[2].LastStartTime = ptr.To("2026-10-01 10:01:00")
	f.step(1)
	if a := f.action(); a == nil || a.Pod == selected.Pod {
		t.Fatal("replacement did not rejoin")
	}
}

func TestPendingSpecAndFailedImageRollback(t *testing.T) {
	f := newRollout(t, 4, 1)
	f.step(0)
	f.ddc.Spec.FeSpec.Replicas = ptr.To(int32(3))
	f.ddc.Spec.FeSpec.Image = "fe:corrected"
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	f.step(1)
	sts := f.live()
	if *sts.Spec.Replicas != 4 || sts.Spec.Template.Spec.Containers[0].Image != "fe:new" {
		t.Fatal("applied queued scale or image during rollout")
	}
	bad := f.replace(3, "new", false)
	f.step(1)
	sts = f.live()
	if *sts.Spec.Replicas != 4 || sts.Spec.Template.Spec.Containers[0].Image != "fe:corrected" || f.action().RetryUID != bad.UID {
		t.Fatal("failed image was not corrected in place")
	}
	sts.Status.UpdateRevision = "corrected"
	f.must(f.c.K8sclient.Status().Update(context.Background(), sts))
	f.step(2)
	if f.deleted[1] != bad.UID {
		t.Fatal("did not retry the broken ordinal")
	}
	f.replace(3, "corrected", true)
	f.step(2)
	f.rows[3].LastStartTime = ptr.To("2026-10-01 10:01:00")
	f.step(2)
	if a := f.action(); a == nil || a.Pod != "db-fe-2" || a.Revision != "corrected" {
		t.Fatal(a)
	}
}

func TestFEStorageAndTopology(t *testing.T) {
	f := newRollout(t, 3, 1)
	conf := map[string]interface{}{sc.FEMetaPathKey: "/custom/meta"}
	f.ddc.Spec.FeSpec.PersistentVolume = nil
	for name, volumes := range map[string][]v1.PersistentVolume{
		"emptyDir":  nil,
		"unrelated": {{MountPaths: []string{"/other"}}},
		"custom":    {{MountPaths: []string{"/custom/meta"}}},
	} {
		f.ddc.Spec.FeSpec.PersistentVolumes = volumes
		sts := f.c.NewStatefulset(f.ddc, conf)
		_, err := rolloutTopology(sts, "/custom/meta")
		if (err == nil) != (name == "custom") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	f.ddc.Spec.FeSpec.PersistentVolume = &v1.PersistentVolume{}
	f.ddc.Spec.FeSpec.ElectionNumber = ptr.To(int32(2))
	if _, err := rolloutTopology(f.c.NewStatefulset(f.ddc, conf), "/custom/meta"); err == nil {
		t.Fatal("two voters would lose quorum")
	}
	f.ddc.Spec.FeSpec.Replicas = ptr.To(int32(1))
	f.ddc.Spec.FeSpec.ElectionNumber = nil
	if f.c.NewStatefulset(f.ddc, nil).Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		t.Fatal("single FE should not require SQL to restart")
	}
}

func TestFEAdoptStrategyAndObserveTemplate(t *testing.T) {
	f := newRollout(t, 3, 1)
	sts := f.live()
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{}}
	f.must(f.c.K8sclient.Update(context.Background(), sts))
	sts = f.live()
	sts.Status.UpdateRevision = "old"
	sts.Status.UpdatedReplicas = 3
	f.must(f.c.K8sclient.Status().Update(context.Background(), sts))
	f.step(0)
	sts = f.live()
	if sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType || sts.Spec.UpdateStrategy.RollingUpdate != nil {
		t.Fatal(sts.Spec.UpdateStrategy)
	}
	f.step(0)
	if f.queries != 0 || f.action() != nil {
		t.Fatal("strategy adoption alone started a rollout")
	}
	f.desired.Spec.Template.Spec.Containers[0].Image = "fe:v2"
	f.step(0)
	sts = f.live()
	if sts.Spec.Template.Spec.Containers[0].Image != "fe:v2" || sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		t.Fatal("template not applied with OnDelete")
	}
	sts.Status.ObservedGeneration--
	f.must(f.c.K8sclient.Status().Update(context.Background(), sts))
	f.step(0)
	f.must(f.c.UpdateComponentStatus(f.ddc))
	if f.ddc.Status.FEStatus.Phase == v1.Ready || f.queries != 0 {
		t.Fatal("acted on the old revision")
	}
}

func TestInitImageFailure(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.step(0)
	f.step(1)
	bad := f.replace(2, "new", false)
	bad.Status.Phase = corev1.PodPending
	bad.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "check-volume-permissions", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	bad.Status.ContainerStatuses[0].State.Waiting.Reason = "PodInitializing"
	f.must(f.api.Status().Update(context.Background(), bad))
	f.step(1)
	if f.action().RetryUID != "" {
		t.Fatal("retried without a corrected template")
	}
	f.desired.Spec.Template.Spec.Containers[0].Image = "fe:previous"
	f.step(1)
	if f.action().RetryUID != bad.UID {
		t.Fatal("stuck on init container image pull failure")
	}
	bad.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	if failedReplacement(bad) {
		t.Fatal("must not retry a running FE")
	}
}

func TestFEConcurrentDisruptionDuringSQL(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.step(0)
	f.c.showFrontends = func(context.Context, *v1.DorisDisaggregatedCluster) ([]*mysql.Frontend, error) {
		// An unrelated disruption occurs while the SQL request is in flight.
		f.must(f.api.Delete(context.Background(), f.pods[0]))
		f.replace(0, "new", true)
		return f.rows, nil
	}
	f.step(0)
	if a := f.action(); a == nil || a.Pod != "db-fe-2" {
		t.Fatalf("lost the original selection: %+v", a)
	}
}

func TestRevertBlockedFETemplate(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.ddc.Spec.FeSpec.PersistentVolume = nil
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	sts := f.live()
	sts.Spec = f.desired.DeepCopy().Spec
	f.must(f.api.Update(context.Background(), sts))
	_, err := f.c.reconcileStatefulset(context.Background(), f.desired.DeepCopy(), f.ddc)
	if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonFERolloutBlocked {
		t.Fatalf("emptyDir preflight returned %v", err)
	}
	f.desired.Spec.Template.Spec.Containers[0].Image = "fe:old"
	f.step(0)
	if f.live().Spec.Template.Spec.Containers[0].Image != "fe:old" || f.queries != 0 || f.action() != nil {
		t.Fatal("revert did not resolve storage preflight")
	}
}

func TestFEGraceOverrideWarning(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.ddc.Annotations = map[string]string{"doris.apache.org/runtime-config-policy": "disabled"}
	f.ddc.Spec.FeSpec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64), RunAsGroup: new(int64)}
	f.ddc.Spec.FeSpec.ConfigMaps = []v1.ConfigMap{{Name: "fe-conf"}}
	endpoints := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: f.ddc.GetMSServiceName()},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "127.0.0.1"}}}}}
	conf := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "fe-conf"}, Data: map[string]string{"fe.conf": "grace_shutdown_wait_seconds = 60\n"}}
	f.must(f.api.Create(context.Background(), endpoints))
	f.must(f.api.Create(context.Background(), conf))
	f.must(f.api.Delete(context.Background(), f.live()))
	f.must(f.c.Sync(context.Background(), f.ddc, nil))
	if grace := ptr.Deref(f.live().Spec.Template.Spec.TerminationGracePeriodSeconds, 0); grace != 60 {
		t.Fatalf("grace override was changed to %d", grace)
	}
	events := f.c.K8srecorder.(*record.FakeRecorder).Events
	for len(events) > 0 {
		if strings.Contains(<-events, "Warning ShortFEGracePeriod") {
			return
		}
	}
	t.Fatal("no warning for a short FE shutdown window")
}

func TestSingleVoterWithObservers(t *testing.T) {
	f := newRollout(t, 3, 0)
	f.ddc.Spec.FeSpec.ElectionNumber = nil
	f.desired = f.c.NewStatefulset(f.ddc, nil)
	sts := f.live()
	sts.Spec = f.desired.DeepCopy().Spec
	f.must(f.api.Update(context.Background(), sts))
	f.rows[1].Role = mysql.FE_OBSERVE_ROLE
	f.rows[2].Role = mysql.FE_OBSERVE_ROLE
	f.step(0)
	for count, ordinal := range []int{2, 1, 0} {
		if a := f.action(); a == nil || a.Pod != f.pods[ordinal].Name {
			t.Fatalf("unexpected selection: %+v", a)
		}
		f.step(count + 1)
		f.replace(ordinal, "new", true)
		f.rows[ordinal].LastStartTime = ptr.To("2026-10-01 11:00:00")
		f.step(count + 1)
	}
	if f.action() != nil {
		t.Fatal("did not complete after sole voter recovered")
	}
}

func TestRestoreOnDeleteWhileRolling(t *testing.T) {
	f := newRollout(t, 3, 1)
	f.step(0)
	sts := f.live()
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{}}
	f.must(f.api.Update(context.Background(), sts))
	f.step(0)
	if got := f.live().Spec.UpdateStrategy; got.Type != appsv1.OnDeleteStatefulSetStrategyType || got.RollingUpdate != nil {
		t.Fatal(got)
	}
	if a := f.action(); a == nil || a.UID != f.pods[2].UID {
		t.Fatalf("lost selected Pod %+v", a)
	}
}

func TestRolloutPreservesLoginFailure(t *testing.T) {
	for _, tc := range []struct {
		cause  error
		reason string
		wait   bool
	}{
		{condition.Block(condition.ReasonManagementLoginFailed, errors.New("login rejected (1045)")), condition.ReasonManagementLoginFailed, false},
		{errors.New("timeout"), condition.ReasonWaitFERollout, true},
	} {
		f := newRollout(t, 3, 1)
		f.sqlErr = tc.cause
		_, err := f.c.reconcileStatefulset(context.Background(), f.desired.DeepCopy(), f.ddc)
		held, ok := condition.From(err)
		if !ok || held.Reason != tc.reason || held.Waiting != tc.wait || len(f.deleted) > 0 || f.queries != 1 {
			t.Fatalf("unexpected rollout result %v, deletions %v", err, f.deleted)
		}
	}
}

// An administrator can halt a rollout with OnDelete before the upgrade of the
// Operator. Nobody asked for its remaining Pods to be replaced since.
func TestHaltedRolloutWaitsForTheNextChange(t *testing.T) {
	f := newRollout(t, 3, 1)
	setStatus := func(revision string) {
		t.Helper()
		sts := f.live()
		sts.Generation++
		f.must(f.api.Update(context.Background(), sts))
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, UpdateRevision: revision, CurrentRevision: "old"}
		f.must(f.api.Status().Update(context.Background(), sts))
	}
	setStatus("halted")
	for i := 0; i < 3; i++ {
		f.ddc.Status.FEStatus.Phase = v1.Ready
		f.step(0)
		f.must(f.c.UpdateComponentStatus(f.ddc))
		if phase := f.ddc.Status.FEStatus.Phase; phase != v1.Reconciling || f.action() != nil || f.queries != 0 {
			t.Fatalf("the halted rollout went on: phase %s, action %+v, %d queries", phase, f.action(), f.queries)
		}
	}

	f.desired.Spec.Template.Spec.Containers[0].Image = "fe:next"
	f.step(0)
	if image := f.live().Spec.Template.Spec.Containers[0].Image; image != "fe:next" {
		t.Fatalf("the next change left the template at %s", image)
	}
	setStatus("next")
	f.step(0)
	f.must(f.c.UpdateComponentStatus(f.ddc))
	if f.action() == nil || f.ddc.Status.FEStatus.Phase != v1.GracefulRolling {
		t.Fatalf("the next change did not start a rollout: phase %s", f.ddc.Status.FEStatus.Phase)
	}
	f.step(1)
}
