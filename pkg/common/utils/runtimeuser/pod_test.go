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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kr "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func fixture(t *testing.T, uid int64) (*dv1.DorisCluster, *appsv1.StatefulSet, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	_ = dv1.AddToScheme(s)
	owner := &dv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test", UID: "owner"}}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-be", Namespace: "test"}, Spec: appsv1.StatefulSetSpec{
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}},
		Template:             corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}, Containers: []corev1.Container{{Name: "be", Image: "be:new", Command: []string{"/opt/apache-doris/be_entrypoint.sh"}, Args: []string{"$(ENV_FE_ADDR)"}, SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(uid), RunAsGroup: ptr.To(uid)}, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/opt/apache-doris/be/storage"}}}}, InitContainers: []corev1.Container{{Name: "default-init", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}}},
	}}
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&corev1.Pod{}).WithObjects(owner).Build()
	return owner, st, c
}
func hasInit(st *appsv1.StatefulSet, name string) bool {
	for _, v := range st.Spec.Template.Spec.InitContainers {
		if v.Name == name {
			return true
		}
	}
	return false
}

func TestIdentityTransitions(t *testing.T) {
	for _, tc := range []struct {
		name             string
		old, new         int64
		existing, repair bool
	}{{"fresh nonroot", 0, 10001, false, false}, {"root to root", 0, 0, true, false}, {"root to nonroot", 0, 10001, true, true}, {"nonroot to nonroot", 10001, 10001, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			owner, st, c := fixture(t, tc.new)
			if tc.existing {
				old := st.DeepCopy()
				old.Spec.Template.Spec.Containers[0].Image = "be:old"
				old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(tc.old), RunAsGroup: ptr.To(tc.old)}
				raw, _ := json.Marshal(identity{tc.old, tc.old})
				old.Spec.Template.Annotations = map[string]string{userAnnotation: string(raw)}
				old.UID = "old-statefulset"
				old.Status.UpdateRevision = "old"
				if err := c.Create(context.Background(), old); err != nil {
					t.Fatal(err)
				}
				createMountedClaim(t, c, old, "data", 0, "uid-old")
			}
			if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if hasInit(st, "migrate-volume-permissions") != tc.repair {
				t.Fatalf("unexpected repair init: %+v", st.Spec.Template.Spec.InitContainers)
			}
			// Only a new non-root component starts without the node initialization.
			if hasInit(st, "default-init") != (tc.new == 0 || tc.existing) {
				t.Fatalf("unexpected default-init for resolved uid %d", tc.new)
			}
			for _, v := range st.Spec.Template.Spec.InitContainers {
				if tc.new != 0 && v.Name != "default-init" && v.SecurityContext != nil && v.SecurityContext.Privileged != nil && *v.SecurityContext.Privileged {
					t.Fatal("privileged init while helper disabled")
				}
			}
			if tc.repair {
				init := st.Spec.Template.Spec.InitContainers[0]
				if init.Name != "migrate-volume-permissions" || *init.SecurityContext.RunAsUser != 0 || init.Command[5] != "10001" || init.Command[len(init.Command)-1] != "/opt/apache-doris/be/storage" {
					t.Fatalf("bad repair arguments/order: %+v", init)
				}
			}
			if tc.repair && st.Spec.Template.Spec.SecurityContext.FSGroup != nil {
				t.Fatal("scoped repair must not also apply fsGroup across the whole Pod")
			}
			if *st.Spec.Template.Spec.Containers[0].SecurityContext.RunAsUser != tc.new {
				t.Fatal("wrong user")
			}
		})
	}
}
func TestNonRootIdentityChangeBlocked(t *testing.T) {
	owner, st, c := fixture(t, 20001)
	old := st.DeepCopy()
	raw, _ := json.Marshal(identity{10001, 10001})
	old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001))}
	old.Spec.Template.Annotations = map[string]string{userAnnotation: string(raw)}
	_ = c.Create(context.Background(), old)
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err == nil || !strings.Contains(err.Error(), "explicit storage migration") {
		t.Fatalf("got %v", err)
	}
}
func TestProbeUsesImageIdentity(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(20001))}
	st.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(10001))}
	st.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "private-registry"}}
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err == nil {
		t.Fatal("unresolved identity accepted")
	}
	var pods corev1.PodList
	_ = c.List(context.Background(), &pods)
	if len(pods.Items) != 1 {
		t.Fatalf("probes=%d", len(pods.Items))
	}
	p := &pods.Items[0]
	if len(p.Spec.Volumes) != 0 || *p.Spec.AutomountServiceAccountToken {
		t.Fatal("probe mounts credentials/storage")
	}
	if len(p.Spec.ImagePullSecrets) != 1 || p.Spec.ImagePullSecrets[0].Name != "private-registry" ||
		ptr.Deref(p.Spec.Containers[0].SecurityContext.RunAsUser, -1) != 10001 {
		t.Fatal("probe lost the container UID override or private pull secret")
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: `{"uid":10001,"gid":0}`}}}}
	if err := c.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	sc := st.Spec.Template.Spec.Containers[0].SecurityContext
	if *sc.RunAsUser != 10001 || *sc.RunAsGroup != 0 || hasInit(st, "default-init") {
		t.Fatalf("resolved identity or non-root node policy is incorrect: %v", sc)
	}
}
func TestHelperNeverElevatesMain(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{WorkloadGroup: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := AttachHelper(st, true); err != nil {
		t.Fatal(err)
	}
	if *st.Spec.Template.Spec.Containers[0].SecurityContext.Privileged {
		t.Fatal("main privileged")
	}
	if !hasInit(st, "doris-cgroup-helper") {
		t.Fatal("missing helper")
	}
	last := st.Spec.Template.Spec.InitContainers[len(st.Spec.Template.Spec.InitContainers)-1]
	if last.RestartPolicy == nil || *last.RestartPolicy != corev1.ContainerRestartPolicyAlways || !*last.SecurityContext.Privileged {
		t.Fatal("helper must be a restartable privileged sidecar")
	}
	if !*st.Spec.Template.Spec.ShareProcessNamespace {
		t.Fatal("missing PID namespace")
	}
	if hasInit(st, "default-init") {
		t.Fatal("the helper opted the component into privileged node initialization")
	}
}

func TestHelperPreservesSystemInitOptOut(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	// The existing resource builder omits default-init and sets this environment
	// value when skipDefaultSystemInit is explicitly enabled.
	st.Spec.Template.Spec.InitContainers = nil
	setEnv(&st.Spec.Template.Spec.Containers[0], "SKIP_CHECK_ULIMIT", "true")
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{WorkloadGroup: true, SkipDefaultSystemInit: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := AttachHelper(st, true); err != nil {
		t.Fatal(err)
	}
	if hasInit(st, "default-init") || !hasInit(st, "doris-cgroup-helper") {
		t.Fatal("system-init opt-out must not disable CPU delegation")
	}
	for _, env := range st.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "SKIP_CHECK_ULIMIT" {
			if env.Value != "true" {
				t.Fatal("lost the explicit system-init opt-out")
			}
			return
		}
	}
	t.Fatal("lost the explicit system-init opt-out")
}

func TestProbeRejectsIncompleteIdentity(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext = nil
	_ = PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil)
	var pods corev1.PodList
	if err := c.List(context.Background(), &pods); err != nil {
		t.Fatal(err)
	}
	p := &pods.Items[0]
	for _, message := range []string{`{}`, `{"uid":10001}`, `{"uid":-1,"gid":10001}`, `not-json`} {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}}}}
		if err := c.Status().Update(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err == nil {
			t.Fatalf("accepted %s", message)
		}
	}
}

