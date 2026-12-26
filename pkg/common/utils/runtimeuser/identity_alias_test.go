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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func reportImage(t *testing.T, c client.Client, pod *corev1.Pod, container, imageID string) {
	t.Helper()
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, ImageID: imageID}}
	if err := c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
}

func liveComponent(t *testing.T, replicas int) (*appsv1.StatefulSet, client.Client, []*corev1.Pod) {
	t.Helper()
	_, st, c := fixture(t, 0)
	st.UID = types.UID("statefulset")
	st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
	st.Spec.Template.Spec.Containers[0].Image = "registry.example/doris/be:old"
	if err := c.Create(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	var pods []*corev1.Pod
	for ordinal := 0; ordinal < replicas; ordinal++ {
		pod := createMountedClaim(t, c, st, "data", int32(ordinal), types.UID(fmt.Sprintf("claim-%d", ordinal)))
		pod.Labels["app"] = "be"
		if err := c.Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		pods = append(pods, pod)
	}
	return st, c, pods
}

// A node can report the content that a Pod requested under another name: a
// second registry that serves the same image, or a local name from an image
// import. The old image is identified by digest, and a local import name is
// not used for a probe.
func TestPreviousImageUsesTheTemplateRepository(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	t.Run("aliases of one digest", func(t *testing.T) {
		st, c, pods := liveComponent(t, 2)
		reportImage(t, c, pods[0], "be", "docker-pullable://registry.example/doris/be@"+digest)
		reportImage(t, c, pods[1], "be", "docker-pullable://alias.example:5000/doris/be@"+digest)
		image, err := previousImage(context.Background(), c, st, st.Spec.Template.Spec.Containers[0])
		if err != nil || image != "registry.example/doris/be@"+digest {
			t.Fatalf("previousImage = %q, %v; want the template repository with the shared digest", image, err)
		}
	})
	t.Run("local import name", func(t *testing.T) {
		st, c, pods := liveComponent(t, 1)
		reportImage(t, c, pods[0], "be", "docker.io/library/import-2026-12-08@"+digest)
		if image, err := previousImage(context.Background(), c, st, st.Spec.Template.Spec.Containers[0]); err == nil {
			t.Fatalf("previousImage = %q; a local import name refers to no registry", image)
		}
	})
}

// A rollout that was halted before its first Pod leaves every Pod on the
// previous template. The next change identifies the image that they run.
func TestChangeAfterHaltedRollout(t *testing.T) {
	const repository = "registry.example/doris/be"
	digest := func(c string) string { return "@sha256:" + strings.Repeat(c, 64) }
	running, halted, next := "mirror.example/doris/be"+digest("b"), repository+":halted", repository+":next"
	for _, tc := range []struct {
		name, template, image string
		updated               int32
		mode                  *string
		want                  []string
	}{
		{name: "tag", template: halted, image: next, want: []string{running, next}},
		{name: "digest", template: repository + digest("c"), image: next, want: []string{running, next}},
		{name: "one updated Pod", template: halted, image: next, updated: 1, want: []string{repository + digest("c"), next}},
		{name: "another setting", template: halted, image: halted, mode: ptr.To(resource.SystemInitNodePrepared), want: []string{running, halted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			owner, st, c := fixture(t, 0)
			st.UID = types.UID("statefulset")
			st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
			main := &st.Spec.Template.Spec.Containers[0]
			main.SecurityContext, main.Image = nil, tc.template
			old := st.DeepCopy()
			old.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
			old.Status.UpdateRevision = "old"
			if err := c.Create(ctx, old); err != nil {
				t.Fatal(err)
			}
			for ordinal := int32(0); ordinal < 2; ordinal++ {
				pod := createMountedClaim(t, c, old, "data", ordinal, types.UID(fmt.Sprintf("claim-%d", ordinal)))
				pod.Labels["app"] = "be"
				image, imageID := "mirror.example/doris/be:old", repository+digest("b")
				if ordinal < tc.updated {
					pod.Labels[appsv1.ControllerRevisionHashLabelKey] = "halted"
					image, imageID = tc.template, repository+digest("c")
				}
				pod.Spec.Containers = []corev1.Container{{Name: "be", Image: image}}
				if err := c.Update(ctx, pod); err != nil {
					t.Fatal(err)
				}
				reportImage(t, c, pod, "be", "docker-pullable://"+imageID)
			}
			old.Status = appsv1.StatefulSetStatus{Replicas: 2, UpdatedReplicas: tc.updated, UpdateRevision: "halted", CurrentRevision: "old"}
			if err := c.Status().Update(ctx, old); err != nil {
				t.Fatal(err)
			}
			main.Image = tc.image
			probed := map[string]bool{}
			for i := 0; ; i++ {
				err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{SystemInitMode: tc.mode}, nil)
				if err == nil {
					break
				}
				if i == 2 {
					t.Fatalf("the change is stuck after probing %v: %v", probed, err)
				}
				var pods corev1.PodList
				if err := c.List(ctx, &pods); err != nil {
					t.Fatal(err)
				}
				for _, pod := range pods.Items {
					if len(pod.Spec.Containers) == 0 || len(pod.Status.ContainerStatuses) != 0 {
						continue
					}
					probed[pod.Spec.Containers[0].Image] = true
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", ImageID: repository + digest("a"),
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: `{"uid":0,"gid":0}`}}}}
					if err := c.Status().Update(ctx, &pod); err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(probed) != 2 || !probed[tc.want[0]] || !probed[tc.want[1]] {
				t.Fatalf("probed %v, want %v", probed, tc.want)
			}
		})
	}
}

