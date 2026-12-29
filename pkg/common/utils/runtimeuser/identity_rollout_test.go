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
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
)

// Settings can change in every state of a rollout. The live template can then name an
// image that no Pod runs yet, or that no Pod could ever run, and the Pods can run
// different images. None of this may stop the change.
func TestIdentityDuringARollout(t *testing.T) {
	const repository = "registry.example/doris/be"
	pinned := func(c string) string { return repository + "@sha256:" + strings.Repeat(c, 64) }
	type pod struct{ revision, image, runs string }
	first, second, third := repository+":1", repository+":2", repository+":3"
	settings := ptr.To(resource.SystemInitNodePrepared)
	for _, tc := range []struct {
		name       string
		live, next string
		mode       *string
		pods       []pod
		users      map[string]int64 // of the images that can run
		probed     []string
		says       string
	}{
		{name: "a setting changes before the first Pod is replaced", live: first, next: first, mode: settings,
			pods:   []pod{{"old", first, pinned("a")}, {"old", first, pinned("a")}},
			probed: []string{pinned("a")}},
		{name: "a setting changes while the first Pod starts", live: first, next: first, mode: settings,
			pods:   []pod{{"old", first, pinned("a")}, {"new", first, ""}},
			probed: []string{pinned("a")}},
		{name: "a setting changes while no Pod runs the image yet", live: second, next: second, mode: settings,
			pods:   []pod{{"old", first, pinned("a")}, {"new", second, ""}},
			probed: []string{second}},
		{name: "a setting changes at zero replicas", live: first, next: first, mode: settings,
			probed: []string{first}},
		{name: "the tag moved during the rollout", live: first, next: first, mode: settings,
			pods:   []pod{{"old", first, pinned("a")}, {"new", first, pinned("b")}},
			probed: []string{pinned("b")}},
		{name: "the tag moved between two starts", live: first, next: first, mode: settings,
			pods:   []pod{{"new", first, pinned("a")}, {"new", first, pinned("b")}},
			probed: []string{pinned("a"), pinned("b")}},
		{name: "the tag moved to an image with another user", live: first, next: first, mode: settings,
			pods:   []pod{{"new", first, pinned("a")}, {"new", first, pinned("b")}},
			users:  map[string]int64{pinned("a"): 0, pinned("b"): 10001},
			probed: []string{pinned("a"), pinned("b")},
			says:   "the Pods run images with different users, 0:0 and 10001:10001"},
		{name: "admission has rewritten the image", live: first, next: first, mode: settings,
			pods:   []pod{{"new", "mirror.example/be:1", "mirror.example/be@sha256:" + strings.Repeat("a", 64)}},
			probed: []string{pinned("a")}},
		{name: "the image was imported on the node", live: first, next: second,
			pods:   []pod{{"new", first, "docker.io/library/import-2026-12-08@sha256:" + strings.Repeat("a", 64)}},
			probed: []string{first, second}},
		{name: "the image changes before the first Pod is replaced", live: first, next: second,
			pods:   []pod{{"old", first, pinned("a")}, {"old", first, pinned("a")}},
			probed: []string{pinned("a"), second}},
		{name: "the image changes twice before the first Pod is replaced", live: second, next: third,
			pods:   []pod{{"old", first, pinned("a")}, {"old", first, pinned("a")}},
			probed: []string{pinned("a"), third}},
		{name: "one Pod could not pull the wrong image", live: second, next: third,
			pods:   []pod{{"old", first, pinned("a")}, {"new", second, ""}},
			users:  map[string]int64{pinned("a"): 0, third: 0},
			probed: []string{pinned("a"), third}},
		{name: "one Pod could not pull the wrong digest", live: pinned("f"), next: third,
			pods:   []pod{{"old", first, pinned("a")}, {"new", pinned("f"), ""}},
			users:  map[string]int64{pinned("a"): 0, third: 0},
			probed: []string{pinned("a"), third}},
		{name: "no Pod could pull the wrong image", live: second, next: third,
			pods:   []pod{{"new", second, ""}, {"new", second, ""}},
			users:  map[string]int64{third: 0},
			probed: []string{second, third}},
		{name: "no Pod could pull the wrong digest", live: pinned("f"), next: third,
			pods:   []pod{{"new", pinned("f"), ""}},
			users:  map[string]int64{third: 0},
			probed: []string{pinned("f"), third}},
		{name: "the image that ran is gone", live: first, next: second,
			pods:   []pod{{"new", first, pinned("a")}},
			users:  map[string]int64{second: 0},
			probed: []string{pinned("a"), second},
			says:   "use VerifyOnly with a confirmed source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			owner, st, c := fixture(t, 0)
			st.UID = "statefulset"
			st.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "be"}}
			main := &st.Spec.Template.Spec.Containers[0]
			main.SecurityContext, main.Image = nil, tc.live
			live := st.DeepCopy()
			live.Status = appsv1.StatefulSetStatus{UpdateRevision: "new", CurrentRevision: "old"}
			if err := c.Create(ctx, live); err != nil {
				t.Fatal(err)
			}
			for i, p := range tc.pods {
				pod := createMountedClaim(t, c, live, "data", int32(i), types.UID(fmt.Sprintf("claim-%d", i)))
				pod.Labels = map[string]string{"app": "be", appsv1.ControllerRevisionHashLabelKey: p.revision}
				pod.Spec.Containers = []corev1.Container{{Name: "be", Image: p.image}}
				if err := c.Update(ctx, pod); err != nil {
					t.Fatal(err)
				}
				reportImage(t, c, pod, "be", p.runs)
			}
			main.Image = tc.next
			var probed []string
			for {
				err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{SystemInitMode: tc.mode}, nil)
				if state, _ := condition.From(err); err == nil || !state.Waiting {
					if got := fmt.Sprint(err); (err != nil) != (tc.says != "") || !strings.Contains(got, tc.says) {
						t.Errorf("got %s, want %q", got, tc.says)
					}
					break
				}
				var pods corev1.PodList
				if err := c.List(ctx, &pods); err != nil {
					t.Fatal(err)
				}
				answered := false
				for _, pod := range pods.Items {
					if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Name != "identity" || len(pod.Status.ContainerStatuses) != 0 {
						continue
					}
					image := pod.Spec.Containers[0].Image
					probed, answered = append(probed, image), true
					status := corev1.ContainerStatus{Name: "identity", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}
					if uid, runs := tc.users[image]; runs || tc.users == nil {
						status = corev1.ContainerStatus{Name: "identity", ImageID: pinned("e"),
							State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: fmt.Sprintf(`{"uid":%d,"gid":%d}`, uid, uid)}}}
					}
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
					if err := c.Status().Update(ctx, &pod); err != nil {
						t.Fatal(err)
					}
				}
				if !answered {
					t.Fatalf("the change waits after probing %v: %v", probed, err)
				}
			}
			if slices.Sort(probed); !slices.Equal(probed, slices.Sorted(slices.Values(tc.probed))) {
				t.Errorf("probed %v, want %v", probed, tc.probed)
			}
		})
	}
}
