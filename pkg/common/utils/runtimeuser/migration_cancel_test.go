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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func completeIdentityProbe(t *testing.T, c client.Client, image, user string) {
	t.Helper()
	var pods corev1.PodList
	if err := c.List(context.Background(), &pods); err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods.Items {
		if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Image != image {
			continue
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", ImageID: image,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: user}}}}
		if err := c.Status().Update(context.Background(), &pod); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("missing identity probe for %s", image)
}

// A legacy root BE without an identity in the CR is adopted without planning.
// When a non-root migration was planned but its StatefulSet revision was never
// applied (for example, the Workload Group helper failed admission), restoring
// the original CR must cancel the attempt, as it does for components with a
// recorded identity. A remaining attempt would block every later migration.
func TestRestoringLegacyComponentCancelsUnstartedMigration(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("old Pod replaced=%v", replaced), func(t *testing.T) {
			ctx := context.Background()
			owner, st, c := fixture(t, 0)
			st.UID = types.UID("statefulset")
			st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
			st.Spec.Replicas = ptr.To(int32(2))
			st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
			main := &st.Spec.Template.Spec.Containers[0]
			main.Image, main.SecurityContext = "registry.example/be:old", nil
			old := st.DeepCopy()
			old.Status.UpdateRevision = "old"
			if err := c.Create(ctx, old); err != nil {
				t.Fatal(err)
			}
			sourceDigest := "registry.example/be@sha256:" + strings.Repeat("b", 64)
			var pods []*corev1.Pod
			for ordinal := int32(0); ordinal < 2; ordinal++ {
				pod := createMountedClaim(t, c, old, "data", ordinal, types.UID(fmt.Sprintf("claim-%d", ordinal)))
				pod.Labels["app"] = "be"
				if err := c.Update(ctx, pod); err != nil {
					t.Fatal(err)
				}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "be", ImageID: "docker-pullable://" + sourceDigest}}
				if err := c.Status().Update(ctx, pod); err != nil {
					t.Fatal(err)
				}
				pods = append(pods, pod)
			}
			original := st.DeepCopy()
			request := st.DeepCopy()
			request.Spec.Template.Spec.Containers[0].Image = "registry.example/be:new"
			request.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001))}

			err := PrepareBackend(ctx, c, owner, request.DeepCopy(), BackendPolicy{}, nil)
			if err == nil || !strings.Contains(err.Error(), "source runtime identity") {
				t.Fatalf("waiting for the source identity probe: %v", err)
			}
			completeIdentityProbe(t, c, sourceDigest, `{"uid":0,"gid":0}`)
			planned := request.DeepCopy()
			if err := PrepareBackend(ctx, c, owner, planned, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if !hasInit(planned, permissionRepairName) {
				t.Fatal("expected the repair in the planned template")
			}
			_, state := lookupProgress(t, c, owner, old)
			if state.Attempt == nil {
				t.Fatal("expected a recorded attempt")
			}
			attempt := state.Attempt.ID

			if replaced {
				pod := pods[1].DeepCopy()
				if err := c.Delete(ctx, pods[1]); err != nil {
					t.Fatal(err)
				}
				pod.ResourceVersion, pod.UID = "", pod.UID+"-recreated"
				if err := c.Create(ctx, pod); err != nil {
					t.Fatal(err)
				}
			}
			restored := original.DeepCopy()
			if err := PrepareBackend(ctx, c, owner, restored, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if oldToken(restored) != "" || hasInit(restored, permissionRepairName) {
				t.Fatal("the restored template has migration state")
			}
			_, state = lookupProgress(t, c, owner, old)
			if replaced {
				if state.Attempt == nil || state.Attempt.ID != attempt {
					t.Fatalf("an attempt whose old Pod was replaced must wait for an explicit reverse declaration: %+v", state)
				}
				return
			}
			if state.Attempt != nil || state.Retired != attempt || state.Canceled == nil || state.Canceled.ID != attempt {
				t.Fatalf("restoring the original CR did not cancel the unstarted attempt: %+v", state)
			}

			other := request.DeepCopy()
			other.Spec.Template.Spec.Containers[0].Image = "registry.example/be:other"
			if err := PrepareBackend(ctx, c, owner, other, BackendPolicy{}, nil); err != nil {
				t.Fatalf("the canceled attempt still blocks a new migration: %v", err)
			}
			_, state = lookupProgress(t, c, owner, old)
			if state.Attempt == nil || state.Attempt.ID == attempt {
				t.Fatalf("expected a new attempt after the cancellation: %+v", state)
			}
		})
	}
}
