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
	"fmt"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"testing"
)

// The volumes of running Pods are mounted at these names. Earlier releases remove
// one slash only, and any other spelling would replace the Pods.
func TestDataDirectoriesKeepExtraSlashes(t *testing.T) {
	for component, key := range map[dorisv1.ComponentType]string{dorisv1.Component_FE: "meta_dir", dorisv1.Component_BE: "storage_root_path", dorisv1.Component_CN: "storage_root_path"} {
		for configured, want := range map[string]string{"/data/x": "/data/x", "/data/x/": "/data/x", "/data/x//": "/data/x/", " /data/x/// ": "/data/x//"} {
			if got := DataDirectories(map[string]interface{}{key: configured}, component); len(got) != 1 || got[0] != want {
				t.Errorf("%s with %s = %q: got %q, want %q", component, key, configured, got, want)
			}
		}
	}
}

func Test_BuildPVCAnnotations(t *testing.T) {
	test := dorisv1.PersistentVolume{
		Name:      "test",
		MountPath: "/etc/doris",
		Annotations: NewAnnotations(Annotations{
			"test": "test",
		}),
		PVCProvisioner: "Operator",
	}

	anno := buildPVCAnnotations(test)
	if _, ok := anno[PVCManagerAnnotationLegacy]; !ok {
		t.Errorf("buildPVCAnnotations failed, not \"PVCManagerAnnotationLegacy\" annotation.")
	}
}

func Test_Result(t *testing.T) {
	res := ctrl.Result{}
	if res.IsZero() {
		fmt.Println("test true")
	}
}
