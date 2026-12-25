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
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"
)

// Helm 3 takes a field that a new chart version starts to render as a request from the user.
// It overwrites the value that kubectl set, and for compute groups it replaces the whole list,
// so groups added with kubectl are deleted. A default that the operator already applies to an
// omitted field must therefore stay out of the custom resource.
func TestDefaultChartsOmitZeroValues(t *testing.T) {
	for chart, manifest := range map[string]string{"doris": "doriscluster", "doris-disaggregated": "dorisdisaggregatedcluster"} {
		var cluster struct {
			Spec map[string]any `json:"spec"`
		}
		if err := yaml.Unmarshal(renderTemplate(t, chart, "templates/"+manifest+".yaml", ""), &cluster); err != nil {
			t.Fatal(err)
		}
		if len(cluster.Spec) == 0 {
			t.Fatalf("%s renders an empty cluster", chart)
		}
		for _, field := range zeroValues("spec", cluster.Spec) {
			// Rendered since before 26.0.1, so an upgrade does not add it.
			if !strings.HasSuffix(field, ".logNotStore") {
				t.Errorf("%s renders the zero value of %s by default", chart, field)
			}
		}
	}
}

func zeroValues(path string, value any) []string {
	var fields []string
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			fields = append(fields, zeroValues(path+"."+key, child)...)
		}
		if len(v) == 0 {
			fields = append(fields, path)
		}
	case []any:
		for i, child := range v {
			fields = append(fields, zeroValues(fmt.Sprintf("%s[%d]", path, i), child)...)
		}
		if len(v) == 0 {
			fields = append(fields, path)
		}
	case nil:
		fields = append(fields, path)
	default:
		if v == false || v == "" || v == float64(0) || v == int64(0) {
			fields = append(fields, path)
		}
	}
	return fields
}

// Kubernetes 1.22 serves neither the autoscaling API that the operator watches nor the
// validation rules in the CRDs. Helm should refuse it before it changes the cluster.
func TestChartsRequireSupportedKubernetes(t *testing.T) {
	for _, chart := range []string{"doris-operator", "doris", "doris-disaggregated"} {
		for version, supported := range map[string]bool{
			"1.22.17": false, "1.22.17-eks-1": false, "1.23.0": true, "1.23.17-eks-1": true, "1.35.0": true,
		} {
			cmd := templateCommand(t, chart, "", "")
			cmd.Args = append(cmd.Args, "--kube-version", version)
			out, err := cmd.CombinedOutput()
			if supported && err != nil {
				t.Errorf("%s refuses Kubernetes %s: %s", chart, version, out)
			}
			if !supported && (err == nil || !strings.Contains(string(out), "kubeVersion: >= 1.23.0-0")) {
				t.Errorf("%s should name the minimum version on Kubernetes %s, got %v", chart, version, err)
			}
		}
	}
}
