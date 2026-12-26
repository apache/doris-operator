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
	"slices"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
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
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{}, BeSpec: &v1.BeSpec{}, CnSpec: &v1.CnSpec{}, BrokerSpec: &v1.BrokerSpec{}}}
	cluster.Spec.FeSpec.PodLabels = map[string]string{v1.DorisClusterLabelKey: "custom", "team": "foo"}
	other := cluster.DeepCopy()
	other.Name = "b"
	pod := func(c *v1.DorisCluster, k v1.ComponentType) labels.Set {
		return labels.Set(NewPodTemplateSpec(c, nil, k).Labels)
	}
	if got := pod(cluster, "fe"); got["team"] != "foo" || got[v1.DorisClusterLabelKey] != "custom" || got[v1.ComponentLabelKey] != "fe" {
		t.Fatal(got)
	}
	for _, role := range []v1.ComponentType{"fe", "be", "cn", "broker"} {
		term := NewPodTemplateSpec(cluster, nil, role).Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
		checkPlacement(t, term, pod(cluster, role), pod(other, role), labels.Set{v1.ComponentLabelKey: string(role)})
		if term.Weight != 20 {
			t.Fatalf("weight %d", term.Weight)
		}
	}
	group := func(name, id string) labels.Set {
		return labels.Set{dv1.DorisDisaggregatedClusterName: name, dv1.DorisDisaggregatedComputeGroupUniqueId: id}
	}
	a := ComputeGroupAffinity("a", "batch", &dv1.CommonSpec{})
	checkPlacement(t, a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0], group("a", "batch"), group("b", "batch"), group("a", "etl"))
}

func TestLegacySpreadPreservesLabelsAndUserRules(t *testing.T) {
	// This user-supplied term has the exact shape of the old optional
	// Broker-to-BE preference. It must never be rewritten by the Operator.
	userTerm := spreadTerm(v1.ComponentLabelKey, "be", nil)
	user := &core.Affinity{PodAffinity: &core.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []core.WeightedPodAffinityTerm{userTerm}},
		PodAntiAffinity: &core.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{{TopologyKey: "zone"}}}}
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.DorisClusterSpec{BrokerSpec: &v1.BrokerSpec{BaseSpec: v1.BaseSpec{
		Replicas: ptr.To(int32(1)), Affinity: user, PodLabels: map[string]string{v1.DorisClusterLabelKey: "custom", dv1.DorisDisaggregatedClusterName: "x", dv1.DorisDisaggregatedComputeGroupUniqueId: "batch"},
	}}}}
	before := user.DeepCopy()
	old := NewStatefulSet(cluster, nil, v1.Component_Broker)
	delete(old.Annotations, AffinityPolicyAnnotation)
	old.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
	for _, count := range []int32{1, 2} {
		desired := NewStatefulSet(cluster, nil, v1.Component_Broker)
		desired.Spec.Replicas = ptr.To(count)
		PreserveLegacySpread(&desired, &old, v1.ComponentLabelKey)
		if !reflect.DeepEqual(desired.Spec.Template, old.Spec.Template) || !reflect.DeepEqual(user, before) {
			t.Fatal("template or user rules changed on upgrade or scale")
		}
	}
	user.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = map[string]string{v1.DorisClusterLabelKey: "a"}
	desired := NewStatefulSet(cluster, nil, v1.Component_Broker)
	PreserveLegacySpread(&desired, &old, v1.ComponentLabelKey)
	if StatefulSetDeepEqual(&desired, &old, false) || !reflect.DeepEqual(desired.Spec.Template.Spec.Affinity.PodAffinity, user.PodAffinity) {
		t.Fatal("user edit was ignored")
	}
	if desired.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels[v1.OwnerReference] != "a-broker" {
		t.Fatal("planned change must adopt scoped rule")
	}
}

