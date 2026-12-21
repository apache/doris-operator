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
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
)

func TestSharedDriverMounts(t *testing.T) {
	claims := []v1.SharedPersistentVolumeClaim{{
		PersistentVolumeClaimName: "jars",
		SupportComponents:         []v1.ComponentType{v1.Component_FE, v1.Component_BE},
	}}
	for _, tc := range []struct {
		role       v1.ComponentType
		path, want string
		readOnly   bool
	}{
		{v1.Component_FE, "${DORIS_HOME}/jdbc_drivers/", "/opt/apache-doris/fe/jdbc_drivers", true},
		{v1.Component_BE, "${DORIS_HOME}/jdbc_drivers", "/opt/apache-doris/be/jdbc_drivers", true},
		{v1.Component_BE, "$DORIS_HOME/jdbc_drivers/", "/opt/apache-doris/be/jdbc_drivers", false},
		{v1.Component_FE, "/legacy//jars", "/legacy//jars", false},
		{v1.Component_CN, "/shared", "", true},
	} {
		claims[0].MountPath = tc.path
		claims[0].ReadOnly = tc.readOnly
		volumes, mounts, paths := BuildSharedVolumesAndVolumeMounts(claims, tc.role)
		if tc.want == "" {
			if len(volumes)+len(mounts)+len(paths) != 0 {
				t.Fatal("claim leaked to an unselected component")
			}
			continue
		}
		if len(volumes) != 1 || len(mounts) != 1 || len(paths) != 1 {
			t.Fatalf("%s: missing mount", tc.role)
		}
		pvc := volumes[0].PersistentVolumeClaim
		if pvc == nil || pvc.ClaimName != "jars" || mounts[0].Name != volumes[0].Name || pvc.ReadOnly != tc.readOnly || mounts[0].ReadOnly != tc.readOnly || mounts[0].MountPath != tc.want || paths[0] != tc.want {
			t.Fatalf("%s %s: unexpected PVC %+v mount %+v paths %v", tc.role, tc.path, pvc, mounts, paths)
		}
	}
	claims[0].SupportComponents = nil
	if _, mounts, _ := BuildSharedVolumesAndVolumeMounts(claims, v1.Component_CN); len(mounts) != 1 {
		t.Fatal("empty selection should mount on all components")
	}
}
