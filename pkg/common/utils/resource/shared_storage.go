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
	"slices"
	"strconv"
	"strings"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

// SharedStorage describes what the main container will actually mount.
// The claim templates must still include all per-ordinal volumes.
type SharedStorage struct {
	Component v1.ComponentType
	Mounts    []core.VolumeMount
	Data      []string
}

func HasSharedVolume(dc *v1.DorisCluster, role v1.ComponentType) bool {
	for _, claim := range dc.Spec.SharedPersistentVolumeClaims {
		if selectsComponent(claim, role) {
			return true
		}
	}
	return false
}

func selectsComponent(claim v1.SharedPersistentVolumeClaim, role v1.ComponentType) bool {
	return len(claim.SupportComponents) == 0 || slices.Contains(claim.SupportComponents, role)
}

func PlanSharedStorage(dc *v1.DorisCluster, role v1.ComponentType, config map[string]interface{}) SharedStorage {
	_, mounts, _ := BuildSharedVolumesAndVolumeMounts(dc.Spec.SharedPersistentVolumeClaims, role)
	return SharedStorage{Component: role, Mounts: mounts, Data: DataDirectories(config, role)}
}

// MountConflict is a shared PVC at the directory of a volume, or at a directory
// that Doris or the Operator uses. Volume is empty for such a directory.
type MountConflict struct {
	Shared       core.VolumeMount
	Path, Volume string
	component    v1.ComponentType
}

func (c *MountConflict) Error() string {
	if c.Volume == "" {
		return fmt.Sprintf("shared PVC %q at %q overlaps protected %s directory %q", c.Shared.Name, c.Shared.MountPath, c.component, c.Path)
	}
	return fmt.Sprintf("shared PVC %q at %q overlaps volume %q at %q", c.Shared.Name, c.Shared.MountPath, c.Volume, c.Path)
}