// The migration pins the target image to the digest that the identity probe
// observed, in the repository that the cluster requested. The probe's node
// may report an alias that other nodes cannot pull, or need other secrets for.
func TestTargetPinUsesTheRequestedRepository(t *testing.T) {
	ctx := context.Background()
	owner, st, c := fixture(t, 0)
	st.UID = types.UID("statefulset")
	st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
	main := &st.Spec.Template.Spec.Containers[0]
	main.SecurityContext = nil
	main.Image = "registry.example/doris/be:new"
	old := st.DeepCopy()
	old.Spec.Template.Spec.Containers[0].Image = "registry.example/doris/be:old"
	old.Status.UpdateRevision = "old"
	if err := c.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	live := createMountedClaim(t, c, old, "data", 0, "source-pvc")
	live.Labels["app"] = "be"
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	sourceDigest := "registry.example/doris/be@sha256:" + strings.Repeat("b", 64)
	reportImage(t, c, live, "be", "docker-pullable://"+sourceDigest)
	targetDigest := "sha256:" + strings.Repeat("a", 64)
	for _, probe := range []struct{ image, reported, user, phase string }{
		{main.Image, "docker-pullable://alias.example:5000/doris/be@" + targetDigest, `{"uid":10001,"gid":10001}`, "target runtime identity"},
		{sourceDigest, sourceDigest, `{"uid":0,"gid":0}`, "source runtime identity"},
	} {
		err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil)
		if err == nil || !strings.Contains(err.Error(), probe.phase) {
			t.Fatalf("waiting for %s: %v", probe.phase, err)
		}
		var pods corev1.PodList
		if err := c.List(ctx, &pods); err != nil {
			t.Fatal(err)
		}
		for _, pod := range pods.Items {
			if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Image != probe.image {
				continue
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity", ImageID: probe.reported,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: probe.user}}}}
			if err := c.Status().Update(ctx, &pod); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if want := "registry.example/doris/be@" + targetDigest; main.Image != want {
		t.Fatalf("the migration pinned %s, want %s", main.Image, want)
	}
}

func TestStuckSourceProbeSuggestsVerifyOnly(t *testing.T) {
	for _, tc := range []struct {
		err   error
		stuck bool
	}{
		{errors.New("waiting for image identity probe doris-image-user-1"), false},
		{errors.New("image identity probe is waiting (ContainerCreating)"), false},
		{errors.New("image identity probe is waiting (ImagePullBackOff)"), true},
		{errors.New("image identity probe failed to produce a UID and GID"), true},
	} {
		if got := probeStuck(tc.err); got != tc.stuck {
			t.Errorf("probeStuck(%v) = %v, want %v", tc.err, got, tc.stuck)
		}
	}
}
