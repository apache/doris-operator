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
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type claimAttachment struct {
	claim     *corev1.PersistentVolumeClaim
	ordinal   int32
	mount     corev1.VolumeMount
	dedicated bool
	exclusive bool
	pod       *corev1.Pod
}

type migrationInventory struct {
	claims       []claimAttachment
	first, count int32
	// all holds every claim of the namespace by name. It is nil if the component
	// has no persistent mount.
	all map[string]*corev1.PersistentVolumeClaim
}

func (i migrationInventory) active(ordinal int32) bool {
	return ordinal >= i.first && ordinal-i.first < i.count
}

func (a claimAttachment) key() string {
	return fmt.Sprintf("%s/%d/%s", a.claim.Name, a.ordinal, a.mount.Name)
}

// The runtime configuration store is a per-Pod subdirectory of another
// writable persistent mount, so the parent mount already covers it. It is
// added after identity preparation and must not count as a mount change.
func writableVolumeMounts(st *appsv1.StatefulSet, main *corev1.Container) []corev1.VolumeMount {
	var mounts []corev1.VolumeMount
	for _, mount := range main.VolumeMounts {
		if !mount.ReadOnly && persistent(st, mount.Name) && path.Clean(mount.MountPath) != runtimeconfig.RuntimeDir {
			mounts = append(mounts, mount)
		}
	}
	return mounts
}

// Inventory includes retained claims outside the requested replicas. Their
// presence must not be mistaken for a fresh StatefulSet or fresh scale-up.
func inventoryVolumes(ctx context.Context, c client.Reader, st, old *appsv1.StatefulSet, mounts []corev1.VolumeMount) (migrationInventory, error) {
	first, count := statefulOrdinals(st)
	inventory := migrationInventory{first: first, count: count}
	if len(mounts) == 0 {
		return inventory, nil
	}
	var pvcList corev1.PersistentVolumeClaimList
	if err := c.List(ctx, &pvcList, client.InNamespace(st.Namespace)); err != nil {
		return inventory, fmt.Errorf("list PVCs for %s: %w", st.Name, err)
	}
	pvcByName := make(map[string]*corev1.PersistentVolumeClaim, len(pvcList.Items))
	for i := range pvcList.Items {
		pvc := &pvcList.Items[i]
		pvcByName[pvc.Name] = pvc
	}
	inventory.all = pvcByName
	var podList corev1.PodList
	if err := c.List(ctx, &podList, client.InNamespace(st.Namespace)); err != nil {
		return inventory, fmt.Errorf("list Pods for %s: %w", st.Name, err)
	}
	ownedPods := make(map[int32]*corev1.Pod)
	foreignClaims := make(map[string]bool)
	for i := range podList.Items {
		pod := &podList.Items[i]
		if old != nil && old.UID != "" && metav1.IsControlledBy(pod, old) {
			if index, ok := objectOrdinal(pod.Name, st.Name+"-"); ok {
				ownedPods[index] = pod
				continue
			}
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil {
				foreignClaims[volume.PersistentVolumeClaim.ClaimName] = true
			}
		}
	}
	for _, mount := range mounts {
		if templateClaim(st, mount.Name) {
			prefix := resource.BuildPVCName(st.Name, "", mount.Name)
			for ordinal, pod := range ownedPods {
				claimName := prefix + strconv.FormatInt(int64(ordinal), 10)
				for _, volume := range pod.Spec.Volumes {
					// A Pod without a node waits until its claim exists again.
					if volume.Name == mount.Name && volume.PersistentVolumeClaim != nil && pod.Spec.NodeName != "" &&
						volume.PersistentVolumeClaim.ClaimName == claimName && pvcByName[claimName] == nil {
						return inventory, fmt.Errorf("PVC %s referenced by existing Pod %s is missing", claimName, pod.Name)
					}
				}
			}
			for claimName, pvc := range pvcByName {
				if ordinal, ok := objectOrdinal(claimName, prefix); ok {
					inventory.claims = append(inventory.claims, claimAttachment{
						claim: pvc, ordinal: ordinal, mount: mount, pod: ownedPods[ordinal], dedicated: true,
						exclusive: !foreignClaims[claimName] && mount.SubPath == "" && mount.SubPathExpr == "" && isExclusive(pvc),
					})
				}
			}
			continue
		}
		for _, volume := range st.Spec.Template.Spec.Volumes {
			if volume.Name != mount.Name || volume.PersistentVolumeClaim == nil {
				continue
			}
			pvc := pvcByName[volume.PersistentVolumeClaim.ClaimName]
			if pvc == nil {
				return inventory, fmt.Errorf("external PVC %s is missing", volume.PersistentVolumeClaim.ClaimName)
			}
			for ordinal := inventory.first; ordinal-inventory.first < inventory.count; ordinal++ {
				inventory.claims = append(inventory.claims, claimAttachment{claim: pvc, ordinal: ordinal, mount: mount, pod: ownedPods[ordinal]})
			}
		}
	}
	slices.SortFunc(inventory.claims, func(a, b claimAttachment) int { return strings.Compare(a.key(), b.key()) })
	return inventory, nil
}

