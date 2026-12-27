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

package runtimeuser

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// component is a BE with its StatefulSet, Pods and claims.
type component struct {
	*testing.T
	client.Client
	owner  *dorisv1.DorisCluster
	policy *dorisv1.VolumePermissionMigration
	// spec is the StatefulSet as the controller renders it.
	spec, live *appsv1.StatefulSet
	revisions  int
	created    int
}

var created = metav1.NewTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

// newComponent creates a cluster whose BE image runs as user.
func newComponent(t *testing.T, user int64, replicas int32) *component {
	t.Helper()
	owner, st, c := fixture(t, user)
	owner.CreationTimestamp = created
	st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "doris-be"}}
	st.Spec.Replicas = ptr.To(replicas)
	st.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, dorisv1.GroupVersion.WithKind("DorisCluster"))}
	w := &component{T: t, Client: c, owner: owner, spec: st}
	w.image("be:1", user)
	return w
}

func (w *component) must(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

func (w *component) image(image string, user int64) {
	main := &w.spec.Spec.Template.Spec.Containers[0]
	main.Image, main.SecurityContext = image, &corev1.SecurityContext{RunAsUser: ptr.To(user), RunAsGroup: ptr.To(user)}
}

// reconcile prepares and applies the StatefulSet. It returns the error of the
// preparation, after which the live StatefulSet stays as it is.
func (w *component) reconcile() error {
	w.Helper()
	ctx := context.Background()
	next := w.spec.DeepCopy()
	if err := PrepareBackend(ctx, w, w.owner, next, BackendPolicy{}, w.policy); err != nil {
		return err
	}
	if w.live == nil {
		next.UID, next.CreationTimestamp = "live", created
	} else {
		annotations := maps.Clone(w.live.Spec.Template.Annotations)
		maps.Copy(annotations, next.Spec.Template.Annotations)
		next.Spec.Template.Annotations = annotations
		next.UID, next.CreationTimestamp, next.ResourceVersion, next.Status = w.live.UID, created, w.live.ResourceVersion, w.live.Status
	}
	if w.live == nil || !equality.Semantic.DeepEqual(w.live.Spec.Template, next.Spec.Template) {
		w.revisions++
	}
	next.Status.UpdateRevision = fmt.Sprint("revision-", w.revisions)
	if w.live == nil {
		w.must(w.Create(ctx, next))
	} else {
		w.must(w.Update(ctx, next))
		next.Status.UpdateRevision = fmt.Sprint("revision-", w.revisions)
		w.must(w.Status().Update(ctx, next))
	}
	w.live = next
	return nil
}

func (w *component) scale(replicas int32) { w.spec.Spec.Replicas = ptr.To(replicas) }

func (w *component) pod(ordinal int) *corev1.Pod {
	w.Helper()
	var pod corev1.Pod
	if err := w.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: fmt.Sprint("doris-be-", ordinal)}, &pod); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		w.Fatal(err)
	}
	return &pod
}

func (w *component) claim(ordinal int) *corev1.PersistentVolumeClaim {
	w.Helper()
	var pvc corev1.PersistentVolumeClaim
	if err := w.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: fmt.Sprint("data-doris-be-", ordinal)}, &pvc); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		w.Fatal(err)
	}
	return &pvc
}

// replaceClaim gives a Pod of the live template a new claim.
func (w *component) replaceClaim(ordinal int) {
	w.Helper()
	w.stop(ordinal)
	pvc := w.claim(ordinal)
	pvc.Finalizers = nil
	w.must(w.Update(context.Background(), pvc))
	w.must(w.Delete(context.Background(), pvc))
	w.start(ordinal)
}

func (w *component) stop(ordinal int) {
	w.Helper()
	if pod := w.pod(ordinal); pod != nil {
		w.must(w.Delete(context.Background(), pod))
	}
}

