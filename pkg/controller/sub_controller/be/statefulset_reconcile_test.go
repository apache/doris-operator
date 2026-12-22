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

package be

import (
	"context"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newBEReplicaTestStatefulSet(t *testing.T, n int32) *appsv1.StatefulSet {
	t.Helper()
	bc := &Controller{}
	dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test"}, Spec: dorisv1.DorisClusterSpec{
		FeSpec: &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(3)), Image: "doris:fe"}},
		BeSpec: &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(n), Image: "doris:be"}}}}
	st, err := bc.buildBEStatefulSet(dcr, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	return &st
}
func cacheBEStatefulSetHash(st *appsv1.StatefulSet) {
	resource.StatefulsetDeepEqualWithKey(st, st.DeepCopy(), "", false)
}
func TestBEStatefulSetReconcilesReplicaDrift(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		desired, actual, cached int32
		legacy                  bool
	}{
		{"manual_replica_drift", 20, 21, 20, false},
		{"manual_replica_reduction", 20, 19, 20, false},
		{"normal_CR_scale_up", 21, 20, 20, false},
		{"normal_CR_scale_down", 20, 21, 21, false},
		{"legacy_env_scale_up", 21, 20, 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actual := newBEReplicaTestStatefulSet(t, tt.cached)
			if tt.legacy {
				actual.Spec.Template.Spec.Containers[0].Env = append(actual.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "CONFIGMAP_MOUNT_PATH", Value: "/etc/doris"})
			}
			cacheBEStatefulSetHash(actual)
			actual.Spec.Replicas = ptr.To(tt.actual)
			originalTemplate := actual.Spec.Template.DeepCopy()
			c := fake.NewClientBuilder().WithObjects(actual).Build()
			bc := &Controller{}
			desired := newBEReplicaTestStatefulSet(t, tt.desired)
			if err := k8s.ApplyStatefulSet(context.Background(), c, desired, bc.statefulSetsEqual); err != nil {
				t.Fatal(err)
			}
			got := &appsv1.StatefulSet{}
			if err := c.Get(context.Background(), types.NamespacedName{Name: actual.Name, Namespace: actual.Namespace}, got); err != nil {
				t.Fatal(err)
			}
			if *got.Spec.Replicas != tt.desired {
				t.Fatalf("replicas=%d want=%d", *got.Spec.Replicas, tt.desired)
			}
			if !equality.Semantic.DeepEqual(originalTemplate, &got.Spec.Template) {
				t.Fatal("replica-only update changed pod template")
			}
			t.Logf("replicas=%d pod template unchanged", *got.Spec.Replicas)
			if !tt.legacy && !bc.statefulSetsEqual(newBEReplicaTestStatefulSet(t, tt.desired), got) {
				t.Fatal("repeat comparison should be equal")
			}
		})
	}
}
func TestBEStatefulSetCreatesMissingResource(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	bc := &Controller{}
	desired := newBEReplicaTestStatefulSet(t, 20)
	if err := k8s.ApplyStatefulSet(context.Background(), c, desired, bc.statefulSetsEqual); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.StatefulSet{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	if *got.Spec.Replicas != 20 {
		t.Fatal("wrong replica count")
	}
}

func TestBERemovesDefaultInitWhenNodesArePrepared(t *testing.T) {
	ctx := context.Background()
	dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test", UID: "doris"}, Spec: dorisv1.DorisClusterSpec{
		FeSpec: &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1)), Image: "doris:fe"}},
		BeSpec: &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1)), Image: "doris:be",
			SystemInitialization:     &dorisv1.SystemInitialization{InitImage: "doris:custom"},
			ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}}},
	}}
	endpoints := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: dorisv1.GenerateExternalServiceName(dcr, dorisv1.Component_FE), Namespace: dcr.Namespace},
		Subsets:    []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "192.0.2.1"}}}},
	}
	api := fake.NewClientBuilder().WithObjects(endpoints).Build()
	controller := New(api, record.NewFakeRecorder(10))
	key := types.NamespacedName{Name: dorisv1.GenerateComponentStatefulSetName(dcr, dorisv1.Component_BE), Namespace: dcr.Namespace}
	if err := controller.Sync(ctx, dcr, nil); err != nil {
		t.Fatal(err)
	}
	var old appsv1.StatefulSet
	if err := api.Get(ctx, key, &old); err != nil {
		t.Fatal(err)
	}
	if inits := old.Spec.Template.Spec.InitContainers; len(inits) != 2 || inits[0].Name != resource.DefaultSystemInitContainerName {
		t.Fatalf("expected legacy default plus custom init, got %+v", inits)
	}
	dcr.Spec.BeSpec.SystemInitMode = ptr.To(resource.SystemInitNodePrepared)
	dcr.Spec.BeSpec.SkipDefaultSystemInit = true
	if err := controller.Sync(ctx, dcr, nil); err == nil || !strings.Contains(err.Error(), "skipDefaultSystemInit") {
		t.Fatalf("expected a configuration conflict, got %v", err)
	}
	var live appsv1.StatefulSet
	if err := api.Get(ctx, key, &live); err != nil {
		t.Fatal(err)
	}
	if live.ResourceVersion != old.ResourceVersion {
		t.Fatal("conflict changed the StatefulSet")
	}
	dcr.Spec.BeSpec.SkipDefaultSystemInit = false
	if err := controller.Sync(ctx, dcr, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, key, &live); err != nil {
		t.Fatal(err)
	}
	if inits := live.Spec.Template.Spec.InitContainers; len(inits) != 1 || inits[0].Name != "init" {
		t.Fatalf("expected only the custom init, got %+v", inits)
	}
	for _, env := range live.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "SKIP_CHECK_ULIMIT" {
			t.Fatal("NodePrepared disabled BE startup checks")
		}
	}
}

