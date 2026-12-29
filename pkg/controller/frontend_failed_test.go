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
	"context"
	"slices"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// failing returns the FEs that exit after each start: the ones with an image, or some
// of them.
func failing(image string, pods ...string) func(*corev1.Pod) bool {
	return func(pod *corev1.Pod) bool {
		return pod.Spec.Containers[0].Image == image && (len(pods) == 0 || slices.Contains(pods, pod.Name))
	}
}

// ready returns the number of FEs that are Ready with an image.
func (w *frontendWorld) ready(image string) (n int) {
	w.t.Helper()
	var pods corev1.PodList
	w.must(w.api.List(context.Background(), &pods, client.InNamespace("test")))
	for i := range pods.Items {
		if pods.Items[i].Spec.Containers[0].Image == image && sc.PodReadyForService(&pods.Items[i]) {
			n++
		}
	}
	return n
}

// When most of the voting FEs fail, a corrected template has to replace all of them,
// although the first one is not Ready before it has a majority. BE cannot help here, so
// FE does not wait for its upgrade.
func TestFailedFrontendsGetACorrectedTemplate(t *testing.T) {
	const old, corrected = "apache/doris:fe-4.1.6", "apache/doris:fe-4.1.7"
	for name, pods := range map[string][]string{"all": nil, "most": {"d-fe-0", "d-fe-1"}} {
		for _, backend := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				eachFrontendWorld(t, 3, 3, func(t *testing.T, w *frontendWorld) {
					w.fails = failing(old, pods...)
					w.settle()
					if backend {
						w.addOldBackend()
					}
					w.change(func() { w.setImage(corrected); w.setBackend(backend) })
					for range 20 {
						w.reconcile()
					}
					if got := w.ready(corrected); got != 3 {
						t.Errorf("%d FEs are Ready with the corrected image: %+v", got, w.condition())
					}
					w.expectFE(3, 3)
				})
			})
		}
	}
}

// The FEs that still have a majority wait for the upgrade of the backends.
func TestOneFailedFrontendWaitsForTheBackends(t *testing.T) {
	const old, corrected = "apache/doris:fe-4.1.6", "apache/doris:fe-4.1.7"
	eachFrontendWorld(t, 3, 3, func(t *testing.T, w *frontendWorld) {
		w.fails = failing(old, "d-fe-1")
		w.settle()
		w.addOldBackend()
		w.change(func() { w.setImage(corrected); w.setBackend(true) })
		for range 5 {
			w.reconcile()
		}
		w.expectFE(3, 0)
		if c := w.condition(); !strings.Contains(c.Message, "FE image update is waiting for backend") {
			t.Errorf("got Reconciled=%s %s: %s", c.Status, c.Reason, c.Message)
		}
	})
}

// In IP mode, an FE cannot join again with the IP of a new Pod. The Operator leaves
// the FEs alone that Kubernetes does not replace.
func TestFailedFrontendsInIPModeKeepTheirPods(t *testing.T) {
	const old, corrected = "apache/doris:fe-4.1.6", "apache/doris:fe-4.1.7"
	w := newFrontendWorld(t, &dorisv1.DorisCluster{}, 3, 3)
	w.useIPMode()
	before := w.restarts
	w.fails = failing(old)
	w.settle()
	w.change(func() { w.setImage(corrected) })
	for range 5 {
		w.reconcile()
	}
	w.expectFE(3, before+1)
}