// start replaces the Pods at the ordinals with ones of the live template, and
// creates the claims that they lack, as the StatefulSet controller does.
func (w *component) start(ordinals ...int) {
	w.Helper()
	for _, ordinal := range ordinals {
		w.stop(ordinal)
		if w.claim(ordinal) == nil {
			w.created++
			w.must(w.Create(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint("data-doris-be-", ordinal), Namespace: "test",
				UID: types.UID(fmt.Sprint("claim-", w.created)), Labels: w.live.Spec.Selector.MatchLabels, CreationTimestamp: created},
				Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeName: fmt.Sprint("pv-", w.created)}}))
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint("doris-be-", ordinal), Namespace: "test", UID: types.UID(fmt.Sprint("pod-", ordinal, "-", w.revisions)),
			Labels: map[string]string{appsv1.StatefulSetRevisionLabel: w.live.Status.UpdateRevision}, Annotations: w.live.Spec.Template.Annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(w.live, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: *w.live.Spec.Template.Spec.DeepCopy()}
		pod.Spec.NodeName = "node"
		for i, volume := range pod.Spec.Volumes {
			if volume.Name == "data" {
				pod.Spec.Volumes[i].PersistentVolumeClaim.ClaimName = fmt.Sprint("data-doris-be-", ordinal)
			}
		}
		w.must(w.Create(context.Background(), pod))
		if hasInit(w.live, permissionCheckName) {
			w.check(ordinal, true)
		}
	}
}

// check sets the result of the permission check in a Pod.
func (w *component) check(ordinal int, passed bool) {
	w.Helper()
	pod := w.pod(ordinal)
	status := corev1.ContainerStatus{Name: permissionCheckName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}
	ready := corev1.ConditionTrue
	if !passed {
		status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		ready = corev1.ConditionFalse
	}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{status}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
	w.must(w.Status().Update(context.Background(), pod))
}

// kept returns a claim that an earlier cluster of the same name left.
func (w *component) kept(ordinal int) {
	w.Helper()
	w.must(w.Create(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint("data-doris-be-", ordinal), Namespace: "test",
		UID: types.UID(fmt.Sprint("kept-", ordinal)), Labels: w.spec.Spec.Selector.MatchLabels, CreationTimestamp: metav1.NewTime(created.Add(-time.Hour)),
		Annotations: map[string]string{resource.PVCCreatedForCluster: "earlier-cluster"}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeName: fmt.Sprint("kept-pv-", ordinal)}}))
}

// repairs returns the claims whose files the Pods of the live template give to
// the user of the image.
func (w *component) repairs() []string {
	w.Helper()
	cm, state := lookupProgress(w.T, w, w.owner, w.live)
	lines := strings.Split(strings.TrimSpace(cm.Data[repairPlanKey]), "\n")
	if state.Attempt == nil || !hasInit(w.live, permissionRepairName) {
		return nil
	}
	return lines[1:]
}

func (w *component) expectRepairs(what string, want ...string) {
	w.Helper()
	if got := w.repairs(); !slices.Equal(got, want) {
		w.Errorf("%s: the Pods change the owner of the files on %q, want %q", what, got, want)
	}
}

// expectCheck checks which part of the volumes the Pods of the live template
// check, and whether a migration is in progress.
func (w *component) expectCheck(what, mode string, migrating bool) {
	w.Helper()
	got := ""
	if check := findInit(&w.live.Spec.Template.Spec, permissionCheckName); check != nil {
		got = check.Command[4]
	}
	if got != mode || (oldToken(w.live) != "") != migrating {
		w.Errorf("%s: got the check %q, migrating %t, want %q, %t", what, got, oldToken(w.live) != "", mode, migrating)
	}
}