func TestDefaultAffinityIsPerComponent(t *testing.T) {
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Spec: v1.DorisClusterSpec{
		FeSpec: &v1.FeSpec{}, BeSpec: &v1.BeSpec{}, CnSpec: &v1.CnSpec{}, BrokerSpec: &v1.BrokerSpec{},
	}}
	user := &core.Affinity{
		NodeAffinity:    &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{}},
		PodAffinity:     &core.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []core.WeightedPodAffinityTerm{spreadTerm(v1.ComponentLabelKey, "fe", nil)}},
		PodAntiAffinity: &core.PodAntiAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []core.WeightedPodAffinityTerm{spreadTerm("user", "rule", nil)}},
	}
	for _, role := range []v1.ComponentType{"fe", "be", "cn", "broker"} {
		spec := getBaseSpecFromCluster(cluster, role)
		spec.EnableDefaultAffinity = ptr.To(false)
		if got := NewPodTemplateSpec(cluster, nil, role).Spec.Affinity; got != nil {
			t.Fatalf("%s injected %+v", role, got)
		}
		spec.Affinity = user.DeepCopy()
		got := NewPodTemplateSpec(cluster, nil, role).Spec.Affinity
		if !reflect.DeepEqual(got, user) {
			t.Fatalf("%s changed user rules", role)
		}
		got.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight = 99
		if !reflect.DeepEqual(spec.Affinity, user) {
			t.Fatal("mutated user affinity")
		}
		spec.EnableDefaultAffinity = ptr.To(true)
		got = NewPodTemplateSpec(cluster, nil, role).Spec.Affinity
		if len(got.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 2 || !reflect.DeepEqual(got.PodAffinity, user.PodAffinity) {
			t.Fatalf("%s failed to add only the default spread", role)
		}
	}
	spec := &dv1.CommonSpec{Affinity: user, EnableDefaultAffinity: ptr.To(false)}
	for _, got := range []*core.Affinity{ComputeGroupAffinity("db", "one", spec), DisaggregatedAffinity("db", spec)} {
		if !reflect.DeepEqual(got, user) || got == user {
			t.Fatal("disabled disaggregated affinity must preserve and copy user rules")
		}
	}
}

// The deprecated switches add the terms of earlier releases after the user's.
func TestColocationSwitches(t *testing.T) {
	near := func(weight int32, component string) core.WeightedPodAffinityTerm {
		return core.WeightedPodAffinityTerm{Weight: weight, PodAffinityTerm: core.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname", LabelSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app.kubernetes.io/component", Operator: metav1.LabelSelectorOpIn, Values: []string{component}}}}}}
	}
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Spec: v1.DorisClusterSpec{
		FeSpec: &v1.FeSpec{}, BeSpec: &v1.BeSpec{EnableFeAffinity: true}, CnSpec: &v1.CnSpec{}, BrokerSpec: &v1.BrokerSpec{KickOffAffinityBe: true},
	}}
	own := spreadTerm("user", "rule", nil)
	for role, added := range map[v1.ComponentType][]core.WeightedPodAffinityTerm{"fe": nil, "be": {near(15, "fe")}, "cn": nil, "broker": {near(20, "be")}} {
		spec := getBaseSpecFromCluster(cluster, role)
		for _, spread := range []bool{true, false} {
			spec.EnableDefaultAffinity = ptr.To(spread)
			for _, user := range [][]core.WeightedPodAffinityTerm{nil, {own}} {
				spec.Affinity = nil
				if user != nil {
					spec.Affinity = &core.Affinity{PodAffinity: &core.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: user}}
				}
				before := spec.Affinity.DeepCopy()
				got := ptr.Deref(NewPodTemplateSpec(cluster, nil, role).Spec.Affinity, core.Affinity{})
				var terms []core.WeightedPodAffinityTerm
				if got.PodAffinity != nil {
					terms = got.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution
				}
				if want := append(slices.Clone(user), added...); !reflect.DeepEqual(terms, want) {
					t.Errorf("%s prefers %+v, want %+v", role, terms, want)
				}
				if (got.PodAntiAffinity != nil) != spread || !reflect.DeepEqual(spec.Affinity, before) {
					t.Errorf("%s changed the default spread or the user's rules", role)
				}
			}
		}
	}
}
