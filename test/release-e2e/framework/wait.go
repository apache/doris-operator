//go:build release_e2e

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

package framework

import (
	"context"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
)

const poll = 2 * time.Second

// clusterState is what the tests read from both kinds of clusters.
type clusterState struct {
	name       string
	generation int64
	conditions []metav1.Condition
}

func (f *Framework) clusters(ctx context.Context, namespace string) ([]clusterState, error) {
	var states []clusterState
	dcrs := &dorisv1.DorisClusterList{}
	if err := f.Client.List(ctx, dcrs, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	for _, c := range dcrs.Items {
		states = append(states, clusterState{c.Name, c.Generation, c.Status.Conditions})
	}
	ddcs := &dv1.DorisDisaggregatedClusterList{}
	if err := f.Client.List(ctx, ddcs, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	for _, c := range ddcs.Items {
		states = append(states, clusterState{c.Name, c.Generation, c.Status.Conditions})
	}
	return states, nil
}

// workloadsPending lists the StatefulSets that do not yet run their newest
// template with every replica ready.
func (f *Framework) workloadsPending(ctx context.Context, namespace string) ([]string, error) {
	sets := &appsv1.StatefulSetList{}
	if err := f.Client.List(ctx, sets, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	if len(sets.Items) == 0 {
		return []string{"no StatefulSet yet"}, nil
	}
	var pending []string
	for _, set := range sets.Items {
		want, status := int32(1), set.Status
		if set.Spec.Replicas != nil {
			want = *set.Spec.Replicas
		}
		if status.ObservedGeneration < set.Generation || status.Replicas != want || status.ReadyReplicas != want || status.UpdatedReplicas != want {
			pending = append(pending, fmt.Sprintf("%s: want %d, have %d, ready %d, updated %d", set.Name, want, status.Replicas, status.ReadyReplicas, status.UpdatedReplicas))
		}
	}
	return pending, nil
}

// WaitWorkloads waits until every StatefulSet of a namespace is up to date and
// ready. Use it while an Operator without the Reconciled condition is in charge.
func (f *Framework) WaitWorkloads(ctx context.Context, namespace string, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) { return f.workloadsPending(ctx, namespace) }).
		WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "StatefulSets in %s", namespace)
}

// WaitReconciled waits until the StatefulSets are ready and every cluster
// reports Reconciled for its newest generation.
func (f *Framework) WaitReconciled(ctx context.Context, namespace string, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		pending, err := f.workloadsPending(ctx, namespace)
		if err != nil {
			return nil, err
		}
		clusters, err := f.clusters(ctx, namespace)
		if err != nil {
			return nil, err
		}
		for _, c := range clusters {
			state := meta.FindStatusCondition(c.conditions, condition.Reconciled)
			switch {
			case state == nil:
				pending = append(pending, c.name+": no Reconciled condition yet")
			case state.Status != metav1.ConditionTrue || state.ObservedGeneration != c.generation:
				pending = append(pending, fmt.Sprintf("%s: %s=%s for generation %d of %d, %s: %s", c.name, state.Type, state.Status, state.ObservedGeneration, c.generation, state.Reason, state.Message))
			}
		}
		return pending, nil
	}).WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "clusters in %s", namespace)
}

// WaitRollout waits until the clusters with separate storage in a namespace say
// that the newest generation runs everywhere.
func (f *Framework) WaitRollout(ctx context.Context, namespace string, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		clusters, err := f.clusters(ctx, namespace)
		var pending []string
		for _, c := range clusters {
			state := meta.FindStatusCondition(c.conditions, condition.RolloutComplete)
			if state == nil || state.Status != metav1.ConditionTrue || state.ObservedGeneration != c.generation {
				pending = append(pending, fmt.Sprintf("%s: %+v", c.name, state))
			}
		}
		return pending, err
	}).WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "rollouts in %s", namespace)
}

// Conditions returns what the clusters of a namespace say about themselves, one line for each condition.
func (f *Framework) Conditions(ctx context.Context, namespace string) []string {
	GinkgoHelper()
	clusters, err := f.clusters(ctx, namespace)
	Expect(err).NotTo(HaveOccurred())
	var lines []string
	for _, c := range clusters {
		for _, state := range c.conditions {
			lines = append(lines, fmt.Sprintf("%s: %s=%s %s: %s", c.name, state.Type, state.Status, state.Reason, state.Message))
		}
	}
	return lines
}

// WaitReason waits until a condition of a cluster in the namespace has the reason, or one of the others.
func (f *Framework) WaitReason(ctx context.Context, namespace, conditionType, reason string, timeout time.Duration, others ...string) metav1.Condition {
	GinkgoHelper()
	var found metav1.Condition
	Eventually(ctx, func() ([]string, error) {
		clusters, err := f.clusters(ctx, namespace)
		var have []string
		for _, c := range clusters {
			if state := meta.FindStatusCondition(c.conditions, conditionType); state != nil {
				have = append(have, state.Reason)
				if state.Reason == reason || slices.Contains(others, state.Reason) {
					found = *state
				}
			}
		}
		return have, err
	}).WithTimeout(timeout).WithPolling(poll).Should(ContainElement(BeElementOf(append(others, reason))), "condition %s in %s", conditionType, namespace)
	return found
}

// Events returns what the Operator has reported with a reason in a namespace, as "cluster: message".
func (f *Framework) Events(ctx context.Context, namespace, reason string) ([]string, error) {
	events := &corev1.EventList{}
	if err := f.Client.List(ctx, events, client.InNamespace(namespace), client.MatchingFields{"reason": reason}); err != nil {
		return nil, err
	}
	var found []string
	for _, event := range events.Items {
		found = append(found, event.InvolvedObject.Name+": "+event.Message)
	}
	return found, nil
}

// WaitEvent waits until the Operator reports the reason for a cluster.
func (f *Framework) WaitEvent(ctx context.Context, t Target, reason string, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) { return f.Events(ctx, t.Namespace, reason) }).
		WithTimeout(timeout).WithPolling(poll).Should(ContainElement(HavePrefix(t.Name+": ")), "event %s", reason)
}

// WaitImage waits until every Doris container of a namespace runs the version.
func (f *Framework) WaitImage(ctx context.Context, namespace, version string, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		pods := &corev1.PodList{}
		if err := f.Client.List(ctx, pods, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
		var other []string
		for _, pod := range pods.Items {
			if pod.Labels[loadLabel] != "" {
				continue
			}
			for _, container := range pod.Spec.Containers {
				for _, component := range []string{"fe", "be", "ms"} {
					if hasTagPrefix(container.Image, component+"-") && container.Image != f.Image(component, version) {
						other = append(other, pod.Name+" runs "+container.Image)
					}
				}
			}
		}
		return other, nil
	}).WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "Doris %s in %s", version, namespace)
}
