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
	"fmt"
	"maps"
	"time"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	apps "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const CoreConfigHashAnnotation = "doris.apache.org/core-config-hash"

// PrepareRestart uses the same parsed configuration as the Pod builder. The
// template records what the StatefulSet was asked to run, even if the status
// write failed or the Operator restarted after applying it.
func (d *SubDefaultController) PrepareRestart(ctx context.Context, cluster *v1.DorisCluster, component v1.ComponentType, old v1.ComponentStatus, config map[string]interface{}, desired *apps.StatefulSet) error {
	status := cluster.GetComponentStatus(component)
	template := &desired.Spec.Template.ObjectMeta
	// The builder can share the user's annotations map with the CR.
	template.Annotations = maps.Clone(template.Annotations)
	manualKey := v1.GetRestartAnnotationKey(component)
	if at := cluster.Annotations[manualKey]; at != "" && old.ComponentCondition.Phase == v1.Available && d.validRestartTime(cluster, component, at) {
		metav1.SetMetaDataAnnotation(template, manualKey, at)
		status.ComponentCondition.Phase = v1.Restarting
	}

	hash := coreConfigHash(cluster, component, config)
	if hash == "" || !cluster.Spec.EnableRestartWhenConfigChange {
		status.CoreConfigMapHashValue = hash
		return nil
	}

	live, err := k8s.GetStatefulSet(ctx, d.K8sclient, desired.Namespace, desired.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		if err := k8s.ValidateResourceOwner(cluster, live); err != nil {
			return err
		}
		current := live.Spec.Template.Annotations[CoreConfigHashAnnotation]
		if current == "" {
			// Legacy workloads have only the status baseline. Do not roll
			// every component just to add an annotation on Operator upgrade.
			current = old.CoreConfigMapHashValue
			if current == "" || current == hash {
				status.CoreConfigMapHashValue = hash
				return nil
			}
		}
		if current != hash {
			if !configRolloutComplete(live) {
				// Held components retain their stored status. Retry from the
				// latest ConfigMap, coalescing changes during this rollout.
				return condition.Wait(condition.ReasonWaitConfigRollout, fmt.Errorf("waiting for %s to finish its current rollout before applying the next configuration", live.Name))
			}
			status.ComponentCondition.Phase = v1.Restarting
		}
	}
	metav1.SetMetaDataAnnotation(template, CoreConfigHashAnnotation, hash)
	status.CoreConfigMapHashValue = hash
	return nil
}

// Native DorisCluster components use RollingUpdate. Ready replicas alone
// can all belong to the previous generation just after a template patch.
func configRolloutComplete(st *apps.StatefulSet) bool {
	replicas := ptr.Deref(st.Spec.Replicas, int32(1))
	return st.Status.ObservedGeneration >= st.Generation &&
		st.Status.ReadyReplicas == replicas && st.Status.UpdatedReplicas == replicas &&
		(replicas == 0 || st.Status.CurrentRevision == st.Status.UpdateRevision)
}

func (d *SubDefaultController) validRestartTime(cluster *v1.DorisCluster, component v1.ComponentType, at string) bool {
	parsed, err := time.Parse(time.RFC3339, at)
	if err != nil || parsed.Before(time.Now().Add(-10*time.Minute)) {
		d.K8srecorder.Eventf(cluster, string(EventWarning), string(RestartTimeInvalid), "%s restartedAt must be an RFC3339 time no earlier than ten minutes ago", component)
		return false
	}
	return true
}

// ClassifyConfigPods also checks the target revision. All old Pods can still
// be Ready and carry identical annotations just after a template update.
func (d *SubDefaultController) ClassifyConfigPods(cluster *v1.DorisCluster, component v1.ComponentType, replicas int32) error {
	status := cluster.GetComponentStatus(component)
	if err := d.ClassifyPodsByStatus(cluster.Namespace, status, v1.GenerateStatefulSetSelector(cluster, component), replicas, component); err != nil {
		return err
	}
	if !cluster.Spec.EnableRestartWhenConfigChange || status.CoreConfigMapHashValue == "" || status.ComponentCondition.Phase != v1.Available {
		return nil
	}
	live, err := k8s.GetStatefulSet(context.Background(), d.K8sclient, cluster.Namespace, v1.GenerateComponentStatefulSetName(cluster, component))
	if err != nil {
		return err
	}
	if current := live.Spec.Template.Annotations[CoreConfigHashAnnotation]; current != "" && (current != status.CoreConfigMapHashValue || !configRolloutComplete(live)) {
		status.ComponentCondition.Phase = v1.Restarting
	}
	return nil
}