// expectChangesGoOn checks that the component can still be changed.
func (w *component) expectChangesGoOn() {
	w.Helper()
	replicas := *w.spec.Spec.Replicas
	w.image("be:last", 10001)
	w.must(w.reconcile())
	for ordinal := range int(replicas) {
		w.start(ordinal)
	}
	w.must(w.reconcile())
	w.expectCheck("after another image change", "verify", false)
	if claims := protectedClaims(w.T, w); len(claims) != 0 {
		w.Errorf("the claims %v are still protected", claims)
	}
}

// Kubernetes keeps the claims of removed Pods. When the user of the image
// changes in the meantime, their files still belong to root. The Pod that comes
// back changes that, like the other Pods did, and those are not restarted.
func TestRetainedClaimChangesItsOwnerLater(t *testing.T) {
	for _, order := range []string{"finished", "Pod still starting"} {
		t.Run(order, func(t *testing.T) {
			w := newComponent(t, 0, 3)
			w.must(w.reconcile())
			w.start(0, 1, 2)
			w.scale(2)
			w.must(w.reconcile())
			w.stop(2)

			w.image("be:2", 10001)
			w.must(w.reconcile())
			w.expectRepairs("user changed", "0 data claim-1", "1 data claim-2")
			w.start(0)
			if order == "finished" {
				w.start(1)
			}
			w.must(w.reconcile())

			w.scale(3)
			w.must(w.reconcile())
			if w.revisions != 2 {
				t.Errorf("adding a Pod restarts the others: got %d revisions", w.revisions)
			}
			want := []string{"2 data claim-3"}
			if order != "finished" {
				want = []string{"1 data claim-2", "2 data claim-3"}
			}
			w.expectRepairs("third Pod back", want...)
			if claims := protectedClaims(t, w); !slices.Contains(claims, "data-doris-be-2") {
				t.Errorf("a new claim can take the name of the one that is repaired: protected are %v", claims)
			}

			// The number of Pods can still change.
			for _, replicas := range []int32{2, 3} {
				w.scale(replicas)
				w.must(w.reconcile())
			}
			w.start(1, 2)
			w.must(w.reconcile())
			w.expectRepairs("third Pod ready")
			w.expectChangesGoOn()
		})
	}
}

// A claim that is older than the cluster, or that someone else created, can hold
// anything. The Operator does not change it, and the Pod checks every file.
func TestClaimOfUnknownOriginKeepsItsOwner(t *testing.T) {
	for name, edit := range map[string]func(*corev1.PersistentVolumeClaim){
		"older": func(pvc *corev1.PersistentVolumeClaim) {
			pvc.CreationTimestamp = metav1.NewTime(created.Add(-time.Hour))
		},
		"without labels": func(pvc *corev1.PersistentVolumeClaim) { pvc.Labels = nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := newComponent(t, 0, 1)
			w.must(w.reconcile())
			w.start(0, 1)
			w.stop(1)
			pvc := w.claim(1)
			edit(pvc)
			w.must(w.Update(context.Background(), pvc))

			w.image("be:2", 10001)
			w.must(w.reconcile())
			w.start(0)
			w.scale(2)
			w.must(w.reconcile())
			w.expectRepairs("second Pod back")
			w.expectCheck("second Pod back", "verify-deep", true)

			w.start(1)
			w.check(1, false)
			w.must(w.reconcile())
			status, err := ReadMigrationStatus(context.Background(), w, w.owner, "doris-be")
			if err != nil || status == nil || len(status.Waiting) != 1 || !strings.Contains(status.Waiting[0], "Pod doris-be-1 init container check-volume-permissions is waiting (CrashLoopBackOff): 10001:10001 cannot use some files on the PVCs") {
				t.Errorf("got the status %+v, %v", status, err)
			}
			w.check(1, true)
			w.must(w.reconcile())
			w.expectChangesGoOn()
		})
	}
}

