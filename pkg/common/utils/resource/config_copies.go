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
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// configCopyGuide has the steps to move the data. Without them, Doris can move
// tablets to a BE whose data is already copied, which loses these tablets.
const configCopyGuide = "https://github.com/apache/doris-operator/blob/master/doc/operation/persistent_volume.md#volumes-that-followed-another-configuration-file"

// ConfigCopyError names volumes that are not where Doris keeps its data. It
// contains only names and directories, so it can be shown to the user.
type ConfigCopyError struct {
	message string
}

func (e *ConfigCopyError) Error() string { return e.message }

// CheckDefaultDirectory rejects the update of an FE, BE or CN whose data can be
// inside the containers, because a volume is still at the default directory and
// Doris keeps its data elsewhere. An earlier Operator mounted it there if it
// could not read the configuration file. placed are the directories that the
// cluster chooses for volumes, and correct tells how to finish the correction.
func CheckDefaultDirectory(live *appsv1.StatefulSet, file, configMap string, data, placed []string, correct string) error {
	container := statefulContainer(live)
	if container == nil || readTemplateRecord(live) != nil {
		return nil
	}
	standard := DataDirectories(nil, dorisv1.ComponentType(container.Name))[0]
	mounted := slices.Clone(placed)
	atStandard := false
	for _, mount := range dataMounts(live) {
		mounted = append(mounted, mount.MountPath)
		atStandard = atStandard || path.Clean(mount.MountPath) == standard
	}
	if !atStandard || slices.Contains(placed, standard) || !slices.ContainsFunc(data, func(dir string) bool { return !InsideAny(dir, mounted) }) {
		return nil
	}
	return &ConfigCopyError{fmt.Sprintf("Doris keeps its data in %s (see %s in ConfigMap %q), but a volume of %s is mounted at the default directory %s. "+
		"An earlier Operator release does this if it cannot read the file. New Pods would lose the data that is only inside the containers, so the Operator does not update this component. "+
		"First move the data with the steps in %s. Then %s.",
		strings.Join(data, ", "), file, configMap, live.Name, standard, configCopyGuide, correct)}
}

// DefaultVolumesAnnotation marks a StatefulSet whose volumes stay at the default
// directories, although the configuration file names other ones.
const DefaultVolumesAnnotation = "doris.apache.org/default-volume-directories"

// RuntimeConfigAnnotation names the volume of a StatefulSet whose nodes keep the settings
// that are changed online.
const RuntimeConfigAnnotation = "doris.apache.org/runtime-config-storage"

// KeepsDefaultVolumes reports whether the claims of a StatefulSet only fit the
// default directories, because an earlier Operator chose them. Without the
// annotation, a new directory is a change by the user. Only the names of the
// volumes follow the directories. Other settings of the claims do not matter.
func KeepsDefaultVolumes(live *appsv1.StatefulSet, configured, defaults []corev1.PersistentVolumeClaim) bool {
	names := ClaimNames(live.Spec.VolumeClaimTemplates)
	return (readTemplateRecord(live) == nil || live.Annotations[DefaultVolumesAnnotation] != "") &&
		!slices.Equal(ClaimNames(configured), names) && slices.Equal(ClaimNames(defaults), names)
}

// MarkDefaultVolumes keeps the decision for later changes of the file.
func MarkDefaultVolumes(st *appsv1.StatefulSet, keep bool) {
	if keep {
		metav1.SetMetaDataAnnotation(&st.ObjectMeta, DefaultVolumesAnnotation, "true")
	}
}

// InsideAny reports whether dir is one of the mounts or below one.
func InsideAny(dir string, mounts []string) bool {
	return slices.ContainsFunc(mounts, func(mount string) bool {
		mount = strings.TrimSuffix(path.Clean(mount), "/")
		return path.Clean(dir) == mount || strings.HasPrefix(path.Clean(dir), mount+"/")
	})
}

// commonDirectory returns the deepest directory that contains all dirs.
func commonDirectory(dirs []string) string {
	common := strings.Split(path.Clean(dirs[0]), "/")
	for _, dir := range dirs[1:] {
		names := strings.Split(path.Clean(dir), "/")
		same := 0
		for same < min(len(common), len(names)) && common[same] == names[same] {
			same++
		}
		common = common[:same]
	}
	return path.Clean("/" + strings.Join(common, "/"))
}

