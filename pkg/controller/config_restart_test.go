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

package controller

import (
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	corev1 "k8s.io/api/core/v1"
)

// Kubernetes restarts the Pods from the last one down. If the first FE does not work, it would
// stop two that do, and Doris would lose its majority.
func TestConfigurationRestartWaitsForABrokenFrontend(t *testing.T) {
	for name, enabled := range map[string]bool{"new cluster": true, "cluster without a record": false} {
		t.Run(name, func(t *testing.T) {
			cluster := &dorisv1.DorisCluster{}
			cluster.Spec.EnableRestartWhenConfigChange = enabled
			w := newFrontendWorld(t, cluster, 3, 3)
			w.change(func() { cluster.Spec.EnableRestartWhenConfigChange = true })
			w.reconcile()
			broken := true
			w.fails = func(pod *corev1.Pod) bool { return broken && pod.Name == "d-fe-0" }
			w.settle()
			w.setConf("enable_fqdn_mode = true\nqe_max_connection = 2048\n")
			for range 5 {
				w.reconcile()
			}
			w.expectFE(3, 0)
			w.expectBlocked(condition.ReasonWaitReplicas, "spec.feSpec: the Pods must restart for the changed configuration, but d-fe-0 is not Ready: container fe is waiting (CrashLoopBackOff). ",
				"The restart begins when all Pods are Ready")

			// Other changes go on.
			w.change(func() { w.setFE(4, 3) })
			for range 3 {
				w.reconcile()
			}
			w.expectFE(4, 0)

			broken = false
			for range 20 {
				w.reconcile()
			}
			w.expectReconciled()
			w.expectFE(4, 4)
		})
	}
}

// A change that replaces the Pods anyway can be what the broken one needs.
func TestOtherChangesDoNotWaitForABrokenFrontend(t *testing.T) {
	for name, change := range map[string]func(*frontendWorld){
		"port":  func(w *frontendWorld) { w.setConf("enable_fqdn_mode = true\nhttp_port = 8031\n") },
		"image": func(w *frontendWorld) { w.change(func() { w.setImage("apache/doris:fe-4.1.7") }) },
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &dorisv1.DorisCluster{}
			cluster.Spec.EnableRestartWhenConfigChange = true
			w := newFrontendWorld(t, cluster, 3, 3)
			w.fails = func(pod *corev1.Pod) bool { return pod.Name == "d-fe-0" && w.starts[pod.Name] == 1 }
			w.settle()
			w.setConf("enable_fqdn_mode = true\nqe_max_connection = 2048\n")
			change(w)
			for range 20 {
				w.reconcile()
			}
			w.expectReconciled()
			w.expectFE(3, 3)
		})
	}
}

func TestConfigurationRestartWaitsForABrokenBackend(t *testing.T) {
	w := newNodesWorld(t, &dorisv1.DorisCluster{})
	w.setBackendConf("size = 4\n")
	w.reinstall(func() { w.cluster.(*dorisv1.DorisCluster).Spec.EnableRestartWhenConfigChange = true })
	w.fails = func(pod *corev1.Pod) bool { return pod.Name == "d-be-0" }
	w.settle()
	w.setBackendConf("size = 5\n")
	w.finish()
	w.expectStarts(1)
	w.expectBlocked(condition.ReasonWaitReplicas, "spec.beSpec: the Pods must restart for the changed configuration, but d-be-0 is not Ready")

	w.fails = nil
	w.finish()
	w.expectReconciled()
	for _, name := range w.members() {
		if got, want := w.nodes[name].starts, map[bool]int{true: 2, false: 1}[strings.HasPrefix(name, "d-be-")]; got != want {
			t.Errorf("%s started %d times, want %d", name, got, want)
		}
	}
}
