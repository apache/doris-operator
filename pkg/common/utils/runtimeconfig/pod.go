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

// Package runtimeconfig keeps the settings that are changed online in Doris beyond a
// restart, if the user asks for it. Doris saves them in a file next to its configuration
// file, which ends with the container. Here that file is on a volume.
package runtimeconfig

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	RuntimeDir   = "/var/lib/doris/runtime-config"
	storeDir     = ".doris-runtime-config"
	configVolume = "runtime-config-prepared"
	initName     = "prepare-runtime-config"
)

//go:embed prepare.sh
var prepareScript string

// storage is the volume that has the online settings of the nodes of a StatefulSet.
type storage struct {
	Volume  string `json:"volume"`
	Claim   string `json:"claim"`
	SubPath string `json:"subPath,omitempty"`
	// Requested is false if an unreleased Operator chose to keep the settings.
	Requested bool `json:"requested,omitempty"`
}

// storageOf returns the storage that a StatefulSet has now. Without one, the volume is empty.
func storageOf(st *appsv1.StatefulSet) (s storage) {
	_ = json.Unmarshal([]byte(st.Annotations[resource.RuntimeConfigAnnotation]), &s)
	return s
}

// directory is where Doris keeps the settings of a Pod on the volume.
func (s storage) directory(pod string) string { return path.Join(s.SubPath, storeDir, pod) }

// component returns the directory of a container in the image, and "" for a container that
// keeps no online settings. The meta service is one of these: with such a file, the meta
// service of Doris 3.0.5 ignores the settings of its configuration file.
func component(container string) string {
	switch container {
	case "fe":
		return "fe"
	case "be", "compute":
		return "be"
	}
	return ""
}

func home(kind string) string { return "/opt/apache-doris/" + kind }

// places says for each container which volumes can have the settings.
var places = map[string]string{
	"fe":      "the metadata or the log directory of FE",
	"be":      "a storage directory or the log directory of BE",
	"compute": "the log directory of BE (not for the file cache, which Doris can clear)",
}

// wanted reports whether the nodes keep the settings, and whether the user asked for it.
func wanted(cluster client.Object, live storage) (on, requested bool) {
	var enabled *bool
	switch o := cluster.(type) {
	case *v1.DorisCluster:
		if persistence := o.Spec.RuntimeConfigPersistence; persistence != nil {
			enabled = &persistence.Enabled
		}
	case *dv1.DorisDisaggregatedCluster:
		if persistence := o.Spec.RuntimeConfigPersistence; persistence != nil {
			enabled = &persistence.Enabled
		}
	}
	if enabled != nil {
		return *enabled, true
	}
	// Unreleased Operators did it for every new cluster. These clusters go on.
	return live.Volume != "" && !live.Requested, false
}

func block(format string, args ...any) error {
	return condition.Block(condition.ReasonRuntimeConfigPersistenceBlocked, fmt.Errorf(format+", or set runtimeConfigPersistence.enabled to false", args...))
}

// Prepare changes the Pod template of a cluster that keeps the online settings, so that
// they are on a volume. It never changes the ConfigMaps or the claims of the user.
func Prepare(ctx context.Context, c client.Client, cluster client.Object, st *appsv1.StatefulSet, config map[string]interface{}) error {
	var existing appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKeyFromObject(st), &existing); client.IgnoreNotFound(err) != nil {
		return err
	}
	on, requested := wanted(cluster, storageOf(&existing))
	for i := range st.Spec.Template.Spec.Containers {
		main := &st.Spec.Template.Spec.Containers[i]
		kind := component(main.Name)
		if !on || kind == "" {
			continue
		}
		standard := home(kind) + "/conf"
		dir, _ := config["custom_config_dir"].(string)
		if dir = strings.TrimSpace(dir); dir == "" {
			dir = standard
		}
		dir = path.Clean(strings.ReplaceAll(dir, "${DORIS_HOME}", home(kind)))
		for _, m := range main.VolumeMounts {
			if persistent(st, m.Name) && !m.ReadOnly && within(dir, m.MountPath) {
				return nil // Doris itself saves them on a volume.
			}
		}
		if dir != standard {
			return block("%s.conf sets custom_config_dir to %s, which is not on a persistent volume, so runtimeConfigPersistence cannot keep the settings that are changed online. "+
				"Remove custom_config_dir, mount a volume there", kind, dir)
		}
		chosen, ok := selectStorage(st, &existing, main, kind, config)
		if !ok {
			// Kubernetes cannot add a volume to an existing StatefulSet.
			return block("runtimeConfigPersistence has no persistent volume for the settings that are changed online. Create the component with one for %s", places[main.Name])
		}
		if err := preparePod(st, main, kind, chosen); err != nil {
			return err
		}
		chosen.Requested = requested
		raw, err := json.Marshal(chosen)
		if err != nil {
			return err
		}
		metav1.SetMetaDataAnnotation(&st.ObjectMeta, resource.RuntimeConfigAnnotation, string(raw))
	}
	return nil
}