func statefulOrdinals(st *appsv1.StatefulSet) (first, count int32) {
	if st.Spec.Ordinals != nil {
		first = st.Spec.Ordinals.Start
	}
	return first, ptr.Deref(st.Spec.Replicas, 1)
}

func objectOrdinal(name, prefix string) (int32, bool) {
	ordinal, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return 0, false
	}
	index, err := strconv.ParseInt(ordinal, 10, 32)
	return int32(index), err == nil && index >= 0 && strconv.FormatInt(index, 10) == ordinal
}

func isExclusive(pvc *corev1.PersistentVolumeClaim) bool {
	return len(pvc.Spec.AccessModes) == 1 &&
		(pvc.Spec.AccessModes[0] == corev1.ReadWriteOnce || pvc.Spec.AccessModes[0] == corev1.ReadWriteOncePod)
}

func (a claimAttachment) mountedByPod() bool {
	if a.pod == nil {
		return false
	}
	for _, volume := range a.pod.Spec.Volumes {
		if volume.Name == a.mount.Name && volume.PersistentVolumeClaim != nil &&
			volume.PersistentVolumeClaim.ClaimName == a.claim.Name {
			return true
		}
	}
	return false
}

// scheduled reports whether the Pod can have mounted the claim, which it cannot
// before it has a node.
func (a claimAttachment) scheduled() bool {
	return a.mountedByPod() && a.pod.Spec.NodeName != ""
}

// used reports whether a Pod of the current revision works with the claim. A Pod
// that checks its claims has to pass that check first.
func (a claimAttachment) used(old *appsv1.StatefulSet) bool {
	return old != nil && a.scheduled() &&
		(old.Status.UpdateRevision == "" || a.pod.Labels[appsv1.StatefulSetRevisionLabel] == old.Status.UpdateRevision) &&
		(findInit(&a.pod.Spec, permissionCheckName) == nil || permissionChecked(a.pod))
}

// createdFor reports whether the claim was made for this StatefulSet, by
// Kubernetes or by the Operator. A claim that is older than the cluster and its
// StatefulSet, or that someone else made, has an unknown history.
func (a claimAttachment) createdFor(owner client.Object, old *appsv1.StatefulSet) bool {
	if !a.dedicated || old == nil || old.Spec.Selector == nil {
		return false
	}
	// The StatefulSet is older if only the custom resource was created again.
	since := owner.GetCreationTimestamp()
	if old.CreationTimestamp.Before(&since) {
		since = old.CreationTimestamp
	}
	return !a.claim.CreationTimestamp.Before(&since) &&
		labels.SelectorFromSet(old.Spec.Selector.MatchLabels).Matches(labels.Set(a.claim.Labels))
}

func (a claimAttachment) record(id *identity) volumeRecord {
	return volumeRecord{UID: a.claim.UID, Claim: a.claim.Name, Ordinal: a.ordinal, Volume: a.mount.Name, Identity: id}
}

func (a claimAttachment) verified(attempt string, old *appsv1.StatefulSet) bool {
	if old == nil || !a.mountedByPod() || old.Status.UpdateRevision == "" ||
		a.pod.Labels[appsv1.StatefulSetRevisionLabel] != old.Status.UpdateRevision ||
		a.pod.Annotations[migrationAnnotation] != attempt || !a.pod.DeletionTimestamp.IsZero() {
		return false
	}
	if !slices.ContainsFunc(a.pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	}) {
		return false
	}
	return permissionChecked(a.pod)
}

func permissionChecked(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.InitContainerStatuses, func(status corev1.ContainerStatus) bool {
		t := status.State.Terminated
		return status.Name == permissionCheckName && t != nil && t.ExitCode == 0
	})
}
