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

package preflight

import (
	"strings"
	"testing"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dd "github.com/apache/doris-operator/api/disaggregated/v1"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

// One run lists every API that a pool needs and the server lacks, always in
// the same order.
func TestElasticityListsAllMissingAPIs(t *testing.T) {
	q := resource.MustParse("8")
	policy := func(pool string) *api.Policy {
		metric := func(name string) v2.MetricSpec {
			return v2.MetricSpec{Type: v2.ExternalMetricSourceType,
				External: &v2.ExternalMetricSource{Metric: v2.MetricIdentifier{Name: name, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"cluster": "test", "pool": pool}}},
					Target: v2.MetricTarget{Type: v2.AverageValueMetricType, AverageValue: &q}}}
		}
		return &api.Policy{MinReplicas: 1, MaxReplicas: 4, Metrics: []v2.MetricSpec{metric("query_demand"), metric("load_demand")}}
	}
	cluster := dd.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"}}
	cluster.Spec.ComputeGroups = []dd.ComputeGroup{{UniqueId: "cg1", Elasticity: policy("cg1")}, {UniqueId: "cg2", Elasticity: policy("cg2")}}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&cluster)
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{Object: raw}
	obj.SetKind("DorisDisaggregatedCluster")
	hpa := &metav1.APIResourceList{GroupVersion: "autoscaling/v2", APIResources: []metav1.APIResource{{Name: "horizontalpodautoscalers"}}}
	external := &metav1.APIResourceList{GroupVersion: "external.metrics.k8s.io/v1beta1", APIResources: []metav1.APIResource{{Name: "query_demand"}}}
	for _, tc := range []struct {
		name      string
		resources []*metav1.APIResourceList
		want      []string
	}{
		{"no target CRD and no external metrics", []*metav1.APIResourceList{hpa}, []string{
			`missing APIs: autoscaling.doris.apache.org/v1alpha1 (discovery: the server could not find the requested resource, GroupVersion "autoscaling.doris.apache.org/v1alpha1" not found)`,
			`; external.metrics.k8s.io/v1beta1 (discovery: `}},
		{"one external metric missing", []*metav1.APIResourceList{hpa, external}, []string{
			`missing APIs: autoscaling.doris.apache.org/v1alpha1 (discovery: `,
			`; external.metrics.k8s.io/v1beta1/load_demand`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: tc.resources}}
			var first report
			for i := 0; i < 20; i++ {
				var r report
				r.checkElasticity(obj, d)
				if len(r) != 2 {
					t.Fatalf("want one finding per pool, got %+v", r)
				}
				for _, f := range r {
					if f.Status != blocked {
						t.Fatalf("not blocked: %+v", f)
					}
					for _, want := range tc.want {
						if !strings.Contains(f.Message, want) {
							t.Fatalf("%s: %q lacks %q", f.Check, f.Message, want)
						}
					}
				}
				if i == 0 {
					first = r
				} else if r[0] != first[0] || r[1] != first[1] {
					t.Fatalf("order changed between runs:\n%+v\n%+v", first, r)
				}
			}
			if strings.Contains(first[0].Message, "query_demand") {
				t.Fatalf("listed a served metric: %q", first[0].Message)
			}
		})
	}
}