// Moves reports whether the online settings of the live nodes get another place, so that
// they have to be saved there before the nodes restart.
func Moves(live, desired *appsv1.StatefulSet) bool {
	from, to := storageOf(live), storageOf(desired)
	from.Requested = to.Requested
	return to.Volume != "" && from != to
}

// SaveCommand returns the container of a running Pod and the command that saves its online
// settings where the desired template reads them. There is no command for a Pod that
// already has them there, or that does not have the volume.
func SaveCommand(desired *appsv1.StatefulSet, pod *corev1.Pod) (container string, command []string) {
	s := storageOf(desired)
	for _, main := range pod.Spec.Containers {
		kind := component(main.Name)
		if kind == "" {
			continue
		}
		from, to := home(kind)+"/conf", ""
		for _, m := range main.VolumeMounts {
			switch {
			case path.Clean(m.MountPath) == RuntimeDir:
				if m.Name == s.Volume && m.SubPathExpr == s.directory("$(POD_NAME)") {
					return "", nil
				}
				from = RuntimeDir
			case m.Name == s.Volume && m.SubPath == s.SubPath && m.SubPathExpr == "":
				to = path.Join(m.MountPath, storeDir, pod.Name)
			}
		}
		if to != "" {
			// A node without online settings must not get older ones from the volume.
			return main.Name, []string{"/bin/bash", "-ec", `mkdir -p "$2"
if [[ -f "$1/$3" ]]; then cp "$1/$3" "$2/$3.new"; else : > "$2/$3.new"; fi
mv -f "$2/$3.new" "$2/$3"`, "save", from, to, kind + "_custom.conf"}
		}
	}
	return "", nil
}

// RetainPVCOnScaleDown preserves the claims with the settings when an ordinal is
// removed. Other claims, including file cache claims, remain subject to cleanup.
func RetainPVCOnScaleDown(st *appsv1.StatefulSet, pvcName string) (bool, error) {
	recorded := st.Annotations[resource.RuntimeConfigAnnotation]
	if recorded == "" || recorded == "unavailable" || recorded == "external" {
		return false, nil
	}
	var selected storage
	if err := json.Unmarshal([]byte(recorded), &selected); err != nil || selected.Volume == "" || selected.Claim == "" {
		return false, fmt.Errorf("%s: invalid runtime configuration storage; refusing PVC cleanup", st.Name)
	}
	if claimIdentity(st, selected.Volume) != selected.Claim {
		return false, fmt.Errorf("%s: runtime configuration storage changed; refusing PVC cleanup", st.Name)
	}
	if selected.Claim == "template:"+selected.Volume {
		prefix := selected.Volume + "-" + st.Name + "-"
		return strings.HasPrefix(pvcName, prefix), nil
	}
	return selected.Claim == "claim:"+pvcName, nil
}

func within(target, root string) bool {
	return path.IsAbs(target) && (path.Clean(target) == path.Clean(root) || strings.HasPrefix(path.Clean(target), path.Clean(root)+"/"))
}

func persistent(st *appsv1.StatefulSet, name string) bool {
	for _, v := range st.Spec.Template.Spec.Volumes {
		if v.Name == name && v.PersistentVolumeClaim != nil && !v.PersistentVolumeClaim.ReadOnly {
			return true
		}
	}
	for _, v := range st.Spec.VolumeClaimTemplates {
		if v.Name == name {
			return true
		}
	}
	return false
}

// selectStorage prefers the volume that has the settings already, and then the volumes of
// the existing nodes, because these can save their settings only there.
func selectStorage(st, existing *appsv1.StatefulSet, main *corev1.Container, kind string, config map[string]interface{}) (storage, bool) {
	type candidate struct {
		storage
		path string
		rank int
	}
	live := storageOf(existing)
	live.Requested = false
	var candidates []candidate
	for _, m := range main.VolumeMounts {
		if !persistent(st, m.Name) || m.ReadOnly || m.SubPathExpr != "" {
			continue
		}
		s := storage{Volume: m.Name, Claim: claimIdentity(st, m.Name), SubPath: m.SubPath}
		rank := 0
		if path.Base(m.MountPath) == "log" || equalsConfigPath(config, "log_dir", m.MountPath) || equalsConfigPath(config, "LOG_DIR", m.MountPath) {
			rank = 1
		}
		if kind == "fe" && (path.Base(m.MountPath) == "doris-meta" || equalsConfigPath(config, "meta_dir", m.MountPath)) {
			rank = 2
		}
		if main.Name == "be" && (path.Base(m.MountPath) == "storage" || storageRoot(config, m.MountPath)) {
			rank = 3
		}
		// file_cache_path roots may be recursively removed, including custom directories.
		if rank == 0 || cacheRoot(config, m.MountPath) {
			continue
		}
		if s == live {
			return s, true
		}
		if !persistent(existing, m.Name) {
			rank += 10
		}
		candidates = append(candidates, candidate{s, m.MountPath, rank})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].rank != candidates[j].rank {
			return candidates[i].rank < candidates[j].rank
		}
		return candidates[i].path < candidates[j].path
	})
	if len(candidates) == 0 {
		return storage{}, false
	}
	return candidates[0].storage, true
}

