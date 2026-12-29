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

package sub_controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Only an outdated FE that is down goes, because one that runs can have a vote.
func TestReplaceFailedFEs(t *testing.T) {
	const metaPath = "/opt/apache-doris/fe/doris-meta"
	status := func(phase corev1.PodPhase, c corev1.ContainerStatus) corev1.PodStatus {
		c.Name = "fe"
		return corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{c}}
	}
	waiting := func(reason string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	down := status(corev1.PodRunning, corev1.ContainerStatus{State: waiting("CrashLoopBackOff"), RestartCount: 3})
	unused := status(corev1.PodPending, corev1.ContainerStatus{State: waiting("ImagePullBackOff")})
	ready := status(corev1.PodRunning, corev1.ContainerStatus{State: running, Ready: true})
	ready.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	for name, tc := range map[string]struct {
		status corev1.PodStatus
		change func(*appsv1.StatefulSet, *corev1.Pod)
		goes   bool
	}{
		"down":                      {status: down, goes: true},
		"never ran":                 {status: unused, goes: true},
		"never ran, without volume": {status: unused, goes: true, change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.Spec.VolumeClaimTemplates = nil }},
		"down, without volume":      {status: down, change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.Spec.VolumeClaimTemplates = nil }},
		"starts":                    {status: status(corev1.PodRunning, corev1.ContainerStatus{State: running, Started: ptr.To(false), RestartCount: 3})},
		"runs, not Ready":           {status: status(corev1.PodRunning, corev1.ContainerStatus{State: running, Started: ptr.To(true)})},
		"Ready":                     {status: ready},
		"on the target revision": {status: down, change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.Labels[appsv1.ControllerRevisionHashLabelKey] = "new"
		}},
		"of another owner":         {status: down, change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.OwnerReferences = nil }},
		"template not applied yet": {status: down, change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.Generation = 2 }},
		"rollout halted by hand": {status: down, change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) {
			sts.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			labels := map[string]string{"app": "fe"}
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-fe", Namespace: "test", UID: "sts", Generation: 1},
				Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3)), Selector: &metav1.LabelSelector{MatchLabels: labels},
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "meta"}}}},
				Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, Replicas: 3, CurrentRevision: "old", UpdateRevision: "new"}}
			sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: "fe", VolumeMounts: []corev1.VolumeMount{{Name: "meta", MountPath: metaPath}}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "d-fe-0", Namespace: "test", UID: "pod",
				Labels:          map[string]string{"app": "fe", appsv1.ControllerRevisionHashLabelKey: "old"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: tc.status}
			if tc.change != nil {
				tc.change(sts, pod)
			}
			api := fake.NewClientBuilder().WithObjects(sts, pod).Build()
			d := &SubDefaultController{K8sclient: api, K8srecorder: record.NewFakeRecorder(10)}
			if err := d.ReplaceFailedFEs(context.Background(), api, sts, "d-fe", metaPath); err != nil {
				t.Fatal(err)
			}
			err := api.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
			if got := apierrors.IsNotFound(err); got != tc.goes {
				t.Errorf("replaced: %v, want %v (%v)", got, tc.goes, err)
			}
		})
	}
}