func TestReadOnlyClaimIsNotMigrated(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.VolumeClaimTemplates = nil
	st.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "readonly", ReadOnly: true}}}}
	old := st.DeepCopy()
	old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	old.Spec.Template.Annotations = map[string]string{userAnnotation: `{"uid":0,"gid":0}`}
	if err := c.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if hasInit(st, "migrate-volume-permissions") || hasInit(st, "check-volume-permissions") {
		t.Fatal("attempted to mutate read-only claim")
	}
}

func TestSharedClaimNeverGetsAutomaticOwnershipChange(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "shared", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}}}
	st.Spec.Template.Spec.Containers[0].VolumeMounts = append(st.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "shared", MountPath: "/shared"})
	old := st.DeepCopy()
	old.UID = "shared-sts"
	old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	old.Spec.Template.Annotations = map[string]string{userAnnotation: `{"uid":0,"gid":0}`}
	if err := c.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	pod := createMountedClaim(t, c, old, "data", 0, "primary")
	shared := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: old.Namespace, UID: "shared"}}
	if err := c.Create(context.Background(), shared); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, old.Spec.Template.Spec.Volumes[0])
	if err := c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if st.Spec.Template.Spec.SecurityContext.FSGroup != nil {
		t.Fatal("automatic fsGroup would mutate shared claims")
	}
	for _, init := range st.Spec.Template.Spec.InitContainers {
		if init.Name == "migrate-volume-permissions" && (len(init.VolumeMounts) != 2 || init.VolumeMounts[1].Name != "data") {
			t.Fatalf("repair mounts shared data: %+v", init.VolumeMounts)
		}
		if init.Name == "check-volume-permissions" && (len(init.VolumeMounts) != 2 || init.Command[4] != "verify-deep") {
			t.Fatal("shared data not checked")
		}
	}
}

