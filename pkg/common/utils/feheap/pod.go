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
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	feHome = "/opt/apache-doris/fe"

	// automaticHeap is the heap of an FE without heapMemory for JDK 17. EnsurePolicy
	// recognizes such an FE by it, also if another release wrote the StatefulSet.
	automaticHeap = "-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80"
)

//go:embed prepare.sh
var prepareScript string

const bytesPerMiB = 1 << 20

func invalidHeap(reason string) error {
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.feSpec.heapMemory: %s", reason))
}

func fixedHeapMiB(heap, limit *quantity.Quantity) (int64, error) {
	if limit.Sign() <= 0 || heap.Cmp(*limit) >= 0 {
		return 0, invalidHeap("set an FE limits.memory larger than the heap")
	}
	// Value rounds fractional bytes. Compare the original quantity as well
	// so that fractional sizes cannot silently become whole MiB.
	mib := heap.Value() / bytesPerMiB
	if mib <= 0 || heap.Cmp(*quantity.NewQuantity(mib*bytesPerMiB, quantity.BinarySI)) != 0 {
		return 0, invalidHeap("use a positive whole number of MiB, for example 4Gi")
	}
	return mib, nil
}

// Prepare makes FE start with heapMemory, or with an automatic heap. The automatic one only
// replaces the heap of the image, so the JVM options in the fe.conf of the user win over it.
func Prepare(owner client.Object, st *appsv1.StatefulSet, heap *quantity.Quantity) error {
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
		var heapMiB int64
		if heap != nil {
			var err error
			heapMiB, err = fixedHeapMiB(heap, limit)
			if err != nil {
				return err
			}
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
		jdk8 := fmt.Sprintf("-Xms%dm -Xmx%dm", heapMiB, heapMiB)
		jdk17 := jdk8
		if heap == nil {
			jdk17 = automaticHeap
		}
		script := fmt.Sprintf("keep_user_options=%t\n", heap == nil) + prepareScript
		if !preserve8 {
			script += "set_heap JAVA_OPTS '" + jdk8 + "'\n"
		}
		if !preserve17 {
			script += "set_heap JAVA_OPTS_FOR_JDK_17 '" + jdk17 + "'\n"
		}
		return condition.Block(condition.ReasonInvalidConfiguration, resource.PrepareConfig(pod, main, "fe", script))
	}
	return nil
}
