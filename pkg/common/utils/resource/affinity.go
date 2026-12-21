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

package resource

import (
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	spreadWeight = 20
	// Keep BE placement relative to FE weaker than spreading BE replicas.
	fePlacementWeight = 15
)

func preferredTerm(key, value string, scope map[string]string, weight int32) corev1.WeightedPodAffinityTerm {
	return corev1.WeightedPodAffinityTerm{
		Weight: weight,
		PodAffinityTerm: corev1.PodAffinityTerm{
			TopologyKey: NODE_TOPOLOGYKEY,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels:      scope,
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: metav1.LabelSelectorOpIn, Values: []string{value}}},
			},
		},
	}
}

func withSpread(user *corev1.Affinity, term corev1.WeightedPodAffinityTerm) *corev1.Affinity {
	result := user.DeepCopy()
	if result == nil {
		result = &corev1.Affinity{}
	}
	if result.PodAntiAffinity == nil {
		result.PodAntiAffinity = &corev1.PodAntiAffinity{}
	}
	anti := result.PodAntiAffinity
	anti.PreferredDuringSchedulingIgnoredDuringExecution = append([]corev1.WeightedPodAffinityTerm{term}, anti.PreferredDuringSchedulingIgnoredDuringExecution...)
	return result
}

func ClusterAffinity(cluster *v1.DorisCluster, component v1.ComponentType, user *corev1.Affinity) *corev1.Affinity {
	term := func(target v1.ComponentType, weight int32) corev1.WeightedPodAffinityTerm {
		return preferredTerm(v1.ComponentLabelKey, string(target), map[string]string{v1.DorisClusterLabelKey: cluster.Name}, weight)
	}
	result := withSpread(user, term(component, spreadWeight))
	var attract corev1.WeightedPodAffinityTerm
	switch {
	case component == v1.Component_BE:
		if !cluster.Spec.BeSpec.EnableFeAffinity {
			anti := result.PodAntiAffinity
			anti.PreferredDuringSchedulingIgnoredDuringExecution = append(anti.PreferredDuringSchedulingIgnoredDuringExecution, term(v1.Component_FE, fePlacementWeight))
			return result
		}
		attract = term(v1.Component_FE, fePlacementWeight)
	case component == v1.Component_Broker && cluster.Spec.BrokerSpec.KickOffAffinityBe:
		attract = term(v1.Component_BE, spreadWeight)
	default:
		return result
	}
	if result.PodAffinity == nil {
		result.PodAffinity = &corev1.PodAffinity{}
	}
	pos := result.PodAffinity
	pos.PreferredDuringSchedulingIgnoredDuringExecution = append(pos.PreferredDuringSchedulingIgnoredDuringExecution, attract)
	return result
}

func ComputeGroupAffinity(cluster, group string, user *corev1.Affinity) *corev1.Affinity {
	return withSpread(user, preferredTerm(dv1.DorisDisaggregatedComputeGroupUniqueId, group, map[string]string{dv1.DorisDisaggregatedClusterName: cluster}, spreadWeight))
}

// Disaggregated FE and MS already spread across the whole cluster.
func DisaggregatedAffinity(cluster string, user *corev1.Affinity) *corev1.Affinity {
	return withSpread(user, preferredTerm(dv1.DorisDisaggregatedClusterName, cluster, nil, spreadWeight))
}

// legacyAffinity reconstructs only the built-in terms at their original
// positions. User terms in between must still match the live template.
func legacyAffinity(template *corev1.PodTemplateSpec) bool {
	a := template.Spec.Affinity
	if a == nil || a.PodAntiAffinity == nil {
		return false
	}
	anti := a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(anti) == 0 {
		return false
	}
	key, value, scope := v1.ComponentLabelKey, template.Labels[v1.ComponentLabelKey], v1.DorisClusterLabelKey
	if group := template.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId]; group != "" && template.Labels[dv1.DorisDisaggregatedClusterName] != "" {
		key, value, scope = dv1.DorisDisaggregatedComputeGroupUniqueId, group, dv1.DorisDisaggregatedClusterName
	}
	cluster := template.Labels[scope]
	scoped := func(role string, weight int32) corev1.WeightedPodAffinityTerm {
		return preferredTerm(key, role, map[string]string{scope: cluster}, weight)
	}
	if cluster == "" || value == "" || !equality.Semantic.DeepEqual(anti[0], scoped(value, spreadWeight)) {
		return false
	}
	anti[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
	if key != v1.ComponentLabelKey {
		return true
	}
	role := v1.ComponentType(value)
	if role == v1.Component_BE && len(anti) > 1 && equality.Semantic.DeepEqual(anti[len(anti)-1], scoped(string(v1.Component_FE), fePlacementWeight)) {
		// The old rule accidentally used the topology key as a Pod label.
		last := &anti[len(anti)-1]
		last.Weight = 80
		last.PodAffinityTerm.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{NODE_TOPOLOGYKEY: string(v1.Component_FE)}}
	} else if a.PodAffinity != nil {
		pos := a.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if len(pos) > 0 {
			last := &pos[len(pos)-1]
			if (role == v1.Component_BE && equality.Semantic.DeepEqual(*last, scoped(string(v1.Component_FE), fePlacementWeight))) ||
				(role == v1.Component_Broker && equality.Semantic.DeepEqual(*last, scoped(string(v1.Component_BE), spreadWeight))) {
				last.PodAffinityTerm.LabelSelector.MatchLabels = nil
			}
		}
	}
	return true
}