func TestBEWarnsWhenSystemInitializationRunsAsNonRoot(t *testing.T) {
	for _, uid := range []int64{0, 10001} {
		ctx := context.Background()
		dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test", UID: "doris"}, Spec: dorisv1.DorisClusterSpec{
			FeSpec: &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1)), Image: "doris:fe"}},
			BeSpec: &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1)), Image: "doris:be",
				SystemInitialization:     &dorisv1.SystemInitialization{Command: []string{"/sbin/sysctl", "-w", "vm.max_map_count=2000000"}},
				ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(uid), RunAsGroup: ptr.To(uid)}}},
		}}
		endpoints := &corev1.Endpoints{
			ObjectMeta: metav1.ObjectMeta{Name: dorisv1.GenerateExternalServiceName(dcr, dorisv1.Component_FE), Namespace: dcr.Namespace},
			Subsets:    []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "192.0.2.1"}}}},
		}
		recorder := record.NewFakeRecorder(100)
		if err := New(fake.NewClientBuilder().WithObjects(endpoints).Build(), recorder).Sync(ctx, dcr, nil); err != nil {
			t.Fatal(err)
		}
		close(recorder.Events)
		var warnings []string
		for event := range recorder.Events {
			if strings.HasPrefix(event, "Warning SystemInitializationNonRoot ") {
				warnings = append(warnings, event)
			}
		}
		if uid == 0 && len(warnings) != 0 || uid != 0 && (len(warnings) != 1 ||
			!strings.HasPrefix(warnings[0], "Warning SystemInitializationNonRoot doris-be runs its systemInitialization init container as non-root UID 10001,")) {
			t.Fatalf("uid %d: warnings %q", uid, warnings)
		}
	}
}

func TestBEUpgradeOnlyRetiresObsoletePreferenceOnTemplateChange(t *testing.T) {
	for _, unscoped := range []bool{true, false} {
		old := newBEReplicaTestStatefulSet(t, 2)
		delete(old.Annotations, resource.AffinityPolicyAnnotation)
		anti := old.Spec.Template.Spec.Affinity.PodAntiAffinity
		if unscoped {
			anti.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
		}
		anti.PreferredDuringSchedulingIgnoredDuringExecution = append(anti.PreferredDuringSchedulingIgnoredDuringExecution, corev1.WeightedPodAffinityTerm{
			Weight: 80, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: resource.NODE_TOPOLOGYKEY, LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{resource.NODE_TOPOLOGYKEY: "fe"},
			}},
		})
		c := fake.NewClientBuilder().WithObjects(old).Build()
		apply := func(desired *appsv1.StatefulSet) *appsv1.StatefulSet {
			t.Helper()
			ctx := context.Background()
			if err := k8s.ApplyStatefulSet(ctx, c, desired, (&Controller{}).statefulSetsEqual); err != nil {
				t.Fatal(err)
			}
			var got appsv1.StatefulSet
			if err := c.Get(ctx, types.NamespacedName{Namespace: old.Namespace, Name: old.Name}, &got); err != nil {
				t.Fatal(err)
			}
			return &got
		}
		for _, n := range []int32{2, 3, 3} {
			got := apply(newBEReplicaTestStatefulSet(t, n))
			if got.Annotations[resource.AffinityPolicyAnnotation] != "" || *got.Spec.Replicas != n || !equality.Semantic.DeepEqual(got.Spec.Template, old.Spec.Template) {
				t.Fatalf("unscoped=%t: upgrade or scale to %d changed template", unscoped, n)
			}
		}
		desired := newBEReplicaTestStatefulSet(t, 3)
		desired.Spec.Template.Spec.Containers[0].Image = "be:next"
		got := apply(desired)
		terms := got.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if got.Annotations[resource.AffinityPolicyAnnotation] == "" || len(terms) != 1 || terms[0].Weight != 20 || terms[0].PodAffinityTerm.LabelSelector.MatchLabels[dorisv1.OwnerReference] != "doris-be" {
			t.Fatal("planned rollout did not retire the old rule")
		}
		desired.Spec.Template.Spec.Affinity = nil
		resource.AdoptAffinityPolicy(desired)
		if got := apply(desired); got.Spec.Template.Spec.Affinity != nil {
			t.Fatal("could not disable default affinity")
		}
	}
}

