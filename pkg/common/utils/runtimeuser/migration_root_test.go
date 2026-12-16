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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func addSharedClaim(t *testing.T, st *appsv1.StatefulSet) {
	t.Helper()
	st.Spec.Template.Spec.Volumes = append(st.Spec.Template.Spec.Volumes, corev1.Volume{Name: "shared",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}})
	main := &st.Spec.Template.Spec.Containers[0]
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: "shared", MountPath: "/opt/apache-doris/shared"})
}

// Auto adds no permission check for a root target, so a root component must
// not record an attempt that waits for verification of a claim it can use as
// it is: a shared claim of a new component, or a dedicated claim retained
// from a deleted DorisCluster. Such an attempt never finishes and blocks every
// later image change.
func TestRootTargetDoesNotWaitForUnknownClaims(t *testing.T) {
	ctx := context.Background()
	t.Run("new component with a shared claim", func(t *testing.T) {
		owner, st, c := fixture(t, 0)
		st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
		addSharedClaim(t, st)
		if err := c.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: st.Namespace, UID: "shared"}}); err != nil {
			t.Fatal(err)
		}
		if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil); err != nil {
			t.Fatal(err)
		}
		_, state := lookupProgress(t, c, owner, st)
		if state.Attempt != nil || oldToken(st) != "" {
			t.Fatalf("a new root component recorded an attempt for its shared claim: %+v", state.Attempt)
		}
	})
	t.Run("recreated component with a retained claim", func(t *testing.T) {
		owner, st, c := fixture(t, 0)
		st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
		if err := c.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-doris-be-0", Namespace: st.Namespace, UID: "retained"},
			Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}); err != nil {
			t.Fatal(err)
		}
		if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil); err != nil {
			t.Fatalf("a recreated root component was rejected for its retained claim: %v", err)
		}
		_, state := lookupProgress(t, c, owner, st)
		if state.Attempt != nil {
			t.Fatalf("a recreated root component recorded an attempt: %+v", state.Attempt)
		}
	})
	t.Run("attempt left by an earlier release", func(t *testing.T) {
		owner, st, c := fixture(t, 0)
		st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
		addSharedClaim(t, st)
		old := st.DeepCopy()
		old.UID = "live"
		old.Spec.Template.Annotations = map[string]string{userAnnotation: `{"uid":0,"gid":0}`, migrationAnnotation: "stuck"}
		if err := c.Create(ctx, old); err != nil {
			t.Fatal(err)
		}
		pod := createMountedClaim(t, c, old, "data", 0, "primary")
		if err := c.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: st.Namespace, UID: "shared"}}); err != nil {
			t.Fatal(err)
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, old.Spec.Template.Spec.Volumes[len(old.Spec.Template.Spec.Volumes)-1])
		if err := c.Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
		cm, state, err := loadVolumeMigration(ctx, c, owner, old)
		if err != nil {
			t.Fatal(err)
		}
		state.Attempt = &migrationAttempt{ID: "stuck", Mode: migrationAuto, Target: identity{0, 0}, TargetImage: "be:new"}
		state.Volumes = map[string]volumeRecord{"shared/0/shared": {UID: "shared", Claim: "shared", Ordinal: 0, Volume: "shared", Attempt: "stuck", Phase: "Scheduled"}}
		if err := saveVolumeMigration(ctx, c, owner, cm, state, migrationInventory{}); err != nil {
			t.Fatal(err)
		}
		next := st.DeepCopy()
		next.Spec.Template.Spec.Containers[0].Image = "be:other"
		next.Spec.Replicas = ptr.To(int32(1))
		if err := PrepareBackend(ctx, c, owner, next, BackendPolicy{}, nil); err != nil {
			t.Fatalf("the stale root attempt still blocks an image change: %v", err)
		}
		_, state = lookupProgress(t, c, owner, old)
		if state.Attempt != nil || state.Retired != "stuck" {
			t.Fatalf("the stale root attempt was not retired: %+v", state)
		}
	})
}