// One change can have a new user and another number of Pods.
func TestUserAndReplicasInOneChange(t *testing.T) {
	for _, replicas := range []int32{1, 3} {
		t.Run(fmt.Sprint(replicas), func(t *testing.T) {
			w := newComponent(t, 0, 2)
			w.must(w.reconcile())
			w.start(0, 1)
			w.image("be:2", 10001)
			w.scale(replicas)
			w.must(w.reconcile())
			for ordinal := range int(replicas) {
				w.start(ordinal)
			}
			w.must(w.reconcile())
			w.expectRepairs("Pods ready")
			w.expectChangesGoOn()
		})
	}
}

// A migration can be in the record before the StatefulSet has it, for example
// while a compute group decommissions BEs. The cluster can change in between.
func TestChangeBeforeTheMigrationStarts(t *testing.T) {
	both := []string{"0 data claim-1", "1 data claim-2"}
	for name, tc := range map[string]struct {
		change  func(*component)
		repairs []string
	}{
		"nothing":        {func(*component) {}, both},
		"replicas":       {func(w *component) { w.scale(3) }, both},
		"Pod replaced":   {func(w *component) { w.start(1) }, both},
		"image":          {func(w *component) { w.image("be:3", 10001) }, both},
		"image and Pod":  {func(w *component) { w.image("be:3", 10001); w.start(1) }, both},
		"claim replaced": {func(w *component) { w.replaceClaim(1) }, []string{"0 data claim-1", "1 data claim-3"}},
		"image back": {func(w *component) {
			w.start(1)
			w.image("be:1", 0)
			w.must(w.reconcile())
			w.expectCheck("image back", "", false)
			if claims := protectedClaims(w.T, w); len(claims) != 0 {
				w.Errorf("the claims %v are still protected", claims)
			}
			w.image("be:2", 10001)
		}, both},
	} {
		t.Run(name, func(t *testing.T) {
			w := newComponent(t, 0, 2)
			w.must(w.reconcile())
			w.start(0, 1)
			w.image("be:2", 10001)
			var ids []string
			for range 2 {
				w.must(PrepareBackend(context.Background(), w, w.owner, w.spec.DeepCopy(), BackendPolicy{}, nil))
				_, state := lookupProgress(t, w, w.owner, w.live)
				ids = append(ids, state.Attempt.ID)
			}
			if ids[0] != ids[1] {
				t.Errorf("the migration changes while it waits: %v", ids)
			}
			tc.change(w)
			w.must(w.reconcile())
			w.expectRepairs("migration started", tc.repairs...)
			for ordinal := range int(*w.spec.Spec.Replicas) {
				w.start(ordinal)
			}
			w.must(w.reconcile())
			w.expectChangesGoOn()
		})
	}
}

// The user takes the change back and makes it again, before the StatefulSet gets
// the old template back.
func TestMigrationCanceledAndStartedAgain(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprint("Pod replaced=", replaced), func(t *testing.T) {
			w := newComponent(t, 0, 2)
			w.must(w.reconcile())
			w.start(0, 1)
			w.image("be:2", 10001)
			w.must(w.reconcile())
			back := func() error {
				w.image("be:1", 0)
				return PrepareBackend(context.Background(), w, w.owner, w.spec.DeepCopy(), BackendPolicy{}, nil)
			}
			w.must(back())
			if replaced {
				// The repair in the new Pod finds no plan, and changes nothing.
				w.start(1)
				pod := w.pod(1)
				pod.Status = corev1.PodStatus{}
				w.must(w.Status().Update(context.Background(), pod))
				w.must(back())
			}
			w.image("be:2", 10001)
			w.must(w.reconcile())
			w.expectRepairs("started again", "0 data claim-1", "1 data claim-2")
			w.start(0, 1)
			w.must(w.reconcile())
			w.expectChangesGoOn()
		})
	}
}

