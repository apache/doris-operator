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
	_ "embed"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// PreparedConfigDir has the configuration files while the preparation scripts run.
	PreparedConfigDir = "/var/lib/doris/config-prepared"
	// configSourceDir has the files that the user has mounted, if there are any.
	configSourceDir = "/var/lib/doris/config-source"

	preparedConfigVolume = "doris-config-prepared"
	prepareArg0          = "doris-prepare"
)

//go:embed prepare_config.sh
var prepareConfigScript string

// ConfigMountPath returns the directory from which the image takes its configuration files.
func ConfigMountPath(main *corev1.Container) string {
	dir := config_env_path
	for _, env := range main.Env {
		if env.Name == config_env_name && env.Value != "" {
			dir = env.Value
		}
	}
	return path.Clean(dir)
}

// PrepareConfig gives a component container its own copy of fe.conf or be.conf, which
// script can change in PreparedConfigDir. The scripts of several calls run in this order.
// They run at each start of the container, before Doris. An init container runs only once
// in a Pod, so a container that fails because of its configuration file, and then starts
// again in the same Pod, would never get the corrected file.
func PrepareConfig(pod *corev1.PodSpec, main *corev1.Container, component, script string) error {
	if prepareSteps(main.Command) == 0 {
		if slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == preparedConfigVolume }) {
			return fmt.Errorf("the Operator needs the volume name %s for itself. Rename your volume or ConfigMap", preparedConfigVolume)
		}
		// In memory, because the file can have the hash of the initial root password.
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: preparedConfigVolume, VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}})
		dir := ConfigMountPath(main)
		for i := range main.VolumeMounts {
			// Kubernetes cannot mount anything below a read-only volume.
			if m := &main.VolumeMounts[i]; InsideAny(m.MountPath, []string{dir}) {
				m.MountPath = configSourceDir + strings.TrimPrefix(path.Clean(m.MountPath), dir)
			}
		}
		main.VolumeMounts = append(main.VolumeMounts,
			// Read-only like a ConfigMap. Otherwise some images add enable_fqdn_mode = true to
			// the file of a cluster in IP mode, and FE cannot join any more.
			corev1.VolumeMount{Name: preparedConfigVolume, MountPath: dir, ReadOnly: true},
			corev1.VolumeMount{Name: preparedConfigVolume, MountPath: PreparedConfigDir})
		// The Pod status then says why a preparation has failed.
		if main.TerminationMessagePolicy == "" || main.TerminationMessagePolicy == corev1.TerminationMessageReadFile {
			main.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
		}
		addPrepareStep(main, "component="+component+"\n"+prepareConfigScript)
	}
	if script != "" {
		addPrepareStep(main, script)
	}
	return nil
}

// addPrepareStep runs a script in PreparedConfigDir. The subshell keeps its variables and
// its working directory away from Doris.
func addPrepareStep(main *corev1.Container, script string) {
	RunBeforeDoris(main, "/bin/bash", "-ec", "(\ncd "+PreparedConfigDir+"\n"+script+"\n)\nexec \"$@\"", prepareArg0)
}

// RunBeforeDoris puts a command that ends with exec "$@" between the preparation scripts
// and the entrypoint of the image.
func RunBeforeDoris(main *corev1.Container, command ...string) {
	main.Command = slices.Insert(slices.Clone(main.Command), prepareSteps(main.Command), command...)
}

// prepareSteps returns how many arguments of a command belong to the preparation scripts.
func prepareSteps(command []string) int {
	n := 0
	for n+4 <= len(command) && command[n+3] == prepareArg0 {
		n += 4
	}
	return n
}