// CheckConfigCopies rejects the update of a component whose data can be inside
// the containers, because an earlier Operator followed a copy of the
// configuration file that Doris does not read. New Pods would lose this data.
// config is the parsed file that Doris reads.
func CheckConfigCopies(spec *dorisv1.BaseSpec, files []ConfigFile, config map[string]interface{}, component dorisv1.ComponentType, live *appsv1.StatefulSet) error {
	used := UsedConfigFile(files)
	// If this Operator wrote the StatefulSet, a new directory is a change by the
	// user. A computation node stores no data.
	if used == nil || readTemplateRecord(live) != nil || IsComputationNode(config) {
		return nil
	}
	mounts := dataMounts(live)
	if len(mounts) == 0 {
		return nil
	}
	data := DataDirectories(config, component)
	if len(data) == 0 {
		return nil
	}
	// The earlier Operator followed the first file.
	if files[0].ConfigMap == used.ConfigMap {
		var placed []string
		for _, volume := range spec.PersistentVolumes {
			if volume.MountPath != "" {
				placed = append(placed, volume.MountPath)
			}
		}
		standard := DataDirectories(nil, component)[0]
		correct := "set the mountPath of this volume to " + commonDirectory(data)
		if commonDirectory(data) == "/" {
			correct = fmt.Sprintf("set storage_root_path to directories below %s and the mountPath of this volume to %s", standard, standard)
		}
		return CheckDefaultDirectory(live, GetDefaultResolveKey(component), used.ConfigMap.Name, data, placed, correct)
	}
	for i := range data {
		data[i] = path.Clean(data[i])
	}
	var mounted []string
	moves := false
	for _, mount := range mounts {
		dir := path.Clean(mount.MountPath)
		mounted = append(mounted, dir)
		// A volume without a mountPath follows the configuration file.
		pinned := slices.ContainsFunc(spec.PersistentVolumes, func(volume dorisv1.PersistentVolume) bool {
			return volume.Name == mount.Name && volume.MountPath != ""
		})
		moves = moves || !pinned && !slices.Contains(data, dir)
	}
	outside := slices.ContainsFunc(data, func(dir string) bool {
		return !slices.ContainsFunc(mounted, func(mount string) bool {
			return dir == mount || strings.HasPrefix(dir, mount+"/")
		})
	})
	if !moves && !outside {
		return nil
	}

	var copies, unused []string
	for _, file := range files {
		copies = append(copies, fmt.Sprintf("%q (%s)", file.ConfigMap.Name, file.Dir))
		if file.ConfigMap != used.ConfigMap {
			unused = append(unused, fmt.Sprintf("%q", file.ConfigMap.Name))
		}
	}
	// The names of the claims depend on the directories if there are several, and
	// a StatefulSet cannot change them.
	renamed := slices.ContainsFunc(ComponentVolumes(spec, config, component), func(volume dorisv1.PersistentVolume) bool {
		return !slices.ContainsFunc(live.Spec.VolumeClaimTemplates, func(claim corev1.PersistentVolumeClaim) bool { return claim.Name == volume.Name })
	})
	correct := ""
	if !moves || renamed {
		correct = fmt.Sprintf("list the volumes in persistentVolumes with their current names and the mountPath for %s and ", strings.Join(data, ", "))
	}
	return &ConfigCopyError{fmt.Sprintf("%s is in the ConfigMaps %s. Doris reads the one in %s and keeps its data in %s, "+
		"but the volumes of %s are mounted at %s. New Pods would lose the data that is only inside the containers, so the Operator does not update this component. "+
		"First move the data with the steps in %s. Then %sremove %s from configMapInfo. "+
		"If this image reads another directory than %s, remove the copies that it does not read instead.",
		GetDefaultResolveKey(component), strings.Join(copies, ", "), used.Dir, strings.Join(data, ", "),
		live.Name, strings.Join(mounted, ", "), configCopyGuide, correct, strings.Join(unused, ", "), used.Dir)}
}
