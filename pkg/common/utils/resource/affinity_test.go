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
	"reflect"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
)

func checkPlacement(t *testing.T, term core.WeightedPodAffinityTerm, want, other, different labels.Set) {
	t.Helper()
	selector, err := metav1.LabelSelectorAsSelector(term.PodAffinityTerm.LabelSelector)
	if err != nil {
		t.Fatal(err)
	}
	if !selector.Matches(want) || selector.Matches(other) || selector.Matches(different) || term.PodAffinityTerm.TopologyKey != NODE_TOPOLOGYKEY {
		t.Fatalf("selector %s should match only %v, excluding %v and %v", selector, want, other, different)
	}
}

func TestClusterScopedPlacement(t *testing.T) {
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{}, BeSpec: &v1.BeSpec{}, CnSpec: &v1.CnSpec{}, BrokerSpec: &v1.BrokerSpec{KickOffAffinityBe: true}}}
	cluster.Spec.FeSpec.PodLabels = map[string]string{v1.DorisClusterLabelKey: "b", v1.ComponentLabelKey: "be", "team": "foo"}
	other := cluster.DeepCopy()
	other.Name = "b"
	pod := func(c *v1.DorisCluster, k v1.ComponentType) labels.Set {
		return labels.Set(NewPodTemplateSpec(c, nil, k).Labels)
	}
	if got := pod(cluster, "fe"); got["team"] != "foo" || got[v1.DorisClusterLabelKey] != "a" || got[v1.ComponentLabelKey] != "fe" {
		t.Fatal(got)
	}
	for _, role := range []v1.ComponentType{"fe", "be", "cn", "broker"} {
		term := NewPodTemplateSpec(cluster, nil, role).Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
		checkPlacement(t, term, pod(cluster, role), pod(other, role), labels.Set{v1.ComponentLabelKey: string(role)})
		if term.Weight != 20 {
			t.Fatalf("weight %d", term.Weight)
		}
	}
	a := NewPodTemplateSpec(cluster, nil, "be").Spec.Affinity
	avoid := a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1]
	if avoid.Weight >= 20 {
		t.Fatal("avoid FE must not override BE spread")
	}
	checkPlacement(t, avoid, pod(cluster, "fe"), pod(other, "fe"), pod(cluster, "be"))
	cluster.Spec.BeSpec.EnableFeAffinity = true
	a = NewPodTemplateSpec(cluster, nil, "be").Spec.Affinity
	checkPlacement(t, a.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0], pod(cluster, "fe"), pod(other, "fe"), pod(cluster, "be"))
	a = NewPodTemplateSpec(cluster, nil, "broker").Spec.Affinity
	checkPlacement(t, a.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0], pod(cluster, "be"), pod(other, "be"), pod(cluster, "fe"))
	group := func(name, id string) labels.Set {
		return labels.Set{dv1.DorisDisaggregatedClusterName: name, dv1.DorisDisaggregatedComputeGroupUniqueId: id}
	}
	a = ComputeGroupAffinity("a", "batch", nil)
	checkPlacement(t, a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0], group("a", "batch"), group("b", "batch"), group("a", "etl"))
}

func TestPreserveOnlyLegacyPlacement(t *testing.T) {
	custom := core.PodAffinityTerm{TopologyKey: "zone"}
	user := &core.Affinity{PodAffinity: &core.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{custom}}, PodAntiAffinity: &core.PodAntiAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []core.WeightedPodAffinityTerm{{Weight: 7, PodAffinityTerm: custom}}}}
	before := user.DeepCopy()
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.DorisClusterSpec{BeSpec: &v1.BeSpec{BaseSpec: v1.BaseSpec{Affinity: user}}}}
	st := &apps.StatefulSet{}
	st.Spec.Replicas = ptr.To(int32(1))
	st.Spec.Template = NewPodTemplateSpec(cluster, nil, "be")
	if !reflect.DeepEqual(before, user) {
		t.Fatal("custom affinity mutated")
	}
	previous := st.DeepCopy()
	anti := previous.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(anti) != 3 || anti[1].Weight != 7 {
		t.Fatal(anti)
	}
	anti[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
	anti[2].Weight = 80
	anti[2].PodAffinityTerm.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{NODE_TOPOLOGYKEY: "fe"}}
	if !StatefulSetDeepEqual(st.DeepCopy(), previous, false) {
		t.Fatal("operator upgrade would restart the cluster")
	}
	scale := st.DeepCopy()
	scale.Spec.Replicas = ptr.To(int32(2))
	if StatefulSetDeepEqual(scale, previous, false) || !reflect.DeepEqual(scale.Spec.Template.Spec.Affinity, previous.Spec.Template.Spec.Affinity) {
		t.Fatal("scale must use running template")
	}
	changed := st.DeepCopy()
	changed.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[1].Weight++
	if StatefulSetDeepEqual(changed, previous, false) || changed.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels == nil {
		t.Fatal("a user edit must adopt scoped rules")
	}
}
