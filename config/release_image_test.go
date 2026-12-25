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

package config_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// A moving tag can start an operator from another release, which may not know the
// arguments in the manifest or may need permissions that the manifest does not grant.
func TestInstallationsPinOneOperatorRelease(t *testing.T) {
	var chart struct {
		DorisOperator struct {
			Image struct{ Repository, Tag string }
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "helm-charts", "doris-operator", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &chart); err != nil {
		t.Fatal(err)
	}
	want := chart.DorisOperator.Image.Repository + ":" + chart.DorisOperator.Image.Tag
	if !regexp.MustCompile(`^apache/doris:operator-\d+\.\d+\.\d+$`).MatchString(want) {
		t.Errorf("the chart defaults to %s, want the image of one release", want)
	}

	for _, manifest := range []string{"operator.yaml", "disaggregated-operator.yaml", "operator-sign-ns.yaml"} {
		data, err := os.ReadFile(filepath.Join("operator", manifest))
		if err != nil {
			t.Fatal(err)
		}
		var containers []corev1.Container
		for decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096); ; {
			var deployment appsv1.Deployment // Other kinds decode to one without containers.
			if err := decoder.Decode(&deployment); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			containers = append(containers, deployment.Spec.Template.Spec.Containers...)
		}
		if len(containers) != 1 {
			t.Fatalf("%s: got %d containers, want the operator only", manifest, len(containers))
		}
		if got := containers[0]; got.Image != want || got.ImagePullPolicy != corev1.PullIfNotPresent {
			t.Errorf("%s: image %s with pull policy %s, want %s with IfNotPresent", manifest, got.Image, got.ImagePullPolicy, want)
		}
	}
}
