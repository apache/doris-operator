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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	appv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// keepsWorkloads reports whether only the cluster resource is being deleted,
// with "kubectl delete --cascade=orphan". Its workloads must keep running.
func keepsWorkloads(cluster client.Object) bool {
	return !cluster.GetDeletionTimestamp().IsZero() && controllerutil.ContainsFinalizer(cluster, metav1.FinalizerOrphanDependents)
}

// adoptOwnerless makes cluster the owner of its objects that lost their owner.
// If it returns true, the caller stops and reconciles again: the later steps
// depend on the StatefulSets that the cluster owns.
func adoptOwnerless(ctx context.Context, c client.Client, recorder record.EventRecorder, cluster client.Object) (bool, error) {
	label, lists := dv1.DorisDisaggregatedClusterName, []client.ObjectList{&appv1.StatefulSetList{}, &corev1.ServiceList{}}
	if _, ok := cluster.(*dorisv1.DorisCluster); ok {
		label, lists = dorisv1.OwnerReference, append(lists, &autoscalingv2.HorizontalPodAutoscalerList{})
	}
	var adopted []string
	var failed error
	conflict := false
	for _, list := range lists {
		if err := c.List(ctx, list, client.InNamespace(cluster.GetNamespace()), client.MatchingLabels{label: cluster.GetName()}); err != nil {
			return false, err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			live := item.(client.Object)
			if !k8s.LostOwner(cluster, live) {
				return nil
			}
			kind, err := c.GroupVersionKindFor(live)
			if err != nil {
				return err
			}
			child := live.DeepCopyObject().(client.Object)
			child.SetOwnerReferences([]metav1.OwnerReference{resource.GetOwnerReference(cluster)})
			// The elasticity engine of the former cluster, which had another
			// UID, does not hold the replicas any more.
			if annotations := child.GetAnnotations(); !strings.HasPrefix(annotations[scaling.Marker], string(cluster.GetUID())+"/") {
				delete(annotations, scaling.Marker)
			}
			name := kind.Kind + " " + child.GetName()
			err = c.Patch(ctx, child, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}))
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				conflict = true
			} else if err != nil {
				failed = errors.Join(failed, fmt.Errorf("adopt %s: %w", name, err))
			} else {
				adopted = append(adopted, name)
			}
			return nil
		}); err != nil {
			return false, err
		}
	}
	if len(adopted) != 0 {
		recorder.Eventf(cluster, corev1.EventTypeNormal, "OwnerRestored", "Manages these objects of the cluster again, which had no owner: %s", strings.Join(adopted, ", "))
	}
	return conflict || len(adopted) != 0, failed
}
