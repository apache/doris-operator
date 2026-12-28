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

package computegroups

import (
	"context"
	"fmt"
	"strings"
	"time"

	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Operator 26.0.1 did not always finish a scale-in with decommission. If the user
// took it back, the pods are ready, but Doris has retired their backends and gives
// them no work. Doris cannot take that back: such a backend works again only after
// it has left Doris and its container has started anew.

// mayHaveRetired is true for a settled compute group until the Operator has seen
// once that all its backends work.
func (dcgs *DisaggregatedComputeGroupsController) mayHaveRetired(est *appv1.StatefulSet) bool {
	replicas := *est.Spec.Replicas
	if dcgs.nextLook == nil || replicas == 0 || est.Status.ReadyReplicas != replicas || est.Status.Replicas != replicas || hasGracefulAction(est) {
		return false
	}
	next, found := dcgs.nextLook.Load(est.UID)
	return !found || time.Now().After(next.(time.Time))
}

// rejoin makes the retired backends that the group keeps the targets of a new
// action.
func (a *decommissionAction) rejoin(snapshot *decommissionSnapshot) {
	for ordinal := range a.Replicas {
		if status := snapshot.Nodes[ordinal].Status; status == ms.Decommissioning || status == ms.Decommissioned {
			a.Targets = append(a.Targets, decommissionTarget{Ordinal: ordinal, Phase: decommissionPrepared})
		}
	}
	a.Rejoin = len(a.Targets) != 0
	if a.alone(snapshot) {
		// The other half serves meanwhile, and then hands over to these.
		a.Targets = a.Targets[:min(len(a.Targets), max(1, int(a.FromReplicas)/2))]
	}
}

// alone reports whether Doris has retired the whole group, so that no backend can
// take over the work of the targets.
func (a *decommissionAction) alone(snapshot *decommissionSnapshot) bool {
	return a.Rejoin && !snapshot.running(a.FromReplicas)
}

// pods returns the names of the pods of the targets.
func (a *decommissionAction) pods(sts string) string {
	var names []string
	for _, target := range a.Targets {
		names = append(names, fmt.Sprintf("%s-%d", sts, target.Ordinal))
	}
	return strings.Join(names, ", ")
}

// restartRetired deletes each pod whose backend has left Doris, once. It returns
// true when none of them is left.
func (dcgs *DisaggregatedComputeGroupsController) restartRetired(ctx context.Context, est *appv1.StatefulSet, action *decommissionAction, snapshot *decommissionSnapshot, save func() error) (bool, error) {
	done := true
	for i := range action.Targets {
		target := &action.Targets[i]
		if _, joined := snapshot.Nodes[target.Ordinal]; joined {
			continue
		}
		var pod corev1.Pod
		err := dcgs.K8sclient.Get(ctx, client.ObjectKey{Namespace: est.Namespace, Name: fmt.Sprintf("%s-%d", est.Name, target.Ordinal)}, &pod)
		if client.IgnoreNotFound(err) != nil {
			return false, err
		}
		if err != nil || target.StoppedPod != "" && target.StoppedPod != pod.UID {
			continue // The next pod joins when it starts.
		}
		done = false
		if target.StoppedPod == "" {
			target.StoppedPod = pod.UID
			if err := save(); err != nil {
				return false, err
			}
		}
		if err := dcgs.K8sclient.Delete(ctx, &pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return done, nil
}
