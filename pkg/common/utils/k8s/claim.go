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

package k8s

import (
	"context"
	"fmt"
	"slices"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClaimUsers returns the Pods that use a claim. A Pod without a node cannot have
// mounted it, and does not keep Kubernetes from deleting it.
func ClaimUsers(ctx context.Context, reader client.Reader, claim *corev1.PersistentVolumeClaim, scheduledOnly bool) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(claim.Namespace)); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return (scheduledOnly && pod.Spec.NodeName == "") || !PodUsesClaim(&pod, claim.Name)
	}), nil
}

func PodUsesClaim(pod *corev1.Pod, claim string) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim
	})
}

// WaitClaimDeletion returns the error of a StatefulSet whose claim for the Pod at
// ordinal is being deleted. Kubernetes keeps the claim and its data while a Pod
// uses it. If the live StatefulSet keeps this Pod, the user decides when it stops.
func WaitClaimDeletion(ctx context.Context, reader client.Reader, claim *corev1.PersistentVolumeClaim, live *appv1.StatefulSet, ordinal int32) error {
	users, err := ClaimUsers(ctx, reader, claim, true)
	if err != nil {
		return err
	}
	if len(users) == 0 {
		return condition.Wait("WaitPVCDeletion", fmt.Errorf("waiting for deletion of PVC %s/%s", claim.Namespace, claim.Name))
	}
	if live != nil && ordinal < ptr.Deref(live.Spec.Replicas, 1) {
		name := fmt.Sprintf("%s-%d", live.Name, ordinal)
		if slices.ContainsFunc(users, func(pod corev1.Pod) bool { return pod.Name == name && pod.DeletionTimestamp == nil }) {
			return condition.Block(condition.ReasonPVCDeleted, fmt.Errorf("PVC %s/%s was deleted, and only the running Pod %s still keeps its volume. The data on it are lost when this Pod stops. "+
				"Save the data that you need, then delete the Pod: it starts again with a new, empty volume. Other changes of this component wait until then", claim.Namespace, claim.Name, name))
		}
	}
	return condition.Wait("WaitPVCDeletion", fmt.Errorf("waiting for deletion of PVC %s/%s, which Pod %s still uses", claim.Namespace, claim.Name, users[0].Name))
}
