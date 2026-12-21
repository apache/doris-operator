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
	"path"
	"strings"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/doris"
)

// SharedPVCProtectedPaths includes claims before the legacy shared-path
// exclusion. Otherwise the very mount we need to protect may already be gone.
func SharedPVCProtectedPaths(cluster *v1.DorisCluster, component v1.ComponentType, config map[string]interface{}) []string {
	spec := getBaseSpecFromCluster(cluster, component)
	protected := []string{ConfigEnvPath, POD_INFO_PATH, basic_auth_path, getDefaultDorisHome(component) + "/conf"}
	mounts := buildVolumeMounts(*spec, nil, config, component)
	_, configs := getMultiConfigVolumeAndVolumeMount(&spec.ConfigMapInfo, component)
	_, secrets := getMultiSecretVolumeAndVolumeMount(spec, component)
	for _, mount := range append(append(mounts, configs...), secrets...) {
		protected = append(protected, mount.MountPath)
	}
	// The configuration can place data outside a claim (e.g. emptyDir).
	switch component {
	case v1.Component_FE:
		protected = append(protected, fe_meta_path)
		if value, ok := config["meta_dir"].(string); ok {
			protected = append(protected, value)
		}
	case v1.Component_BE, v1.Component_CN:
		protected = append(protected, be_storage_path)
		if value, ok := config["storage_root_path"].(string); ok {
			protected = append(protected, doris.ResolveStorageRootPath(value)...)
		}
	}
	return protected
}

func MountPathsOverlap(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	return a == "/" || b == "/" || a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