func equalsConfigPath(config map[string]interface{}, key, p string) bool {
	v, _ := config[key].(string)
	return v != "" && path.Clean(v) == path.Clean(p)
}
func storageRoot(config map[string]interface{}, p string) bool {
	v, _ := config["storage_root_path"].(string)
	for _, root := range strings.Split(v, ";") {
		if path.Clean(strings.Split(strings.TrimSpace(root), ",")[0]) == path.Clean(p) {
			return true
		}
	}
	return false
}
func cacheRoot(config map[string]interface{}, p string) bool {
	v, _ := config["file_cache_path"].(string)
	var roots []struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(v), &roots) == nil {
		for _, r := range roots {
			r.Path = strings.ReplaceAll(r.Path, "${DORIS_HOME}", "/opt/apache-doris/be")
			r.Path = strings.ReplaceAll(r.Path, "$DORIS_HOME", "/opt/apache-doris/be")
			if within(p, r.Path) || within(r.Path, p) {
				return true
			}
		}
	}
	return false
}

func preparePod(st *appsv1.StatefulSet, main *corev1.Container, kind string, s storage) error {
	pod := &st.Spec.Template.Spec
	for _, c := range pod.InitContainers {
		if c.Name == initName {
			return block("runtimeConfigPersistence needs the name %s for its own init container. Rename yours", initName)
		}
	}
	for _, v := range pod.Volumes {
		if v.Name == configVolume {
			return block("runtimeConfigPersistence needs the name %s for its own volume. Rename yours", configVolume)
		}
	}
	source := "/etc/doris"
	for _, e := range main.Env {
		if e.Name == "CONFIGMAP_MOUNT_PATH" && e.Value != "" {
			source = e.Value
		}
	}
	init := corev1.Container{
		Name: initName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
		Command: []string{"/bin/bash", "-ec", prepareScript},
		Env: []corev1.EnvVar{
			{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
			{Name: "RUNTIME_COMPONENT", Value: kind}, {Name: "RUNTIME_BASE", Value: kind + ".conf"}, {Name: "RUNTIME_HOME", Value: home(kind)},
		},
		SecurityContext: resource.UnprivilegedInitSecurityContext(main.SecurityContext), Resources: main.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: s.Volume, MountPath: "/runtime-store", SubPath: s.SubPath},
			{Name: configVolume, MountPath: "/runtime-prepared"},
		},
	}
	foundSource := false
	for i := range main.VolumeMounts {
		m := &main.VolumeMounts[i]
		switch path.Clean(m.MountPath) {
		case path.Clean(source):
			src := *m
			src.MountPath = "/runtime-source"
			src.ReadOnly = true
			init.VolumeMounts = append(init.VolumeMounts, src)
			m.Name = configVolume
			m.ReadOnly = false
			m.SubPath = ""
			m.SubPathExpr = ""
			foundSource = true
		case RuntimeDir:
			return block("runtimeConfigPersistence needs the directory %s for itself. Mount volume %s at another one", RuntimeDir, m.Name)
		case home(kind) + "/conf":
			return block("runtimeConfigPersistence cannot work with volume %s at %s. Mount it at %s", m.Name, m.MountPath, source)
		}
	}
	if !foundSource {
		main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: configVolume, MountPath: source})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: configVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: s.Volume, MountPath: RuntimeDir, SubPathExpr: s.directory("$(POD_NAME)")})
	// The initializer must not run the image's normal entrypoint.
	pod.InitContainers = append(pod.InitContainers, init)
	return nil
}

func claimIdentity(st *appsv1.StatefulSet, name string) string {
	for _, v := range st.Spec.VolumeClaimTemplates {
		if v.Name == name {
			return "template:" + name
		}
	}
	for _, v := range st.Spec.Template.Spec.Volumes {
		if v.Name == name && v.PersistentVolumeClaim != nil {
			return "claim:" + v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}
