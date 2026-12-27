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
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func createMountedClaim(t *testing.T, c client.Client, old *appsv1.StatefulSet, volume string, ordinal int32, uid types.UID) *corev1.Pod {
	t.Helper()
	ctx := context.Background()
	claimName := resource.BuildPVCName(old.Name, fmt.Sprint(ordinal), volume)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: old.Namespace, UID: uid},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: fmt.Sprintf("%s-%d", old.Name, ordinal), Namespace: old.Namespace, UID: types.UID("pod-" + string(uid)),
		Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: old.Status.UpdateRevision},
		OwnerReferences: []metav1.OwnerReference{{Name: old.Name, UID: old.UID, Controller: ptr.To(true)}},
	}, Spec: corev1.PodSpec{NodeName: "node", Volumes: []corev1.Volume{{Name: volume, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
	}}}}}
	if err := c.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func migrationFixture(t *testing.T, replicas int32) (*dorisv1.DorisCluster, *appsv1.StatefulSet, *appsv1.StatefulSet, client.Client, []*corev1.Pod) {
	t.Helper()
	owner, desired, c := fixture(t, 10001)
	desired.Spec.Replicas = ptr.To(replicas)
	desired.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
	old := desired.DeepCopy()
	old.UID = "live-statefulset"
	old.Status.UpdateRevision = "old"
	old.Spec.Template.Spec.Containers[0].Image = "be:old"
	old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	if err := c.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	var pods []*corev1.Pod
	for ordinal := int32(0); ordinal < replicas; ordinal++ {
		pods = append(pods, createMountedClaim(t, c, old, "data", ordinal, types.UID(fmt.Sprintf("claim-%d", ordinal))))
	}
	return owner, old, desired, c, pods
}

func lookupProgress(t *testing.T, c client.Client, owner *dorisv1.DorisCluster, st *appsv1.StatefulSet) (*corev1.ConfigMap, volumeMigration) {
	t.Helper()
	cm, state, err := loadVolumeMigration(context.Background(), c, owner, st)
	if err != nil {
		t.Fatal(err)
	}
	return cm, state
}

func applyMigrationTemplate(t *testing.T, c client.Client, old, desired *appsv1.StatefulSet, revision string) {
	t.Helper()
	copy := desired.DeepCopy()
	copy.UID, copy.ResourceVersion = old.UID, old.ResourceVersion
	if err := c.Update(context.Background(), copy); err != nil {
		t.Fatal(err)
	}
	copy.Status.UpdateRevision = revision
	if err := c.Status().Update(context.Background(), copy); err != nil {
		t.Fatal(err)
	}
	*old = *copy
}

func simulateVerifiedPod(t *testing.T, c client.Client, pod *corev1.Pod, deployed *appsv1.StatefulSet) {
	t.Helper()
	ctx := context.Background()
	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod = pod.DeepCopy()
	pod.ResourceVersion = ""
	pod.UID += "-replacement"
	pod.Labels[appsv1.StatefulSetRevisionLabel] = deployed.Status.UpdateRevision
	pod.Annotations = map[string]string{migrationAnnotation: oldToken(deployed)}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: permissionCheckName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

func direction(from, to int64) *dorisv1.VolumePermissionMigration {
	return &dorisv1.VolumePermissionMigration{Mode: ptr.To(migrationVerifyOnly),
		Source: &dorisv1.VolumePermissionIdentity{UID: from, GID: from},
		Target: &dorisv1.VolumePermissionIdentity{UID: to, GID: to}}
}

func TestVolumeMigrationProgressAndRollback(t *testing.T) {
	ctx := context.Background()
	for _, outcome := range []string{"cancel", "cancel-before-admission", "complete", "reverse"} {
		t.Run(outcome, func(t *testing.T) {
			owner, old, desired, c, pods := migrationFixture(t, 2)
			original := old.DeepCopy()
			original.ResourceVersion = ""
			applied := desired.DeepCopy()
			if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if !hasInit(applied, permissionRepairName) || oldToken(applied) == "" {
				t.Fatal("expected guarded repair in the target template")
			}
			if outcome != "cancel-before-admission" {
				applyMigrationTemplate(t, c, old, applied, "target")
			}
			if outcome == "reverse" || outcome == "complete" {
				simulateVerifiedPod(t, c, pods[1], old)
				next := desired.DeepCopy()
				if err := PrepareBackend(ctx, c, owner, next, BackendPolicy{}, nil); err != nil {
					t.Fatal(err)
				}
				if oldToken(next) != oldToken(old) {
					t.Fatal("progress changed the Pod template revision")
				}
				cm, progress := lookupProgress(t, c, owner, old)
				if !strings.Contains(cm.Data[repairPlanKey], "0 data claim-0") || strings.Contains(cm.Data[repairPlanKey], "1 data claim-1") {
					t.Fatalf("wrong per-ordinal retry scope: %s", cm.Data[repairPlanKey])
				}
				r := progress.Volumes["data-doris-be-1/1/data"]
				if r.UID != "claim-1" || r.Phase != "Verified" || r.Revision != "target" {
					t.Fatalf("progress lacks the verified PVC UID and revision: %+v", r)
				}
			}
			switch outcome {
			case "cancel", "cancel-before-admission":
				for i := 0; i < 2; i++ {
					rollback := original.DeepCopy()
					if err := PrepareBackend(ctx, c, owner, rollback, BackendPolicy{}, nil); err != nil {
						t.Fatal(err)
					}
					if oldToken(rollback) != "" || hasInit(rollback, permissionRepairName) {
						t.Fatal("the untouched source template still has migration state")
					}
				}
			case "reverse":
				err := PrepareBackend(ctx, c, owner, original.DeepCopy(), BackendPolicy{}, nil)
				if err == nil || !strings.Contains(err.Error(), "finish the existing PVC migration") {
					t.Fatalf("partial migration allowed implicit rollback: %v", err)
				}
				if err := PrepareBackend(ctx, c, owner, original, BackendPolicy{}, direction(10001, 0)); err != nil {
					t.Fatal(err)
				}
				if !hasInit(original, permissionCheckName) || hasInit(original, permissionRepairName) {
					t.Fatal("rollback must verify as the root target without changing ownership")
				}
			case "complete":
				simulateVerifiedPod(t, c, pods[0], old)
				later := desired.DeepCopy()
				later.Spec.Template.Spec.Containers[0].Image = "be:next"
				if err := PrepareBackend(ctx, c, owner, later, BackendPolicy{}, nil); err != nil {
					t.Fatal(err)
				}
				if err := k8s.ApplyStatefulSet(ctx, c, later, func(n, o *appsv1.StatefulSet) bool { return resource.StatefulSetDeepEqual(n, o, false) }); err != nil {
					t.Fatal(err)
				}
				var got appsv1.StatefulSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(later), &got); err != nil {
					t.Fatal(err)
				}
				if oldToken(&got) != "" || hasInit(&got, permissionRepairName) {
					t.Fatal("completed migration left repair in the template")
				}
			}
		})
	}
}

