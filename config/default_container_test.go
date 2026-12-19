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

package config_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// kubectl logs and exec use the container that this annotation names, and warn when it names none.
func TestManifestDefaultContainer(t *testing.T) {
	for _, manifest := range []string{"operator/operator.yaml", "operator/disaggregated-operator.yaml",
		"operator/operator-sign-ns.yaml", "manager/manager.yaml"} {
		t.Run(manifest, func(t *testing.T) {
			data, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			checked := 0
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
			for {
				var raw runtime.RawExtension
				if err := decoder.Decode(&raw); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				var meta metav1.TypeMeta
				if len(raw.Raw) == 0 || json.Unmarshal(raw.Raw, &meta) != nil || meta.Kind != "Deployment" {
					continue
				}
				var deployment appsv1.Deployment
				if err := json.Unmarshal(raw.Raw, &deployment); err != nil {
					t.Fatal(err)
				}
				name, ok := deployment.Spec.Template.Annotations["kubectl.kubernetes.io/default-container"]
				if !ok {
					continue
				}
				checked++
				found := false
				for _, container := range deployment.Spec.Template.Spec.Containers {
					found = found || container.Name == name
				}
				if !found {
					t.Errorf("Deployment %s: kubectl.kubernetes.io/default-container %q is not one of its containers",
						deployment.Name, name)
				}
			}
			if checked == 0 {
				t.Fatal("no Deployment with kubectl.kubernetes.io/default-container")
			}
		})
	}
}
