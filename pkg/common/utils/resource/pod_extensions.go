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
	"path"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// WithPodExtensions is the last step of StatefulSet rendering. At this point
// migration, config preparation and the workload group helper own their mounts.
// Earlier steps must never copy user-supplied volumes into privileged helpers.
func WithPodExtensions(st *appsv1.StatefulSet, ext *dorisv1.PodExtensions, field string) (*appsv1.StatefulSet, error) {
	if ext.Empty() {
		return st, nil
	}
	if err := ext.ValidatePodExtensions(field); err != nil {
		return nil, condition.Block(condition.ReasonInvalidConfiguration, err)
	}
	if err := validateTemplateConflicts(st, ext); err != nil {
		return nil, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s.%w", field, err))
	}

	pod := &st.Spec.Template.Spec
	// Pod builders place the Doris container first. Only explicitly named
	// extra volumes are visible to custom initializers.
	main := &pod.Containers[0]
	extra := ext.DeepCopy()
	for _, v := range extra.ExtraVolumes {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: v.Name, VolumeSource: corev1.VolumeSource{
			Secret: v.Secret, ConfigMap: v.ConfigMap, EmptyDir: v.EmptyDir,
		}})
	}
	for i := range extra.InitContainers {
		c := &extra.InitContainers[i]
		if c.SecurityContext == nil {
			c.SecurityContext = &corev1.SecurityContext{}
		}
		c.SecurityContext.AllowPrivilegeEscalation = ptr.To(false)
		c.SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	}
	pod.InitContainers = append(pod.InitContainers, extra.InitContainers...)
	main.VolumeMounts = append(main.VolumeMounts, extra.ExtraVolumeMounts...)
	return st, nil
}

func validateTemplateConflicts(st *appsv1.StatefulSet, ext *dorisv1.PodExtensions) error {
	pod := &st.Spec.Template.Spec
	if len(pod.Containers) == 0 {
		return fmt.Errorf("initContainers require a main container")
	}
	containers := map[string]bool{DefaultSystemInitContainerName: true, SystemInitContainerName: true}
	for _, c := range pod.Containers {
		containers[c.Name] = true
	}
	for _, c := range pod.InitContainers {
		containers[c.Name] = true
	}
	for i, c := range ext.InitContainers {
		if containers[c.Name] {
			return fmt.Errorf("initContainers[%d].name %q is reserved by the Operator", i, c.Name)
		}
		nonRoot := false
		var uid *int64
		if sc := pod.SecurityContext; sc != nil {
			nonRoot = ptr.Deref(sc.RunAsNonRoot, false)
			uid = sc.RunAsUser
		}
		if sc := c.SecurityContext; sc != nil {
			nonRoot = ptr.Deref(sc.RunAsNonRoot, nonRoot)
			if sc.RunAsUser != nil {
				uid = sc.RunAsUser
			}
		}
		if nonRoot && uid != nil && *uid == 0 {
			return fmt.Errorf("initContainers[%d].securityContext: runAsNonRoot conflicts with UID 0", i)
		}
	}
	volumes := map[string]bool{}
	for _, v := range pod.Volumes {
		volumes[v.Name] = true
	}
	for _, v := range st.Spec.VolumeClaimTemplates {
		volumes[v.Name] = true
	}
	for i, v := range ext.ExtraVolumes {
		if volumes[v.Name] {
			return fmt.Errorf("extraVolumes[%d].name %q conflicts with a managed volume or claim", i, v.Name)
		}
	}
	// A parent mount can hide a managed directory. A child mount can also
	// replace individual files beneath a mounted configuration or data path.
	protected := []string{ConfigEnvPath, basic_auth_path, POD_INFO_PATH, fe_meta_path, be_storage_path,
		DEFAULT_ROOT_PATH + "/fe/conf", DEFAULT_ROOT_PATH + "/be/conf", DEFAULT_ROOT_PATH + "/ms/conf", DEFAULT_ROOT_PATH + "/broker/conf"}
	for _, m := range pod.Containers[0].VolumeMounts {
		protected = append(protected, path.Clean(m.MountPath))
	}
	for i, m := range ext.ExtraVolumeMounts {
		for _, p := range protected {
			if p == m.MountPath || strings.HasPrefix(m.MountPath, p+"/") || strings.HasPrefix(p, m.MountPath+"/") {
				return fmt.Errorf("extraVolumeMounts[%d].mountPath %q overlaps managed path %q", i, m.MountPath, p)
			}
		}
	}
	return nil
}
