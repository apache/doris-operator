// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package charts_test

import (
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestHelmDefaultInitResources(t *testing.T) {
	const budget = `
  defaultSystemInitResources:
    requests: {cpu: 100m}
    limits: {memory: 128Mi}
`
	const chart = "templates/doriscluster.yaml"
	var cluster v1.DorisCluster
	out := renderTemplate(t, "doris", chart, "dorisCluster: {enabledCn: true}\nbeSpec:"+budget+"cnSpec:"+budget)
	if err := yaml.Unmarshal(out, &cluster); err != nil {
		t.Fatal(err)
	}
	d := renderDisaggregated(t, "computeSpec:"+budget+`
computeGroupNames: [inherit, replace, clear]
computeGroupOverrides:
  replace:
    defaultSystemInitResources: {limits: {memory: 256Mi}}
  clear:
    defaultSystemInitResources: {}
`)
	for _, r := range []*corev1.ResourceRequirements{cluster.Spec.BeSpec.DefaultSystemInitResources, cluster.Spec.CnSpec.DefaultSystemInitResources, d.ComputeGroups[0].DefaultSystemInitResources} {
		if r == nil || r.Requests.Cpu().MilliValue() != 100 || r.Limits.Memory().String() != "128Mi" {
			t.Fatalf("unexpected budget: %v", r)
		}
	}
	if r := d.ComputeGroups[1].DefaultSystemInitResources; r == nil || len(r.Requests) != 0 || r.Limits.Memory().String() != "256Mi" {
		t.Fatalf("replacement inherited stale fields: %v", r)
	}
	if d.ComputeGroups[2].DefaultSystemInitResources != nil {
		t.Fatal("empty override did not clear inherited budget")
	}
}