func TestVerifyOnlyCanUseConfirmedSourceAndKeepsExplicitFSGroup(t *testing.T) {
	ctx := context.Background()
	owner, old, st, c, _ := migrationFixture(t, 1)
	old.Spec.Template.Spec.Containers[0].SecurityContext = nil
	if err := c.Update(ctx, old); err != nil {
		t.Fatal(err)
	}
	st.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(int64(42))}
	for _, bad := range []*dorisv1.VolumePermissionMigration{
		{Mode: ptr.To(migrationVerifyOnly)}, direction(0, 20000),
		{Mode: ptr.To(migrationAuto), Source: &dorisv1.VolumePermissionIdentity{}, Target: &dorisv1.VolumePermissionIdentity{}},
	} {
		if err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, bad); err == nil {
			t.Fatalf("accepted invalid or unsupported direction: %+v", bad)
		}
	}
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, direction(0, 10001)); err != nil {
		t.Fatal(err)
	}
	if hasInit(st, permissionRepairName) || !hasInit(st, permissionCheckName) ||
		ptr.Deref(st.Spec.Template.Spec.SecurityContext.FSGroup, -1) != 42 {
		t.Fatal("VerifyOnly added repair or modified an explicit fsGroup")
	}
	init := st.Spec.Template.Spec.InitContainers[0]
	if init.Command[4] != "verify-deep" || *init.SecurityContext.RunAsUser != 10001 {
		t.Fatal("VerifyOnly did not deeply check the mount as the target user")
	}
}

// inspects reports whether the Pods check every file on their claims, and give
// none of them to another user.
func inspects(st *appsv1.StatefulSet) bool {
	return inspectsClaims(st) && !hasInit(st, permissionRepairName) && oldToken(st) == ""
}

func TestRetainedClaimWithUnknownUIDIsNotRepaired(t *testing.T) {
	ctx := context.Background()
	owner, old, st, c, pods := migrationFixture(t, 1)
	if err := c.Delete(ctx, pods[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	recreated := st.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, recreated, BackendPolicy{}, nil); err != nil || !inspects(recreated) {
		t.Fatalf("retained PVC was mistaken for a fresh volume: %v %+v", err, recreated.Spec.Template.Spec.InitContainers)
	}
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, direction(0, 10001)); err != nil {
		t.Fatal(err)
	}
	if hasInit(st, permissionRepairName) || st.Spec.Template.Spec.SecurityContext.FSGroup != nil {
		t.Fatal("VerifyOnly offered an ownership-changing action on a retained PVC")
	}
}

