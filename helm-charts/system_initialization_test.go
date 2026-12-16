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
	"reflect"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestHelmSystemInitialization(t *testing.T) {
	const init = `
  systemInitialization:
    initImage: busybox:1.36
    command: ["/bin/sh", "-c"]
    args: ["echo hello, world"]
    requests: {cpu: 100m, memory: 64Mi}
    limits: {cpu: 500m, memory: 128Mi}
`
	var want v1.BaseSpec
	if err := yaml.UnmarshalStrict([]byte(init), &want); err != nil {
		t.Fatal(err)
	}
	out := renderTemplate(t, "doris", "templates/doriscluster.yaml", "dorisCluster: {enabledCn: true, enabledBroker: true}\nfeSpec:"+init+"beSpec:"+init+"cnSpec:"+init+"brokerSpec:"+init)
	var cluster v1.DorisCluster
	if err := yaml.Unmarshal(out, &cluster); err != nil {
		t.Fatal(err)
	}
	s := cluster.Spec
	for _, got := range []*v1.SystemInitialization{s.FeSpec.SystemInitialization, s.BeSpec.SystemInitialization, s.CnSpec.SystemInitialization, s.BrokerSpec.SystemInitialization} {
		if !reflect.DeepEqual(got, want.SystemInitialization) {
			t.Errorf("unexpected integrated initializer: %+v", got)
		}
	}
	d := renderDisaggregated(t, "feSpec:"+init+"msSpec:"+init+"computeSpec:"+init+`
computeGroupNames: [inherit, replace, clear]
computeGroupOverrides:
  replace:
    systemInitialization: {command: ["true"]}
  clear:
    systemInitialization: {}
`)
	for _, got := range []*dv1.SystemInitialization{d.FeSpec.SystemInitialization, d.MetaService.SystemInitialization, d.ComputeGroups[0].SystemInitialization} {
		if !reflect.DeepEqual((*v1.SystemInitialization)(got), want.SystemInitialization) {
			t.Errorf("unexpected disaggregated initializer: %+v", got)
		}
	}
	if !reflect.DeepEqual(d.ComputeGroups[1].SystemInitialization, &dv1.SystemInitialization{Command: []string{"true"}}) || d.ComputeGroups[2].SystemInitialization != nil {
		t.Fatal("explicit overrides must replace or clear the entire initializer")
	}
}

func TestHelmSystemInitializationOmittedAndInvalid(t *testing.T) {
	for chart, template := range map[string]string{"doris": "templates/doriscluster.yaml", "doris-disaggregated": "templates/dorisdisaggregatedcluster.yaml"} {
		if strings.Contains(string(renderTemplate(t, chart, template, "")), "systemInitialization:") {
			t.Errorf("%s emitted an empty initializer", chart)
		}
		cmd := templateCommand(t, chart, template, "feSpec:\n  systemInitialization:\n    resources: {requests: {cpu: 100m}}")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "systemInitialization.requests") {
			t.Errorf("%s did not explain unsupported nested resources: %s", chart, out)
		}
	}
}