func TestDisabledSpreadNeverRewritesFirstUserTerm(t *testing.T) {
	old := newBEReplicaTestStatefulSet(t, 2)
	delete(old.Annotations, resource.AffinityPolicyAnnotation)
	old.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
	desired := newBEReplicaTestStatefulSet(t, 2)
	// With defaults disabled this is a user rule, even if it looks like the
	// scoped default. The legacy comparison must not replace it.
	term := &desired.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
	term.Weight = 55
	resource.AdoptAffinityPolicy(desired)
	equal := (&Controller{}).statefulSetsEqual
	if equal(desired, old) || desired.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight != 55 {
		t.Fatal("upgrade handling overwrote a user preference")
	}
}

func TestAffinityPolicyKeepsUserEditsAuthoritative(t *testing.T) {
	for _, tc := range []struct {
		name            string
		unscoped, adopt bool
	}{
		{"enable after user spread", true, false},
		{"remove exact weight 80 user term", false, false},
		{"take ownership of an identical legacy term", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := fake.NewClientBuilder().Build()
			be := &Controller{}
			apply := func(st *appsv1.StatefulSet) *appsv1.StatefulSet {
				t.Helper()
				if err := k8s.ApplyStatefulSet(ctx, api, st, be.statefulSetsEqual); err != nil {
					t.Fatal(err)
				}
				var live appsv1.StatefulSet
				if err := api.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &live); err != nil {
					t.Fatal(err)
				}
				return &live
			}
			first := newBEReplicaTestStatefulSet(t, 2)
			anti := first.Spec.Template.Spec.Affinity.PodAntiAffinity
			if tc.unscoped {
				// User-supplied weight 20, with the old component-only selector.
				anti.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
				resource.AdoptAffinityPolicy(first)
			} else {
				anti.PreferredDuringSchedulingIgnoredDuringExecution = append(anti.PreferredDuringSchedulingIgnoredDuringExecution, corev1.WeightedPodAffinityTerm{
					Weight: 80, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: resource.NODE_TOPOLOGYKEY, LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{resource.NODE_TOPOLOGYKEY: "fe"},
					}},
				})
			}
			if tc.adopt {
				old := first.DeepCopy()
				delete(old.Annotations, resource.AffinityPolicyAnnotation)
				if err := api.Create(ctx, old); err != nil {
					t.Fatal(err)
				}
			}
			saved := apply(first)
			if saved.Annotations[resource.AffinityPolicyAnnotation] == "" || saved.Spec.Template.Annotations[resource.AffinityPolicyAnnotation] != "" ||
				!equality.Semantic.DeepEqual(first.Spec.Template, saved.Spec.Template) {
				t.Fatal("policy adoption must change only StatefulSet metadata")
			}
			for _, n := range []int32{2, 2, 3} {
				actual := apply(newBEReplicaTestStatefulSet(t, n))
				want := newBEReplicaTestStatefulSet(t, n)
				if !equality.Semantic.DeepEqual(actual.Spec.Template.Spec.Affinity, want.Spec.Template.Spec.Affinity) {
					t.Fatalf("deleted user rule survived reconciliation at %d replicas", n)
				}
			}
		})
	}
}

// Rollback restores the old preference but preserves metadata the old binary
// does not recognize. A later upgrade must not roll Pods to remove it again.
func TestLegacyBESpreadSurvivesMetadataRepairAndReupgrade(t *testing.T) {
	for _, tc := range []struct {
		name             string
		repair, rollback bool
		replicas         int32
	}{
		{"metadata repair", true, false, 2},
		{"re-upgrade", false, true, 2},
		{"re-upgrade and scale", false, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			old := newBEReplicaTestStatefulSet(t, 2)
			if tc.rollback {
				resource.AdoptAffinityPolicy(old)
			}
			if tc.repair {
				delete(old.Labels, dorisv1.ComponentLabelKey)
			}
			anti := old.Spec.Template.Spec.Affinity.PodAntiAffinity
			anti.PreferredDuringSchedulingIgnoredDuringExecution = append(anti.PreferredDuringSchedulingIgnoredDuringExecution, corev1.WeightedPodAffinityTerm{
				Weight: 80, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: resource.NODE_TOPOLOGYKEY, LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{resource.NODE_TOPOLOGYKEY: "fe"},
				}},
			})
			api := fake.NewClientBuilder().WithObjects(old).Build()
			for range 2 {
				desired := newBEReplicaTestStatefulSet(t, tc.replicas)
				if err := k8s.ApplyStatefulSet(ctx, api, desired, (&Controller{}).statefulSetsEqual); err != nil {
					t.Fatal(err)
				}
				var got appsv1.StatefulSet
				if err := api.Get(ctx, types.NamespacedName{Namespace: old.Namespace, Name: old.Name}, &got); err != nil {
					t.Fatal(err)
				}
				if got.Labels[dorisv1.ComponentLabelKey] != "be" || *got.Spec.Replicas != tc.replicas {
					t.Fatal("failed to reconcile metadata or replicas")
				}
				if !equality.Semantic.DeepEqual(got.Spec.Template, old.Spec.Template) {
					t.Fatal("unexpected BE rollout")
				}
				if got.Annotations[resource.AffinityPolicyAnnotation] != "" {
					t.Fatal("stale ownership marker survived rollback")
				}
			}
		})
	}
}
