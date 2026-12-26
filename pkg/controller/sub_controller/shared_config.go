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
	"crypto/sha256"
	"encoding/json"
	"fmt"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PublishSharedConfig isolates the running workload from rejected edits of
// the original ConfigMap. Kubelet projects edits even if the Operator never
// updates the StatefulSet. Keep one validated copy per mount layout, so a
// previous revision never sees configuration validated for different mounts.
// Ordinary settings can still change without forcing a rollout.
func (d *SubDefaultController) PublishSharedConfig(ctx context.Context, dc *v1.DorisCluster, st *apps.StatefulSet, role v1.ComponentType, source *core.ConfigMap) error {
	if source == nil || !resource.HasSharedVolume(dc, role) {
		return nil
	}
	var live apps.StatefulSet
	if err := d.K8sclient.Get(ctx, client.ObjectKeyFromObject(st), &live); err == nil {
		// Preserve the legacy reference through upgrades and replica-only
		// changes. Adopt the copy on the next planned Pod template change.
		// Include the spread-rule compatibility decision made at apply time.
		// Otherwise the new selector and copy would force each other to roll.
		// Only a difference in the Pod template replaces Pods.
		candidate := st.DeepCopy()
		candidate.Labels, candidate.Spec.UpdateStrategy = live.Labels, live.Spec.UpdateStrategy
		resource.PreserveLegacySpread(candidate, &live, v1.ComponentLabelKey)
		if resource.StatefulSetDeepEqual(candidate, &live, true) {
			d.warnShared(dc, fmt.Sprintf("%s: legacy Pods still read %s directly. Use an immutable ConfigMap until the next planned rollout", st.Name, source.Name))
			return nil
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	pod := &st.Spec.Template.Spec
	mounts, err := json.Marshal(pod.Containers[0].VolumeMounts)
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s", dc.UID, role, source.Name, mounts)))
	name := fmt.Sprintf("doris-storage-config-%x", digest[:12])
	validated := &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: st.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1.GroupVersion.String(), Kind: "DorisCluster", Name: dc.Name,
				UID: dc.UID, Controller: ptr.To(true),
			}},
		},
		Data: source.Data, BinaryData: source.BinaryData,
	}
	var current core.ConfigMap
	err = d.K8sclient.Get(ctx, client.ObjectKeyFromObject(validated), &current)
	switch {
	case apierrors.IsNotFound(err):
		err = d.K8sclient.Create(ctx, validated)
	case err != nil:
		return err
	case !metav1.IsControlledBy(&current, dc) || current.DeletionTimestamp != nil:
		return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("cannot publish validated configuration for %s: ConfigMap %q is terminating or belongs to another owner", st.Name, name))
	case !equality.Semantic.DeepEqual(current.Data, validated.Data) || !equality.Semantic.DeepEqual(current.BinaryData, validated.BinaryData):
		current.Data, current.BinaryData = validated.Data, validated.BinaryData
		err = d.K8sclient.Update(ctx, &current)
	}
	if err != nil {
		return err
	}
	for i := range pod.Volumes {
		v := &pod.Volumes[i]
		if v.ConfigMap != nil && v.Name == source.Name && v.ConfigMap.Name == source.Name {
			v.ConfigMap.Name = name
			return nil
		}
	}
	return fmt.Errorf("core ConfigMap volume %q missing from %s", source.Name, st.Name)
}