func TestInvalidRecordedIdentityCannotTriggerRepair(t *testing.T) {
	owner, st, c := fixture(t, 10001)
	old := st.DeepCopy()
	old.Spec.Template.Annotations = map[string]string{userAnnotation: `{}`}
	if err := c.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{}, nil); err == nil || !strings.Contains(err.Error(), "invalid recorded runtime identity") {
		t.Fatalf("got %v", err)
	}
}

func TestWorkloadGroupFollowsResolvedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		uid      int64
		existing bool
	}{{"root", 0, false}, {"non-root", 10001, false}, {"root WG to non-root", 10001, true}} {
		t.Run(tc.name, func(t *testing.T) {
			owner, st, c := fixture(t, tc.uid)
			main := &st.Spec.Template.Spec.Containers[0]
			setEnv(main, resource.ENABLE_WORKLOAD_GROUP, "true")
			if tc.existing {
				// The same enableWorkloadGroup value carries over the image change.
				old := st.DeepCopy()
				oldMain := &old.Spec.Template.Spec.Containers[0]
				oldMain.Image = "be:old"
				oldMain.SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
				enableLegacyWorkloadGroup(oldMain)
				raw, _ := json.Marshal(identity{0, 0})
				old.Spec.Template.Annotations = map[string]string{userAnnotation: string(raw)}
				old.UID = "old-statefulset"
				old.Status.UpdateRevision = "old"
				if err := c.Create(context.Background(), old); err != nil {
					t.Fatal(err)
				}
				createMountedClaim(t, c, old, "data", 0, "uid-old")
			}
			if err := PrepareBackend(context.Background(), c, owner, st, BackendPolicy{WorkloadGroup: true}, nil); err != nil {
				t.Fatal(err)
			}
			if err := AttachHelper(st, true); err != nil {
				t.Fatal(err)
			}
			nonRoot := tc.uid != 0
			if hasInit(st, helperName) != nonRoot || ptr.Deref(main.SecurityContext.Privileged, false) == nonRoot ||
				hasInit(st, "default-init") != (!nonRoot || tc.existing) || hasInit(st, "migrate-volume-permissions") != tc.existing {
				t.Fatalf("Workload Group did not follow uid %d: %+v", tc.uid, st.Spec.Template.Spec)
			}
			if nonRoot && !slices.Contains(main.Env, corev1.EnvVar{Name: resource.ENABLE_WORKLOAD_GROUP, Value: "false"}) {
				t.Fatal("the non-root entrypoint would still create root-owned Workload Group cgroups")
			}
		})
	}
}

func TestAdoptLegacyStatefulSetWithoutPullingOldImage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		replicas int32
	}{{"fe", 3}, {"fe", 4}, {"be", 3}, {"be", 4}, {"compute", 3}, {"compute", 4}} {
		name := tc.name
		t.Run(fmt.Sprintf("%s from 3 to %d replicas", name, tc.replicas), func(t *testing.T) {
			owner, st, c := fixture(t, 0)
			st.Spec.Replicas = ptr.To(int32(3))
			st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
			main := &st.Spec.Template.Spec.Containers[0]
			main.Name, main.Image, main.SecurityContext = name, "private-registry.example/doris:gone", nil
			old := st.DeepCopy()
			old.Spec.Template.Spec.InitContainers[0].Image = resource.LegacyInitImage
			if name != "fe" {
				old.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}
				setEnv(main, resource.ENABLE_WORKLOAD_GROUP, "true")
				setEnv(&old.Spec.Template.Spec.Containers[0], resource.ENABLE_WORKLOAD_GROUP, "true")
			}
			if err := c.Create(ctx, old); err != nil {
				t.Fatal(err)
			}
			st.Spec.Replicas = ptr.To(tc.replicas)
			var err error
			if name == "fe" {
				err = Prepare(ctx, c, nil, owner, st, nil, nil)
			} else {
				err = PrepareBackend(ctx, c, owner, st, BackendPolicy{WorkloadGroup: true}, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if st.Spec.Template.Annotations[userAnnotation] != "" || st.Spec.Template.Spec.SecurityContext != nil ||
				hasInit(st, "migrate-volume-permissions") || hasInit(st, "check-volume-permissions") {
				t.Fatalf("adoption modified runtime state: %+v", st.Spec.Template)
			}
			if name != "fe" && (st.Spec.Template.Spec.InitContainers[0].Image != resource.LegacyInitImage ||
				!ptr.Deref(main.SecurityContext.Privileged, false)) {
				t.Fatal("adoption changed the old system initializer or WG privilege")
			}
			var pods corev1.PodList
			if err := c.List(ctx, &pods); err != nil || len(pods.Items) != 0 {
				t.Fatalf("adoption attempted to pull the old image: %v, %d Pods", err, len(pods.Items))
			}
		})
	}
}

