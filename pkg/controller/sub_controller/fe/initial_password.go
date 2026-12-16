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

package fe

import (
	_ "embed"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

const (
	rootInitName     = "prepare-initial-root-password"
	rootSecretVolume = "initial-root-credentials"
	rootConfigVolume = "initial-root-config"
)

//go:embed initial_password.sh
var initialPasswordScript string

// Validate the user's configuration before the other initializers replace its mounts.
func validateInitialRootPassword(class string, config map[string]interface{}, st *appsv1.StatefulSet) error {
	if len(validation.IsDNS1123Subdomain(class)) != 0 {
		return fmt.Errorf("initialRootPasswordSecretProviderClass must be a SecretProviderClass name in the FE namespace")
	}
	if _, found := config["initial_root_password"]; found {
		return fmt.Errorf("initialRootPasswordSecretProviderClass conflicts with initial_root_password in fe.conf")
	}

	pod := &st.Spec.Template.Spec
	reserved := func(name string) bool { return name == rootSecretVolume || name == rootConfigVolume }
	for _, v := range pod.Volumes {
		if reserved(v.Name) {
			return fmt.Errorf("volume name %s is reserved for initialRootPasswordSecretProviderClass", v.Name)
		}
	}
	for _, claim := range st.Spec.VolumeClaimTemplates {
		if reserved(claim.Name) {
			return fmt.Errorf("claim name %s is reserved for initialRootPasswordSecretProviderClass", claim.Name)
		}
	}

	// The FE entrypoint copies the staged fe.conf from CONFIGMAP_MOUNT_PATH
	// into the image's conf directory. A direct mount can mask either file.
	main := &pod.Containers[0]
	const home = resource.DEFAULT_ROOT_PATH + "/fe"
	defaults := map[string]string{
		"CONFIGMAP_MOUNT_PATH":  resource.ConfigEnvPath,
		resource.DORIS_ROOT_KEY: resource.DEFAULT_ROOT_PATH,
		"DORIS_HOME":            home,
	}
	for _, env := range main.Env {
		if expected, ok := defaults[env.Name]; ok && (env.ValueFrom != nil || path.Clean(env.Value) != expected) {
			return fmt.Errorf("initialRootPasswordSecretProviderClass requires the default %s", env.Name)
		}
	}
	for _, m := range main.VolumeMounts {
		p := path.Clean(m.MountPath)
		// Only dereference Kubernetes-projected files, never arbitrary PVC
		// symlinks that could point into the CSI mount inside the initializer.
		if p == resource.ConfigEnvPath && !slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool {
			return v.Name == m.Name && (v.ConfigMap != nil || v.Secret != nil)
		}) {
			return fmt.Errorf("initialRootPasswordSecretProviderClass requires a ConfigMap or Secret for mounted FE configuration")
		}
		if p == resource.DEFAULT_ROOT_PATH || p == home || p == home+"/conf" ||
			strings.HasPrefix(p, home+"/conf/") || p == resource.ConfigEnvPath+"/fe.conf" || p == resource.ConfigEnvPath+"/fe_custom.conf" {
			return fmt.Errorf("initialRootPasswordSecretProviderClass cannot be used with direct FE configuration mounts")
		}
	}
	return nil
}

// Run last so the hash never enters the heap or persistent runtime configuration stages.
func prepareInitialRootPassword(class string, pod *corev1.PodSpec) {
	main := &pod.Containers[0]
	init := corev1.Container{
		Name: rootInitName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
		Command:   []string{"/bin/bash", "-ec", initialPasswordScript},
		Resources: main.Resources, SecurityContext: resource.UnprivilegedInitSecurityContext(main.SecurityContext),
		VolumeMounts: []corev1.VolumeMount{
			{Name: rootSecretVolume, MountPath: "/root-credentials", ReadOnly: true},
			{Name: rootConfigVolume, MountPath: "/root-prepared"},
		},
	}
	prepared := corev1.VolumeMount{Name: rootConfigVolume, MountPath: resource.ConfigEnvPath, ReadOnly: true}
	found := false
	for i, m := range main.VolumeMounts {
		switch path.Clean(m.MountPath) {
		case resource.ConfigEnvPath:
			m.MountPath = "/root-source"
			m.ReadOnly = true
			init.VolumeMounts = append(init.VolumeMounts, m)
			main.VolumeMounts[i] = prepared
			found = true
		case runtimeconfig.RuntimeDir:
			// fe_custom.conf is loaded after fe.conf. Check the same per-Pod
			// subdirectory as the FE without granting write access to the PVC.
			m.ReadOnly = true
			init.VolumeMounts = append(init.VolumeMounts, m)
			init.Env = append(init.Env, corev1.EnvVar{Name: resource.POD_NAME, ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			}})
		}
	}
	if !found {
		main.VolumeMounts = append(main.VolumeMounts, prepared)
	}
	pod.Volumes = append(pod.Volumes,
		corev1.Volume{Name: rootSecretVolume, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
			Driver: "secrets-store.csi.k8s.io", ReadOnly: ptr.To(true),
			VolumeAttributes: map[string]string{"secretProviderClass": class},
		}}},
		corev1.Volume{Name: rootConfigVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory,
		}}},
	)
	pod.InitContainers = append(pod.InitContainers, init)
}
