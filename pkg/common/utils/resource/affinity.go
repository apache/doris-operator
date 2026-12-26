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
	"crypto/sha256"
	"encoding/json"
	"fmt"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// AffinityPolicyAnnotation is tracked on the StatefulSet, never its Pod template.
const AffinityPolicyAnnotation = "doris.apache.org/affinity-policy-version"

// AdoptAffinityPolicy records that this workload uses the current placement
// policy. Explicit user-only placement opts in even if the Pod spec happens
// to equal an older Operator's default.
func AdoptAffinityPolicy(st *appsv1.StatefulSet) {
	metav1.SetMetaDataAnnotation(&st.ObjectMeta, AffinityPolicyAnnotation, affinityPolicyStamp(st))
}

// An older controller can restore its defaults on rollback without removing
// our annotation. Bind the version to the preferred terms it actually owns.
// Use the JSON representation so omitted empty fields survive API round trips.
func affinityPolicyStamp(st *appsv1.StatefulSet) string {
	var terms []corev1.WeightedPodAffinityTerm
	if a := st.Spec.Template.Spec.Affinity; a != nil && a.PodAntiAffinity != nil && len(a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0 {
		terms = a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	}
	data, _ := json.Marshal(terms)
	return fmt.Sprintf("2:%x", sha256.Sum256(data))
}

func spreadTerm(key, value string, scope map[string]string) corev1.WeightedPodAffinityTerm {
	return corev1.WeightedPodAffinityTerm{
		Weight: 20,
		PodAffinityTerm: corev1.PodAffinityTerm{
			TopologyKey: NODE_TOPOLOGYKEY,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels:      scope,
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: metav1.LabelSelectorOpIn, Values: []string{value}}},
			},
		},
	}
}

func withSpread(user *corev1.Affinity, enabled *bool, term corev1.WeightedPodAffinityTerm) *corev1.Affinity {
	result := user.DeepCopy()
	if !ptr.Deref(enabled, true) {
		return result
	}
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

func clusterAffinity(cluster *v1.DorisCluster, component v1.ComponentType, spec *v1.BaseSpec) *corev1.Affinity {
	// The existing StatefulSet selector includes the cluster in its owner
	// label. Unlike app.doris.cluster, it cannot be overridden on a valid Pod.
	scope := map[string]string{v1.OwnerReference: v1.GenerateComponentStatefulSetName(cluster, component)}
	affinity := withSpread(spec.Affinity, spec.EnableDefaultAffinity, spreadTerm(v1.ComponentLabelKey, string(component), scope))
	switch {
	case component == v1.Component_BE && cluster.Spec.BeSpec.EnableFeAffinity:
		return withColocation(affinity, 15, v1.Component_FE)
	case component == v1.Component_Broker && cluster.Spec.BrokerSpec.KickOffAffinityBe:
		return withColocation(affinity, 20, v1.Component_BE)
	}
	return affinity
}

// withColocation adds the preference of a deprecated switch to affinity, which
// the caller owns. It must equal what earlier releases wrote, or the upgrade
// replaces running Pods. So it comes after the user's terms and matches the
// target component of every cluster in the namespace.
func withColocation(affinity *corev1.Affinity, weight int32, target v1.ComponentType) *corev1.Affinity {
	if affinity == nil {
		affinity = &corev1.Affinity{}
	}
	if affinity.PodAffinity == nil {
		affinity.PodAffinity = &corev1.PodAffinity{}
	}
	term := spreadTerm(v1.ComponentLabelKey, string(target), nil)
	term.Weight = weight
	near := affinity.PodAffinity
	near.PreferredDuringSchedulingIgnoredDuringExecution = append(near.PreferredDuringSchedulingIgnoredDuringExecution, term)
	return affinity
}

func ComputeGroupAffinity(cluster, group string, spec *dv1.CommonSpec) *corev1.Affinity {
	return withSpread(spec.Affinity, spec.EnableDefaultAffinity, spreadTerm(dv1.DorisDisaggregatedComputeGroupUniqueId, group, map[string]string{dv1.DorisDisaggregatedClusterName: cluster}))
}

// Disaggregated FE and MS already spread across the whole cluster.
func DisaggregatedAffinity(cluster string, spec *dv1.CommonSpec) *corev1.Affinity {
	return withSpread(spec.Affinity, spec.EnableDefaultAffinity, spreadTerm(dv1.DorisDisaggregatedClusterName, cluster, nil))
}

// PreserveLegacySpread keeps a running template stable during upgrades and
// replica-only changes. Never infer ownership from the shape of a user
// rule once the workload has adopted the current policy.
func PreserveLegacySpread(desired, live *appsv1.StatefulSet, componentKey string) {
	if desired.Annotations[AffinityPolicyAnnotation] != "" {
		return
	}
	AdoptAffinityPolicy(desired)
	if desired.Spec.Selector == nil || live.Annotations[AffinityPolicyAnnotation] == affinityPolicyStamp(live) {
		return
	}
	component := desired.Spec.Selector.MatchLabels[componentKey]
	previous := live.Spec.Template.Spec.Affinity
	next := desired.Spec.Template.Spec.Affinity
	if component == "" || previous == nil || previous.PodAntiAffinity == nil || next == nil || next.PodAntiAffinity == nil {
		return
	}
	old := previous.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	want := next.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(old) == 0 || len(want) == 0 {
		return
	}

	unscoped := equality.Semantic.DeepEqual(old[0], spreadTerm(componentKey, component, nil))
	retired := componentKey == v1.ComponentLabelKey && component == string(v1.Component_BE) &&
		len(old) == len(want)+1 && retiredBEPreference(old[len(old)-1])
	if !unscoped && !retired {
		return
	}

	candidate := desired.DeepCopy()
	anti := candidate.Spec.Template.Spec.Affinity.PodAntiAffinity
	if unscoped {
		anti.PreferredDuringSchedulingIgnoredDuringExecution[0] = *old[0].DeepCopy()
	}
	if retired {
		anti.PreferredDuringSchedulingIgnoredDuringExecution = append(anti.PreferredDuringSchedulingIgnoredDuringExecution, *old[len(old)-1].DeepCopy())
	}
	// Repair StatefulSet labels or strategy independently. Only a real Pod
	// change should retire the previous preference.
	preserveLegacyContainerDefaults(candidate, live)
	if KeepsPodTemplate(candidate, live) {
		desired.Spec.Template.Spec.Containers = candidate.Spec.Template.Spec.Containers
		next.PodAntiAffinity = anti
		// A scale-only write still uses the old template. Mark it only when
		// a planned change actually replaces the old rules.
		delete(desired.Annotations, AffinityPolicyAnnotation)
	}
}

// Old BE templates ended with this ineffective selector. Only recognize
// that exact trailing term in a live template. Never generate it for a Pod.
func retiredBEPreference(term corev1.WeightedPodAffinityTerm) bool {
	t := term.PodAffinityTerm
	return term.Weight == 80 && t.TopologyKey == NODE_TOPOLOGYKEY &&
		t.NamespaceSelector == nil && len(t.Namespaces) == 0 && len(t.MatchLabelKeys) == 0 && len(t.MismatchLabelKeys) == 0 &&
		t.LabelSelector != nil && len(t.LabelSelector.MatchExpressions) == 0 && len(t.LabelSelector.MatchLabels) == 1 &&
		t.LabelSelector.MatchLabels[NODE_TOPOLOGYKEY] == string(v1.Component_FE)
}