func TestMigrationUsesLiveSourceAndPinsTargetImage(t *testing.T) {
	ctx := context.Background()
	owner, st, c := fixture(t, 0)
	st.UID = types.UID("statefulset")
	st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
	main := &st.Spec.Template.Spec.Containers[0]
	main.SecurityContext = nil
	main.Image = "registry.example/be:new"
	target := main.Image
	targetDigest := "registry.example/be@sha256:" + strings.Repeat("a", 64)
	sourceDigest := "registry.example/be@sha256:" + strings.Repeat("b", 64)

	old := st.DeepCopy()
	old.Spec.Template.Spec.Containers[0].Image = "registry.example/be:old"
	old.Status.UpdateRevision = "old"
	if err := c.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	live := createMountedClaim(t, c, old, "data", 0, "source-pvc")
	live.Labels["app"] = "be"
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	live.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "be", ImageID: "docker-pullable://" + sourceDigest}}
	if err := c.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	for _, probe := range []struct {
		image, digest, user, phase string
	}{
		{target, targetDigest, `{"uid":10001,"gid":10001}`, "target runtime identity"},
		{sourceDigest, sourceDigest, `{"uid":0,"gid":0}`, "source runtime identity"},
	} {
		err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil)
		if err == nil || !strings.Contains(err.Error(), probe.phase) {
			t.Fatalf("waiting for %s: %v", probe.phase, err)
		}
		var pods corev1.PodList
		if err := c.List(ctx, &pods); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, pod := range pods.Items {
			if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Image != probe.image {
				continue
			}
			found = true
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", ImageID: probe.digest,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: probe.user}}}}
			if err := c.Status().Update(ctx, &pod); err != nil {
				t.Fatal(err)
			}
		}
		if !found {
			t.Fatalf("missing probe for %s", probe.image)
		}
	}
	desired := st.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if main.Image != targetDigest || st.Spec.Template.Annotations[requestedImageAnnotation] != target {
		t.Fatalf("migration failed to pin the requested image: %s", main.Image)
	}
	init := st.Spec.Template.Spec.InitContainers[0]
	if init.Name != "migrate-volume-permissions" || init.Image != targetDigest {
		t.Fatalf("ownership repair did not use the pinned image: %v", init)
	}
	st.ResourceVersion = old.ResourceVersion
	if err := c.Update(ctx, st); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(ctx, c, owner, desired, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if desired.Spec.Template.Spec.Containers[0].Image != targetDigest || !hasInit(desired, "migrate-volume-permissions") {
		t.Fatal("retry did not retain the pinned migration")
	}
}

func TestLegacyDefaultInitResources(t *testing.T) {
	ctx := context.Background()
	owner, base, c := fixture(t, 0)
	base.Spec.Template.Spec.Containers[0].SecurityContext = nil
	old := base.DeepCopy()
	oldInit := &old.Spec.Template.Spec.InitContainers[0]
	oldInit.Image = resource.LegacyInitImage
	oldInit.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: kr.MustParse("10m")}
	if err := c.Create(ctx, old); err != nil {
		t.Fatal(err)
	}

	// The old image is unavailable. Neither adoption nor a budget change should
	// pull it or change its initialization command.
	for _, tc := range []struct{ set, want string }{{"", "10m"}, {"100m", "100m"}, {"200m", "200m"}, {"", ""}, {"", ""}} {
		st := base.DeepCopy()
		var policy BackendPolicy
		if tc.set != "" {
			policy.DefaultSystemInitResources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: kr.MustParse(tc.set)}}
		}
		if err := PrepareBackend(ctx, c, owner, st, policy, nil); err != nil {
			t.Fatal(err)
		}
		if policy.DefaultSystemInitResources != nil {
			delete(policy.DefaultSystemInitResources.Requests, corev1.ResourceCPU)
		}
		got := st.Spec.Template.Spec.InitContainers[0]
		if got.Image != resource.LegacyInitImage || (tc.want == "" && len(got.Resources.Requests) != 0) || (tc.want != "" && got.Resources.Requests.Cpu().String() != tc.want) {
			t.Fatalf("set %q, expected %q on legacy init, got %s %+v", tc.set, tc.want, got.Image, got.Resources)
		}
		old.Spec.Template = st.Spec.Template
		if err := c.Update(ctx, old); err != nil {
			t.Fatal(err)
		}
	}
}
