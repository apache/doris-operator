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
	"slices"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PersistentMetadata reports whether the metadata of an FE outlives its Pod. The
// volume can also hold a parent of metaPath.
func PersistentMetadata(sts *appsv1.StatefulSet, metaPath string) bool {
	claims := resource.ClaimNames(sts.Spec.VolumeClaimTemplates)
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, m := range c.VolumeMounts {
			if !m.ReadOnly && slices.Contains(claims, m.Name) && resource.InsideAny(metaPath, []string{m.MountPath}) {
				return true
			}
		}
	}
	return false
}

// FEProcess is the state of the FE process of a Pod.
type FEProcess int

const (
	FENew      FEProcess = iota // it has not run in this Pod, so there is no metadata yet without a volume
	FEDown                      // it does not run
	FEStarting                  // it runs, but its port has never opened
	FEUp                        // it can vote, even if it is not Ready
)

// backoffReset is how long a container has to run until kubelet starts it again
// without a delay.
const backoffReset = 10 * time.Minute

// FEProcessOf tells the state of the FE process of a Pod. One that exits for the first
// time or after a long run is starting, because kubelet starts it again at once. A
// master exits like this when it loses the majority.
func FEProcessOf(pod *corev1.Pod) FEProcess {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		exit := c.State.Terminated
		switch {
		case c.State.Running != nil && ptr.Deref(c.Started, true):
			return FEUp
		case c.State.Running != nil,
			exit != nil && (c.RestartCount == 0 || exit.StartedAt.Unix() > 0 && exit.FinishedAt.Sub(exit.StartedAt.Time) > backoffReset):
			return FEStarting
		case exit != nil, c.RestartCount != 0, c.LastTerminationState.Terminated != nil:
			return FEDown
		}
	}
	if pod.Status.Phase == corev1.PodPending {
		return FENew
	}
	return FEDown
}

// ReplaceFailedFEs deletes the outdated FEs of a DorisCluster that are down. Kubernetes
// replaces one FE and waits until it is Ready, but this one can need the others for a
// majority. Without a persistent volume, only an FE that has never run can go.
func (d *SubDefaultController) ReplaceFailedFEs(ctx context.Context, reader client.Reader, owner client.Object, name, metaPath string) error {
	var sts appsv1.StatefulSet
	if err := reader.Get(ctx, client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}, &sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	revision := sts.Status.UpdateRevision
	if sts.Status.ObservedGeneration < sts.Generation || revision == "" || resource.RolloutPaused(&sts) {
		return nil
	}
	pods, err := podsOf(ctx, reader, &sts)
	if err != nil {
		return err
	}
	persistent := PersistentMetadata(&sts, metaPath)
	for i := range pods {
		pod := &pods[i]
		process := FEProcessOf(pod)
		if !pod.DeletionTimestamp.IsZero() || pod.Labels[appsv1.ControllerRevisionHashLabelKey] == revision || PodReadyForService(pod) ||
			process != FENew && (process != FEDown || !persistent) {
			continue
		}
		if err := d.K8sclient.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
			if err = client.IgnoreNotFound(err); err != nil {
				return err
			}
			continue
		}
		d.K8srecorder.Eventf(owner, corev1.EventTypeNormal, string(GracefulPodDeleted), "Replacing FE %s on revision %s", pod.Name, revision)
	}
	return nil
}
