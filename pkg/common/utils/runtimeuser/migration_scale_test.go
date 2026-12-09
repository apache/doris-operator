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
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// liveNonRootComponent creates the StatefulSet that the Operator renders for
// a new non-root BE, with one mounted claim per ordinal. base is the CR-side
// template before preparation, used to render later reconciles.
func liveNonRootComponent(t *testing.T, replicas int32) (*dorisv1.DorisCluster, *appsv1.StatefulSet, *appsv1.StatefulSet, client.Client, []*corev1.Pod) {
	t.Helper()
	ctx := context.Background()
	owner, st, c := fixture(t, 10001)
	st.Spec.Replicas = ptr.To(replicas)
	st.OwnerReferences = []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID}}
	base := st.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	st.UID = "live"
	st.Status.UpdateRevision = "current"
	if err := c.Create(ctx, st); err != nil {
		t.Fatal(err)
	}
	var pods []*corev1.Pod
	for ordinal := int32(0); ordinal < replicas; ordinal++ {
		pods = append(pods, createMountedClaim(t, c, st, "data", ordinal, types.UID(fmt.Sprintf("claim-%d", ordinal))))
		bindClaim(t, c, st.Namespace, fmt.Sprintf("data-doris-be-%d", ordinal))
	}
	return owner, base, st, c, pods
}

// bindClaim marks a claim as bound, like every claim that a running Pod
// mounts. The planner leaves claims that are still waiting for a volume alone.
func bindClaim(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	var claim corev1.PersistentVolumeClaim
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &claim); err != nil {
		t.Fatal(err)
	}
	claim.Spec.VolumeName = "pv-" + string(claim.UID)
	if err := c.Update(context.Background(), &claim); err != nil {
		t.Fatal(err)
	}
}

func reconcileReplicas(t *testing.T, c client.Client, owner *dorisv1.DorisCluster, base, live *appsv1.StatefulSet, replicas int32) error {
	t.Helper()
	desired := base.DeepCopy()
	desired.Spec.Replicas = ptr.To(replicas)
	desired.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse(fmt.Sprintf("%dm", 500+replicas))}
	return PrepareBackend(context.Background(), c, owner, desired, BackendPolicy{}, nil)
}

func scaleLiveDown(t *testing.T, c client.Client, live *appsv1.StatefulSet, pods []*corev1.Pod, replicas int32) {
	t.Helper()
	live.Spec.Replicas = ptr.To(replicas)
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods[replicas:] {
		if err := c.Delete(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
}

// Kubernetes keeps the PVCs of ordinals removed by a scale-down. A claim
// that the current template does not mount must not block reconciles of the
// component, a claim that the Operator's own StatefulSet created and mounted
// must be reusable after a scale-down and scale-up, and a claim that replaced
// a deleted one at the same ordinal must not be blocked by the stale record.
func TestScaledComponentKeepsReconciling(t *testing.T) {
	ctx := context.Background()
	t.Run("scale-down with claims recorded by no reconcile", func(t *testing.T) {
		owner, base, live, c, pods := liveNonRootComponent(t, 3)
		scaleLiveDown(t, c, live, pods, 2)
		if err := reconcileReplicas(t, c, owner, base, live, 2); err != nil {
			t.Fatalf("a retained claim outside the replicas blocked an unrelated change: %v", err)
		}
	})
	t.Run("scale-down and scale-up reuse recorded claims", func(t *testing.T) {
		owner, base, live, c, pods := liveNonRootComponent(t, 3)
		if err := reconcileReplicas(t, c, owner, base, live, 3); err != nil {
			t.Fatal(err)
		}
		_, state := lookupProgress(t, c, owner, live)
		if r := state.Volumes["data-doris-be-2/2/data"]; r.UID != "claim-2" || r.Identity == nil || *r.Identity != (identity{10001, 10001}) {
			t.Fatalf("a claim mounted by the current revision was not recorded: %+v", r)
		}
		scaleLiveDown(t, c, live, pods, 2)
		if err := reconcileReplicas(t, c, owner, base, live, 2); err != nil {
			t.Fatal(err)
		}
		if err := reconcileReplicas(t, c, owner, base, live, 3); err != nil {
			t.Fatalf("scaling up again did not reuse the recorded claim: %v", err)
		}
		_, state = lookupProgress(t, c, owner, live)
		if state.Attempt != nil {
			t.Fatalf("reusing a recorded claim started a migration: %+v", state.Attempt)
		}
	})
	t.Run("claim replaced at the same ordinal", func(t *testing.T) {
		owner, base, live, c, pods := liveNonRootComponent(t, 3)
		if err := reconcileReplicas(t, c, owner, base, live, 3); err != nil {
			t.Fatal(err)
		}
		var claim corev1.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKey{Namespace: live.Namespace, Name: "data-doris-be-2"}, &claim); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(ctx, &claim); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(ctx, pods[2]); err != nil {
			t.Fatal(err)
		}
		createMountedClaim(t, c, live, "data", 2, "claim-2-replacement")
		bindClaim(t, c, live.Namespace, "data-doris-be-2")
		if err := reconcileReplicas(t, c, owner, base, live, 3); err != nil {
			t.Fatalf("the stale record of a deleted claim blocked its replacement: %v", err)
		}
		_, state := lookupProgress(t, c, owner, live)
		if r := state.Volumes["data-doris-be-2/2/data"]; r.UID != "claim-2-replacement" {
			t.Fatalf("the replacement claim was not recorded: %+v", r)
		}
	})
}
