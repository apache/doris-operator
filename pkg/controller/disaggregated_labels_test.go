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
	"maps"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// A fake client accepts changes to immutable StatefulSet selectors. Use the
// API server for the full add, replace and remove sequence on each component.
func TestDisaggregatedPodLabelUpdates(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	base := sc.DisaggregatedSubDefaultController{K8sclient: c, K8srecorder: record.NewFakeRecorder(20)}
	ddc := &dv1.DorisDisaggregatedCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: dv1.GroupVersion.String(), Kind: "DorisDisaggregatedCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "labels", Namespace: "default", UID: "ddc"},
	}
	ddc.Spec.MetaService.FDB.Address = "fdb:cluster@fdb:4500"
	cg := &dv1.ComputeGroup{UniqueId: "batch"}
	for _, spec := range []*dv1.CommonSpec{&ddc.Spec.MetaService.CommonSpec, &ddc.Spec.FeSpec.CommonSpec, &cg.CommonSpec} {
		spec.Image = "doris:test"
		spec.Replicas = ptr.To(int32(3))
		spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	}
	ms := metaservice.DisaggregatedMSController{DisaggregatedSubDefaultController: base}
	fe := disaggregated_fe.DisaggregatedFEController{DisaggregatedSubDefaultController: base}
	be := computegroups.DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: base}
	for _, tc := range []struct {
		name   string
		spec   *dv1.CommonSpec
		render func() (*appsv1.StatefulSet, error)
	}{
		{"ms", &ddc.Spec.MetaService.CommonSpec, func() (*appsv1.StatefulSet, error) { return ms.RenderStatefulSet(ctx, ddc, nil) }},
		{"fe", &ddc.Spec.FeSpec.CommonSpec, func() (*appsv1.StatefulSet, error) { return fe.RenderStatefulSet(ctx, ddc, nil) }},
		{"compute", &cg.CommonSpec, func() (*appsv1.StatefulSet, error) { return be.RenderStatefulSet(ctx, ddc, cg, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selector map[string]string
			for _, team := range []string{"", "blue", "green", ""} {
				tc.spec.Labels = nil
				if team != "" {
					tc.spec.Labels = map[string]string{"team": team, dv1.DorisDisaggregatedClusterName: "wrong", dv1.DorisDisaggregatedPodType: "wrong"}
					if tc.name == "compute" {
						tc.spec.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] = "wrong"
					}
				}
				st, err := tc.render()
				if err != nil {
					t.Fatal(err)
				}
				if err := k8s.ApplyStatefulSet(ctx, c, st, func(new, old *appsv1.StatefulSet) bool {
					base.RestrictConditionsEqual(new, old)
					return resource.StatefulsetDeepEqualWithKey(new, old, dv1.DisaggregatedSpecHashValueAnnotation, false)
				}); err != nil {
					t.Fatal(err)
				}
				live := &appsv1.StatefulSet{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(st), live); err != nil {
					t.Fatal(err)
				}
				labels := live.Spec.Template.Labels
				if labels[dv1.DorisDisaggregatedClusterName] != ddc.Name ||
					labels[dv1.DorisDisaggregatedPodType] != tc.name ||
					(tc.name == "compute" && labels[dv1.DorisDisaggregatedComputeGroupUniqueId] != cg.UniqueId) {
					t.Fatalf("identity labels changed: %v", labels)
				}
				if got, ok := labels["team"]; got != team || ok != (team != "") {
					t.Fatalf("team label %q, want %q: %v", got, team, labels)
				}
				if team == "" && live.Annotations[resource.ManagedPodLabelKeys] != "" {
					t.Fatalf("stale label tracking annotation: %v", live.Annotations)
				}
				if selector == nil {
					selector = maps.Clone(live.Spec.Selector.MatchLabels)
					labels["other.example/injected"] = "preserve"
					if err := c.Update(ctx, live); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if !maps.Equal(selector, live.Spec.Selector.MatchLabels) || labels["other.example/injected"] != "preserve" {
					t.Fatalf("selector or external label changed: %v %v", live.Spec.Selector, labels)
				}
			}
		})
	}
}