// A cluster that is created again on its claims has no record of their files, and
// neither has a new release. Its Pods check every file, and use what they can.
func TestRecreatedClusterChecksEveryFile(t *testing.T) {
	w := newComponent(t, 10001, 2)
	for ordinal := range 3 {
		w.kept(ordinal)
	}
	w.must(w.reconcile())
	w.expectCheck("created again", "verify-deep", false)
	if sc := w.live.Spec.Template.Spec.SecurityContext; sc == nil || ptr.Deref(sc.FSGroup, 0) != 10001 {
		t.Errorf("Kubernetes does not give the volumes to the user: %+v", sc)
	}
	if hasInit(w.live, permissionRepairName) {
		t.Error("the Operator changes the owner of files of unknown origin")
	}

	// The check does not change while Pods start, or are added.
	w.start(0)
	w.must(w.reconcile())
	w.start(1)
	w.check(1, false)
	w.must(w.reconcile())
	w.scale(3)
	w.must(w.reconcile())
	w.start(2)
	w.must(w.reconcile())
	if w.revisions != 1 {
		t.Errorf("the template changed: got %d revisions", w.revisions)
	}
	w.expectCheck("Pod added", "verify-deep", false)

	// The files on the second volume are still unknown.
	w.image("be:2", 10001)
	w.must(w.reconcile())
	w.expectCheck("another image", "verify-deep", false)
	w.start(0, 1, 2)
	w.must(w.reconcile())
	w.expectChangesGoOn()
}

// A cluster that ran as root is created again with an image of another user. No
// Pod could use the volumes, so the root image can come back.
func TestRootImageReturnsBeforeAPodUsedTheVolumes(t *testing.T) {
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprint("used=", used), func(t *testing.T) {
			w := newComponent(t, 10001, 2)
			w.kept(0)
			w.kept(1)
			w.must(w.reconcile())
			w.start(0, 1)
			w.check(0, false)
			w.check(1, used)
			w.must(w.reconcile())
			w.image("be:0", 0)
			err := w.reconcile()
			if !used {
				w.must(err)
				w.expectCheck("root image", "", false)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "UID/GID change from {10001 10001} to {0 0} requires an explicit storage migration using VerifyOnly") {
				t.Errorf("got %v", err)
			}
		})
	}
}

// Without a migration, Pods with an image that never ran as root come and go. A
// claim of an earlier release has no record.
func TestNonRootComponentScalesWithoutAMigration(t *testing.T) {
	for _, mode := range []string{migrationAuto, migrationVerifyOnly} {
		t.Run(mode, func(t *testing.T) {
			w := newComponent(t, 10001, 2)
			w.policy = &dorisv1.VolumePermissionMigration{Mode: &mode}
			w.must(w.reconcile())
			w.start(0, 1)
			w.must(w.reconcile())
			w.kept(2)
			w.scale(3)
			w.must(w.reconcile())
			w.start(2)
			w.must(w.reconcile())
			w.expectCheck("Pod added", "verify", false)
			if w.revisions != 1 {
				t.Errorf("adding a Pod restarts the others: got %d revisions", w.revisions)
			}
			w.policy = nil
			w.expectChangesGoOn()
		})
	}
}

