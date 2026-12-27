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
	"reflect"
	"slices"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// watchClaimDeletion reconciles a cluster when a PVC of its Pods is deleted. That
// changes nothing else in the cluster while the Pod still uses the PVC, but the
// status has to say that its data are lost when the Pod stops. cluster returns
// the name of the cluster from the labels of the PVC.
func watchClaimDeletion(b *ctrl.Builder, cluster func(labels map[string]string) string) *ctrl.Builder {
	return b.Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, pvc client.Object) []reconcile.Request {
		name := cluster(pvc.GetLabels())
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: pvc.GetNamespace(), Name: name}}}
	}), builder.WithPredicates(claimDeletion))
}

var claimDeletion = predicate.Funcs{
	CreateFunc: func(event.CreateEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
	},
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// The labels of a DorisCluster's PVC name its StatefulSet, <cluster>-<component>.
func dorisClusterOfClaim(labels map[string]string) string {
	component := labels[v1.ComponentLabelKey]
	name, found := strings.CutSuffix(labels[v1.OwnerReference], "-"+component)
	if component == "" || !found {
		return ""
	}
	return name
}

func disaggregatedClusterOfClaim(labels map[string]string) string {
	return labels[dv1.DorisDisaggregatedClusterName]
}

func disAggregatedInconsistentStatus(ests *dv1.DorisDisaggregatedClusterStatus, ddc *dv1.DorisDisaggregatedCluster) bool {
	return reflect.DeepEqual(ests, &ddc.Status)
}

// Each pass rebuilds the component conditions. Only a phase change
// starts a new transition time.
func keepTransitionTimes(status *v1.DorisClusterStatus, stored *v1.DorisClusterStatus) {
	keepTransitionTime(status.FEStatus, stored.FEStatus)
	keepTransitionTime(status.BEStatus, stored.BEStatus)
	if status.CnStatus != nil && stored.CnStatus != nil {
		keepTransitionTime(&status.CnStatus.ComponentStatus, &stored.CnStatus.ComponentStatus)
	}
	keepTransitionTime(status.BrokerStatus, stored.BrokerStatus)
}

func keepTransitionTime(status *v1.ComponentStatus, stored *v1.ComponentStatus) {
	if status == nil || stored == nil || status.ComponentCondition.Phase != stored.ComponentCondition.Phase {
		return
	}
	status.ComponentCondition.LastTransitionTime = stored.ComponentCondition.LastTransitionTime
}

// Compare the whole status, including the configuration hashes used to
// trigger restarts. Pod list order is incidental. Both inputs are private
// copies for this status update.
func sameDorisClusterStatus(desired, stored *v1.DorisClusterStatus) bool {
	sortMembers := func(c *v1.ComponentStatus) {
		if c == nil {
			return
		}
		slices.Sort(c.CreatingMembers)
		slices.Sort(c.RunningMembers)
		slices.Sort(c.FailedMembers)
	}
	for _, status := range []*v1.DorisClusterStatus{desired, stored} {
		sortMembers(status.FEStatus)
		sortMembers(status.BEStatus)
		if status.CnStatus != nil {
			sortMembers(&status.CnStatus.ComponentStatus)
		}
		sortMembers(status.BrokerStatus)
	}
	return equality.Semantic.DeepEqual(desired, stored)
}