// Compare whole path components so /data and /data2 can coexist.
func overlaps(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (s SharedStorage) protected() []string {
	dirs := []string{ConfigEnvPath, getDefaultDorisHome(s.Component) + "/conf", POD_INFO_PATH}
	return append(dirs, s.Data...)
}

// Validate is called both before permission migration and after all helpers
// have added their volumes. Read-only mounts can hide data just as writable
// ones can. Volume names are Pod-wide, mount paths are per container.
func (s SharedStorage) Validate(st *apps.StatefulSet) error {
	if len(s.Mounts) == 0 {
		return nil
	}
	pod := &st.Spec.Template.Spec
	if len(pod.Containers) == 0 {
		return fmt.Errorf("cannot verify shared PVCs without a component container")
	}
	protected := s.protected()
	names := make(map[string]bool)
	for _, m := range s.Mounts {
		if !path.IsAbs(m.MountPath) || path.Clean(m.MountPath) == "/" || strings.Contains(m.MountPath, "$") || len(validation.IsDNS1123Label(m.Name)) != 0 {
			return fmt.Errorf("invalid shared PVC %q at %q: use a DNS label for the volume name and a dedicated absolute directory", m.Name, m.MountPath)
		}
		if names[m.Name] {
			return fmt.Errorf("duplicate shared volume name %q", m.Name)
		}
		names[m.Name] = true
		for _, dir := range protected {
			if !path.IsAbs(dir) || strings.Contains(dir, "$") {
				return fmt.Errorf("cannot resolve protected %s directory %q to an absolute path", s.Component, dir)
			}
			if overlaps(m.MountPath, dir) {
				return &MountConflict{Shared: m, Path: dir, component: s.Component}
			}
		}
	}
	if err := s.checkClaimTemplates(st, names); err != nil {
		return err
	}
	return s.checkMounts(pod, names)
}

func (s SharedStorage) checkClaimTemplates(st *apps.StatefulSet, names map[string]bool) error {
	for _, t := range st.Spec.VolumeClaimTemplates {
		if names[t.Name] {
			return fmt.Errorf("shared volume %q shadows a component claim template", t.Name)
		}
		// Also reject aliases of per-ordinal claims, including retained
		// ones outside the current replica count.
		prefix := BuildPVCName(st.Name, "", t.Name)
		for _, m := range s.Mounts {
			if suffix, ok := strings.CutPrefix(m.Name, prefix); ok {
				if n, err := strconv.ParseUint(suffix, 10, 32); err == nil && strconv.FormatUint(n, 10) == suffix {
					return fmt.Errorf("shared PVC %q belongs to component claim template %q", m.Name, t.Name)
				}
			}
		}
		if ptr.Deref(t.Spec.VolumeMode, core.PersistentVolumeFilesystem) == core.PersistentVolumeBlock {
			return fmt.Errorf("component volume %q uses Block for a directory", t.Name)
		}
	}
	return nil
}

func (s SharedStorage) checkMounts(pod *core.PodSpec, names map[string]bool) error {
	for _, m := range s.Mounts {
		found := false
		for _, vol := range pod.Volumes {
			if vol.Name != m.Name {
				continue
			}
			if found || vol.PersistentVolumeClaim == nil || vol.PersistentVolumeClaim.ClaimName != m.Name || vol.PersistentVolumeClaim.ReadOnly != m.ReadOnly {
				return fmt.Errorf("shared PVC %q conflicts with a managed volume name", m.Name)
			}
			found = true
		}
		if !found {
			return fmt.Errorf("missing shared volume %q", m.Name)
		}
		found = false
		for _, other := range pod.Containers[0].VolumeMounts {
			if other == m && !found {
				found = true
				continue
			}
			if !overlaps(m.MountPath, other.MountPath) {
				continue
			}
			// Nesting two external directories has historically been allowed.
			// It cannot hide a protected path after the checks above.
			if names[other.Name] && path.Clean(other.MountPath) != path.Clean(m.MountPath) {
				continue
			}
			return &MountConflict{Shared: m, Path: other.MountPath, Volume: other.Name, component: s.Component}
		}
		if !found {
			return fmt.Errorf("shared PVC %q is no longer mounted at %q", m.Name, m.MountPath)
		}
	}
	return nil
}

// Nested reports external mounts that might hide one another's files.
func (s SharedStorage) Nested() bool {
	for i, m := range s.Mounts {
		for _, other := range s.Mounts[:i] {
			if overlaps(m.MountPath, other.MountPath) {
				return true
			}
		}
	}
	return false
}

// DottedTemplate identifies previously truncated data paths on upgrades.
func (s SharedStorage) DottedTemplate(dc *v1.DorisCluster) bool {
	return slices.ContainsFunc(s.Data, func(dir string) bool { return strings.Contains(dir, ".") }) &&
		slices.ContainsFunc(getBaseSpecFromCluster(dc, s.Component).PersistentVolumes, func(v v1.PersistentVolume) bool { return v.MountPath == "" })
}

// LegacyOverlap requires an observed pair of mounts, including access flags
// and the external source. A template of the same name takes precedence over
// a Pod volume and cannot prove an external mount.
func (s SharedStorage) LegacyOverlap(st, live *apps.StatefulSet) bool {
	if !slices.Equal(ClaimNames(st.Spec.VolumeClaimTemplates), ClaimNames(live.Spec.VolumeClaimTemplates)) {
		return false
	}
	pod := &live.Spec.Template.Spec
	if len(st.Spec.Template.Spec.Containers) == 0 || len(pod.Containers) == 0 || pod.Containers[0].Name != string(s.Component) {
		return false
	}
	sharedNames := map[string]bool{}
	for _, shared := range s.Mounts {
		sharedNames[shared.Name] = true
		if slices.ContainsFunc(live.Spec.VolumeClaimTemplates, func(t core.PersistentVolumeClaim) bool { return t.Name == shared.Name }) {
			return false
		}
		if !slices.ContainsFunc(pod.Volumes, func(v core.Volume) bool {
			return v.Name == shared.Name && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == shared.Name && v.PersistentVolumeClaim.ReadOnly == shared.ReadOnly
		}) || !slices.Contains(pod.Containers[0].VolumeMounts, shared) {
			return false
		}
	}
	for _, shared := range s.Mounts {
		for _, other := range st.Spec.Template.Spec.Containers[0].VolumeMounts {
			if sharedNames[other.Name] {
				continue
			}
			if overlaps(shared.MountPath, other.MountPath) && slices.Contains(pod.Containers[0].VolumeMounts, other) {
				return true
			}
		}
	}
	return false
}

// Finish checks the submitted template, including runtime config, CSI and
// extensions that were not present when permissions were planned.
func (s SharedStorage) Finish(st *apps.StatefulSet, ext *v1.PodExtensions, field string) (*apps.StatefulSet, error) {
	st, err := WithPodExtensions(st, ext, field)
	if err != nil {
		return nil, err
	}
	if err = s.Validate(st); err != nil {
		return nil, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: %w. Use a separate shared directory", st.Name, err))
	}
	return st, nil
}
