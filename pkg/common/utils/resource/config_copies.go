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

// CheckConfigCopies rejects the update of a component whose data can be inside
// the containers, because an earlier Operator followed a copy of the
// configuration file that Doris does not read. New Pods would lose this data.
// config is the parsed file that Doris reads.
func CheckConfigCopies(spec *dorisv1.BaseSpec, files []ConfigFile, config map[string]interface{}, component dorisv1.ComponentType, live *appsv1.StatefulSet) error {
	used := UsedConfigFile(files)
	// The earlier Operator followed the first file. If Doris reads it as well, or
	// if this Operator wrote the StatefulSet, a new directory is a change by the
	// user. A computation node stores no data.
	if used == nil || files[0].ConfigMap == used.ConfigMap || readTemplateRecord(live) != nil || IsComputationNode(config) {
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
		getDefaultResolveKey(component), strings.Join(copies, ", "), used.Dir, strings.Join(data, ", "),
		live.Name, strings.Join(mounted, ", "), configCopyGuide, correct, strings.Join(unused, ", "), used.Dir)}
}