// A user can replace a volume while the migration runs, for example because its
// disk failed.
func TestClaimDeletedDuringTheMigration(t *testing.T) {
	ctx := context.Background()
	for _, during := range []string{"nothing else", "pending Pod", "another image"} {
		t.Run(during, func(t *testing.T) {
			w := newComponent(t, 0, 2)
			w.must(w.reconcile())
			w.start(0, 1)
			w.image("be:2", 10001)
			w.must(w.reconcile())
			w.start(1)
			w.must(w.reconcile())

			// The running Pod keeps the claim.
			w.must(w.Delete(ctx, w.claim(0)))
			err := w.reconcile()
			if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonPVCDeleted || held.Waiting ||
				!strings.Contains(err.Error(), "only the running Pod doris-be-0 still keeps its volume") {
				t.Fatalf("got %+v", err)
			}
			w.stop(0)
			switch during {
			case "another image":
				// The new image has to wait for the migration, but the claim does not.
				w.image("be:3", 10001)
			case "pending Pod":
				// Kubernetes 1.23 creates the Pod before the claim is gone.
				w.start(0)
				pod := w.pod(0)
				w.must(w.Delete(ctx, pod))
				pod.Spec.NodeName, pod.ResourceVersion, pod.Status = "", "", corev1.PodStatus{}
				w.must(w.Create(ctx, pod))
			}
			if held, ok := condition.From(w.reconcile()); !ok || !held.Waiting || held.Error() != "waiting for deletion of PVC test/data-doris-be-0" {
				t.Fatalf("got %+v", held)
			}
			w.expectRepairs("claim deleted")
			if released, err := ReleaseMigrationProtection(ctx, w, w, w.claim(0)); err != nil || !released {
				t.Fatalf("the deleted claim is still protected: %v", err)
			}
			if w.claim(0) != nil {
				t.Fatal("the deleted claim is still there")
			}
			if during == "pending Pod" {
				w.must(w.reconcile())
			}
			w.start(0)
			w.must(w.reconcile())
			w.expectRepairs("new claim")
			w.expectChangesGoOn()
		})
	}
}

// The Operator does not replace a claim that the user made. It waits until the
// user made it again.
func TestExternalClaimDeleted(t *testing.T) {
	ctx := context.Background()
	owner, st, c := fixture(t, 10001)
	addSharedClaim(t, st)
	shared := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: st.Namespace, UID: "shared", Finalizers: []string{"kubernetes.io/pvc-protection"}}}
	check := func(want string) {
		t.Helper()
		err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil)
		if (want == "" && err != nil) || (want != "" && (err == nil || !strings.HasSuffix(err.Error(), want))) {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	for _, step := range []struct {
		do   func() error
		want string
	}{
		{func() error { return c.Create(ctx, shared) }, ""},
		{func() error { return c.Delete(ctx, shared) }, "external PVC shared is being deleted"},
		{func() error {
			if err := c.Get(ctx, client.ObjectKeyFromObject(shared), shared); err != nil {
				return err
			}
			shared.Finalizers = nil
			return c.Update(ctx, shared)
		}, "external PVC shared is missing"},
		{func() error { shared.ResourceVersion, shared.DeletionTimestamp = "", nil; return c.Create(ctx, shared) }, ""},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		check(step.want)
	}
}

// "kubectl delete --cascade=orphan" takes the owner from the record.
func TestMigrationRecordWithoutAnOwner(t *testing.T) {
	ctx := context.Background()
	for _, another := range []bool{false, true} {
		t.Run(fmt.Sprint("another owner=", another), func(t *testing.T) {
			w := newComponent(t, 0, 2)
			w.must(w.reconcile())
			w.start(0, 1)
			w.image("be:2", 10001)
			w.must(w.reconcile())
			w.start(1)
			w.must(w.reconcile())
			cm, _ := lookupProgress(t, w, w.owner, w.live)
			w.owner.UID = "new-cluster"
			w.live.OwnerReferences[0].UID, w.spec.OwnerReferences[0].UID = w.owner.UID, w.owner.UID
			w.must(w.Update(ctx, w.live))
			if !another {
				cm.OwnerReferences = nil
				w.must(w.Update(ctx, cm))
			}
			err := w.reconcile()
			if another {
				if err == nil || !strings.Contains(err.Error(), "belongs to another workload") {
					t.Fatalf("got %v", err)
				}
				return
			}
			w.must(err)
			if cm, _ = lookupProgress(t, w, w.owner, w.live); !metav1.IsControlledBy(cm, w.owner) {
				t.Errorf("the record has the owners %+v", cm.OwnerReferences)
			}
			w.expectRepairs("cluster created again", "0 data claim-1")
			w.start(0)
			w.must(w.reconcile())
			w.expectChangesGoOn()
		})
	}
}
