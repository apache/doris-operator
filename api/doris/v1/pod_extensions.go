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

package v1

import (
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

// PodExtensions are shared by DorisCluster and DorisDisaggregatedCluster components.
type PodExtensions struct {
	// InitContainers run in order after the Operator's initialization steps.
	// These are ordinary, unprivileged init containers. Mount only ExtraVolumes.
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// ExtraVolumes declares additional Secret, ConfigMap or emptyDir volumes.
	ExtraVolumes []ExtraVolume `json:"extraVolumes,omitempty"`

	// ExtraVolumeMounts exposes selected extra volumes to the main container.
	ExtraVolumeMounts []corev1.VolumeMount `json:"extraVolumeMounts,omitempty"`
}

// ExtraVolume exposes exactly one volume source to the component.
// +kubebuilder:validation:MinProperties=2
// +kubebuilder:validation:MaxProperties=2
type ExtraVolume struct {
	Name      string                        `json:"name"`
	Secret    *corev1.SecretVolumeSource    `json:"secret,omitempty"`
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`
	EmptyDir  *corev1.EmptyDirVolumeSource  `json:"emptyDir,omitempty"`
}

// ValidatePodExtensions checks the same user input at admission and when the
// webhook is disabled. The renderer also checks the final Operator-owned mounts.
func (p *PodExtensions) ValidatePodExtensions(field string) error {
	names := make(map[string]bool)
	for i, v := range p.ExtraVolumes {
		key := fmt.Sprintf("%s.extraVolumes[%d]", field, i)
		if len(validation.IsDNS1123Label(v.Name)) != 0 || names[v.Name] {
			return fmt.Errorf("%s.name must be a unique DNS label, got %q", key, v.Name)
		}
		names[v.Name] = true
		sources := 0
		if v.EmptyDir != nil {
			sources++
		}
		if v.Secret != nil {
			sources++
			if len(validation.IsDNS1123Subdomain(v.Secret.SecretName)) != 0 {
				return fmt.Errorf("%s.secret.secretName must be a valid Secret name", key)
			}
		}
		if v.ConfigMap != nil {
			sources++
			if len(validation.IsDNS1123Subdomain(v.ConfigMap.Name)) != 0 {
				return fmt.Errorf("%s.configMap.name must be a valid ConfigMap name", key)
			}
		}
		if sources != 1 {
			return fmt.Errorf("%s must specify exactly one of secret, configMap and emptyDir", key)
		}
	}
	if err := validateExtraMounts(field+".extraVolumeMounts", p.ExtraVolumeMounts, names); err != nil {
		return err
	}
	containers := make(map[string]bool)
	for i, c := range p.InitContainers {
		key := fmt.Sprintf("%s.initContainers[%d]", field, i)
		if len(validation.IsDNS1123Label(c.Name)) != 0 || containers[c.Name] {
			return fmt.Errorf("%s.name must be a unique DNS label, got %q", key, c.Name)
		}
		containers[c.Name] = true
		if strings.TrimSpace(c.Image) == "" {
			return fmt.Errorf("%s.image is required", key)
		}
		if c.RestartPolicy != nil || c.Lifecycle != nil || c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil {
			return fmt.Errorf("%s must run to completion without restartPolicy, lifecycle or probes", key)
		}
		if len(c.VolumeDevices) != 0 {
			return fmt.Errorf("%s.volumeDevices is unsupported, use volumeMounts with extraVolumes", key)
		}
		if sc := c.SecurityContext; sc != nil {
			if ptr.Deref(sc.Privileged, false) || ptr.Deref(sc.AllowPrivilegeEscalation, false) ||
				(sc.Capabilities != nil && len(sc.Capabilities.Add) != 0) ||
				(sc.WindowsOptions != nil && ptr.Deref(sc.WindowsOptions.HostProcess, false)) ||
				ptr.Deref(sc.ProcMount, corev1.DefaultProcMount) != corev1.DefaultProcMount {
				return fmt.Errorf("%s.securityContext must be unprivileged without added capabilities or privilege escalation", key)
			}
		}
		if err := validateExtraMounts(key+".volumeMounts", c.VolumeMounts, names); err != nil {
			return err
		}
	}
	return nil
}

func validateExtraMounts(field string, mounts []corev1.VolumeMount, volumes map[string]bool) error {
	seen := make(map[string]bool)
	for i, m := range mounts {
		if !volumes[m.Name] {
			return fmt.Errorf("%s[%d].name %q must reference an extraVolumes entry", field, i, m.Name)
		}
		if !path.IsAbs(m.MountPath) || m.MountPath == "/" || path.Clean(m.MountPath) != m.MountPath || strings.Contains(m.MountPath, ":") || seen[m.MountPath] {
			return fmt.Errorf("%s[%d].mountPath must be a unique clean absolute path below /, got %q", field, i, m.MountPath)
		}
		seen[m.MountPath] = true
		if ptr.Deref(m.MountPropagation, corev1.MountPropagationNone) != corev1.MountPropagationNone {
			return fmt.Errorf("%s[%d].mountPropagation must be None", field, i)
		}
		if m.SubPath != "" && m.SubPathExpr != "" {
			return fmt.Errorf("%s[%d] cannot set both subPath and subPathExpr", field, i)
		}
		for _, sub := range []string{m.SubPath, m.SubPathExpr} {
			if path.IsAbs(sub) || strings.Contains("/"+sub+"/", "/../") {
				return fmt.Errorf("%s[%d] requires a relative subpath without ..", field, i)
			}
		}
	}
	return nil
}

// Empty reports whether a component uses the optional Pod extensions.
func (p *PodExtensions) Empty() bool {
	return len(p.InitContainers) == 0 && len(p.ExtraVolumes) == 0 && len(p.ExtraVolumeMounts) == 0
}
