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

package feheap

import (
	_ "embed"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	initName     = "prepare-fe-heap"
	configVolume = "fe-heap-prepared"
	feHome       = "/opt/apache-doris/fe"
)

//go:embed prepare.sh
var prepareCommon string

// automaticHeap ends the script of an FE without heapMemory. EnsurePolicy
// recognizes such an FE by this line, because the rest of the script can differ
// between releases.
const automaticHeap = `adapt_heap JAVA_OPTS_FOR_JDK_17 '-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80' "$FE_HEAP_PRESERVE_JDK17"
`

// Keep the default command byte-for-byte stable. An edit to an embedded
// init command would roll every auto-sized FE during an Operator upgrade.
var prepareScript = prepareCommon + automaticHeap

// Recheck the mounted file in case it changed since the controller read it.
var fixedScript = `if [[ -f "$FE_HEAP_SOURCE/fe.conf" ]] && grep -Eq '^[[:space:]]*JAVA_OPTS(_FOR_JDK_17)?[[:space:]]*=' "$FE_HEAP_SOURCE/fe.conf"; then
    echo 'heapMemory conflicts with JVM options in the mounted fe.conf' >&2
    exit 1
fi
` + prepareCommon + `adapt_heap JAVA_OPTS_FOR_JDK_17 "-Xms${FE_HEAP_JDK8_MIB}m -Xmx${FE_HEAP_JDK8_MIB}m" "$FE_HEAP_PRESERVE_JDK17"
`

const bytesPerMiB = 1 << 20

func invalidHeap(reason string) error {
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.feSpec.heapMemory: %s", reason))
}

func fixedHeapMiB(heap, limit *quantity.Quantity, config map[string]interface{}) (int64, error) {
	if limit.Sign() <= 0 || heap.Cmp(*limit) >= 0 {
		return 0, invalidHeap("set an FE limits.memory larger than the heap")
	}
	// Value rounds fractional bytes. Compare the original quantity as well
	// so that fractional sizes cannot silently become whole MiB.
	mib := heap.Value() / bytesPerMiB
	if mib <= 0 || heap.Cmp(*quantity.NewQuantity(mib*bytesPerMiB, quantity.BinarySI)) != 0 {
		return 0, invalidHeap("use a positive whole number of MiB, for example 4Gi")
	}
	for key := range config {
		if strings.EqualFold(key, "JAVA_OPTS") || strings.EqualFold(key, "JAVA_OPTS_FOR_JDK_17") {
			return 0, invalidHeap("remove explicit JVM options from fe.conf or omit heapMemory")
		}
	}
	return mib, nil
}

// Prepare stages the automatic or fixed heap before runtime configuration preparation.
// The latter consumes this directory and retains its own custom_config_dir changes.
// Heap adaptation also works independently, without persistent storage.
func Prepare(owner client.Object, st *appsv1.StatefulSet, heap *quantity.Quantity, config map[string]interface{}) error {
	// An explicit size opts into preparation for this deployment only.
	// Removing it restores the recorded policy, including on legacy clusters.
	if heap == nil && owner.GetAnnotations()[PolicyAnnotation] != Auto {
		return nil
	}
	pod := &st.Spec.Template.Spec
	for i := range pod.Containers {
		main := &pod.Containers[i]
		if main.Name != "fe" {
			continue
		}
		limit := main.Resources.Limits.Memory()
		script := prepareScript
		var heapMiB int64
		if heap != nil {
			var err error
			heapMiB, err = fixedHeapMiB(heap, limit, config)
			if err != nil {
				return err
			}
			script = fixedScript
		} else {
			if limit.Sign() <= 0 {
				return nil
			}
			// Dividing by 1.25 MiB gives 80% of the limit in whole MiB.
			heapMiB = limit.Value() / (bytesPerMiB * 5 / 4)
			if heapMiB < 1 {
				return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("FE memory limit is too small to allocate a heap"))
			}
		}
		userManaged := func() error {
			if heap != nil {
				return invalidHeap("requires the standard FE installation and a literal configuration mount path")
			}
			return nil
		}
		preserve8, preserve17 := false, false
		source := "/etc/doris"
		for _, env := range main.Env {
			switch env.Name {
			case "JAVA_OPTS":
				preserve8 = true
			case "JAVA_OPTS_FOR_JDK_17":
				preserve17 = true
			case "CONFIGMAP_MOUNT_PATH":
				// Dynamic/custom config locations are user-managed.
				if env.ValueFrom != nil {
					return userManaged()
				}
				if env.Value != "" {
					source = env.Value
				}
			case "DORIS_ROOT":
				if env.ValueFrom != nil || (env.Value != "" && path.Clean(env.Value) != path.Dir(feHome)) {
					return userManaged()
				}
			case "DORIS_HOME":
				if env.ValueFrom != nil || (env.Value != "" && path.Clean(env.Value) != feHome) {
					return userManaged()
				}
			}
		}
		if heap != nil && (preserve8 || preserve17) {
			return invalidHeap("remove JAVA_OPTS and JAVA_OPTS_FOR_JDK_17 from the environment or omit heapMemory")
		}
		if preserve8 && preserve17 {
			return nil
		}
		for _, mount := range main.VolumeMounts {
			// Never rewrite directly mounted user-managed FE configuration.
			if mount.MountPath == "/opt/apache-doris" || mount.MountPath == feHome ||
				mount.MountPath == feHome+"/conf" || strings.HasPrefix(mount.MountPath, feHome+"/conf/") {
				return userManaged()
			}
		}
		for _, c := range pod.InitContainers {
			if c.Name == initName {
				return fmt.Errorf("init container name %s is reserved", initName)
			}
		}
		for _, v := range pod.Volumes {
			if v.Name == configVolume {
				return fmt.Errorf("volume name %s is reserved", configVolume)
			}
		}
		init := corev1.Container{
			Name: initName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
			Command: []string{"/bin/bash", "-ec", script},
			Env: []corev1.EnvVar{
				{Name: "FE_HEAP_HOME", Value: feHome},
				{Name: "FE_HEAP_SOURCE", Value: "/heap-source"},
				{Name: "FE_HEAP_OUTPUT", Value: "/heap-prepared"},
				{Name: "FE_HEAP_JDK8_MIB", Value: strconv.FormatInt(heapMiB, 10)},
				{Name: "FE_HEAP_PRESERVE_JDK8", Value: strconv.FormatBool(preserve8)},
				{Name: "FE_HEAP_PRESERVE_JDK17", Value: strconv.FormatBool(preserve17)},
			},
			Resources: main.Resources, SecurityContext: resource.UnprivilegedInitSecurityContext(main.SecurityContext),
			VolumeMounts: []corev1.VolumeMount{{Name: configVolume, MountPath: "/heap-prepared"}},
		}
		found := false
		for j := range main.VolumeMounts {
			mount := &main.VolumeMounts[j]
			if path.Clean(mount.MountPath) != path.Clean(source) {
				continue
			}
			original := *mount
			original.MountPath = "/heap-source"
			original.ReadOnly = true
			init.VolumeMounts = append(init.VolumeMounts, original)
			mount.Name = configVolume
			mount.ReadOnly = false
			mount.SubPath = ""
			mount.SubPathExpr = ""
			found = true
		}
		if !found {
			main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: configVolume, MountPath: source})
		}
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: configVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		pod.InitContainers = append(pod.InitContainers, init)
		return nil
	}
	return nil
}