func TestMigrationDoesNotRepairReplacementClaim(t *testing.T) {
	ctx := context.Background()
	owner, old, desired, c, _ := migrationFixture(t, 1)
	target := desired.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, target, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	applyMigrationTemplate(t, c, old, target, "target")
	var claim corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: "data-doris-be-0"}, &claim); err != nil {
		t.Fatal(err)
	}
	if !HasMigrationProtection(&claim) {
		t.Fatal("the claim can be replaced while a repair is armed")
	}
	released, err := ReleaseMigrationProtection(ctx, c, c, &claim)
	if err != nil || released {
		t.Fatalf("removed migration protection before completing the rollout: released=%v, err=%v", released, err)
	}
	// Simulate a replacement forced by a cluster administrator.
	claim.UID = "replacement-claim"
	if err := c.Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(ctx, c, owner, desired, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if cm, state := lookupProgress(t, c, owner, old); len(state.Volumes) != 0 || strings.Contains(cm.Data[repairPlanKey], "claim") {
		t.Fatalf("the migration changes a different PVC with the same name: %+v, plan %q", state.Volumes, cm.Data[repairPlanKey])
	}
}

func TestOperatorProvisionedClaimCanRetryBeforeStatefulSetCreation(t *testing.T) {
	for _, mode := range []string{migrationAuto, migrationVerifyOnly} {
		t.Run(mode, func(t *testing.T) {
			testProvisioningRetry(t, &dorisv1.VolumePermissionMigration{Mode: &mode})
		})
	}
}

func testProvisioningRetry(t *testing.T, request *dorisv1.VolumePermissionMigration) {
	t.Helper()
	ctx := context.Background()
	owner, st, c := fixture(t, 10001)
	st.Spec.VolumeClaimTemplates[0].Annotations = map[string]string{resource.PVCManagerAnnotationLegacy: "operator"}
	desired := st.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, request); err != nil {
		t.Fatal(err)
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-doris-be-0", Namespace: st.Namespace, UID: "new",
			Annotations: map[string]string{resource.PVCCreatedForCluster: string(owner.UID)}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeName: "new-pv"},
	}
	if err := c.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	retry := desired.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, retry, BackendPolicy{}, request); err != nil || inspects(retry) {
		t.Fatalf("retry does not recognize a claim created for the reserved slot: %v", err)
	}
	claim.UID = "different-claim"
	if err := c.Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	err := PrepareBackend(ctx, c, owner, desired, BackendPolicy{}, request)
	if *request.Mode == migrationAuto {
		if err != nil || !inspects(desired) {
			t.Fatalf("the Pods do not check a replaced claim: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "unverified identity") {
		t.Fatalf("missing protection for a replaced claim before startup: %v", err)
	}
}

// Runtime configuration persistence adds its store mount after identity
// preparation. The store must not make an identity migration look like a
// persistent mount change, neither when the migration starts nor while it
// is in progress.
func TestRuntimeConfigStoreMountIsNotAMountChange(t *testing.T) {
	ctx := context.Background()
	prepare := map[string]func(*dorisv1.DorisCluster, client.Client, *appsv1.StatefulSet) error{
		"backend": func(owner *dorisv1.DorisCluster, c client.Client, st *appsv1.StatefulSet) error {
			return PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil)
		},
		"component": func(owner *dorisv1.DorisCluster, c client.Client, st *appsv1.StatefulSet) error {
			return Prepare(ctx, c, nil, owner, st, nil, nil)
		},
	}
	for name, prepare := range prepare {
		t.Run(name, func(t *testing.T) {
			store := corev1.VolumeMount{Name: "data", MountPath: runtimeconfig.RuntimeDir, SubPathExpr: "runtime-config/$(POD_NAME)"}
			owner, old, desired, c, pods := migrationFixture(t, 2)
			old.Spec.Template.Spec.Containers[0].VolumeMounts = append(old.Spec.Template.Spec.Containers[0].VolumeMounts, store)
			if err := c.Update(ctx, old); err != nil {
				t.Fatal(err)
			}
			applied := desired.DeepCopy()
			if err := prepare(owner, c, applied); err != nil {
				t.Fatalf("the identity migration was rejected: %v", err)
			}
			if !hasInit(applied, permissionRepairName) || oldToken(applied) == "" {
				t.Fatal("expected guarded repair in the target template")
			}
			applied.Spec.Template.Spec.Containers[0].VolumeMounts = append(applied.Spec.Template.Spec.Containers[0].VolumeMounts, store)
			applyMigrationTemplate(t, c, old, applied, "target")
			simulateVerifiedPod(t, c, pods[1], old)
			next := desired.DeepCopy()
			if err := prepare(owner, c, next); err != nil {
				t.Fatalf("the migration in progress was rejected: %v", err)
			}
			if oldToken(next) != oldToken(old) {
				t.Fatal("progress changed the Pod template revision")
			}
		})
	}
	_, old, _, _, _ := migrationFixture(t, 1)
	moved := old.DeepCopy()
	moved.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath = "/opt/apache-doris/be/storage2"
	if sameMigrationMounts(moved, writableVolumeMounts(old, &old.Spec.Template.Spec.Containers[0])) {
		t.Fatal("a moved persistent mount must still count as a mount change")
	}
}
