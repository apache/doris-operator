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
	"fmt"
	"strconv"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func (w *nodesWorld) setMetaServicePort(port int) {
	w.t.Helper()
	w.must(w.api.Update(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ms-conf", Namespace: "test"},
		Data: map[string]string{"doris_cloud.conf": fmt.Sprintf("brpc_listen_port = %d\n", port)}}))
}

// connect connects to the meta service at an address, as each of its nodes can get it.
func (w *nodesWorld) connect(addr string) error {
	w.t.Helper()
	var service corev1.Service
	w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: "d-ms"}, &service))
	taken := false
	for _, port := range service.Spec.Ports {
		if addr != fmt.Sprintf("d-ms.test:%d", port.Port) {
			continue
		}
		for name, n := range w.nodes {
			target := port.TargetPort.IntVal
			if port.TargetPort.Type == intstr.String {
				target = declaredPort(n.pod, port.TargetPort.StrVal)
			}
			if !strings.HasPrefix(name, "d-ms-") || target == 0 || name == w.starting {
				continue
			}
			if listens := n.settings["brpc_listen_port"]; strconv.Itoa(int(target)) != listens {
				return fmt.Errorf("%s: connection refused by %s at %d, which listens on %s", addr, name, target, listens)
			}
			taken = true
		}
	}
	if !taken {
		return fmt.Errorf("%s: connection refused", addr)
	}
	return nil
}

// setStarting makes one Pod of the meta service not ready, and the others ready.
func (w *nodesWorld) setStarting(starting string) {
	w.t.Helper()
	w.starting = starting
	for name := range w.nodes {
		if strings.HasPrefix(name, "d-ms-") {
			var pod corev1.Pod
			w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: name}, &pod))
			for i := range pod.Status.Conditions {
				pod.Status.Conditions[i].Status = corev1.ConditionTrue
				if name == starting {
					pod.Status.Conditions[i].Status = corev1.ConditionFalse
				}
			}
			for i := range pod.Status.ContainerStatuses {
				pod.Status.ContainerStatuses[i].Ready = name != starting
			}
			w.must(w.api.Status().Update(context.Background(), &pod))
		}
	}
}

// expectMetaService checks that FE and the compute nodes work with the meta service.
func (w *nodesWorld) expectMetaService(when string) {
	w.t.Helper()
	if err := w.connect(w.endpoint()); err != nil {
		w.t.Errorf("%s: FE does not reach the meta service: %v", when, err)
	}
	for _, name := range w.members() {
		if known := w.nodes[name].settings[metaService]; w.nodes[name].kind == "be" && known != w.endpoint() {
			w.t.Errorf("%s: %s has the address %s of the meta service, and refuses the FE with %s", when, name, known, w.endpoint())
		}
	}
}

func eachMetaServiceWorld(t *testing.T, test func(*testing.T, *nodesWorld)) {
	for name, keep := range map[string]*bool{"default": nil, "with online settings": ptr.To(true)} {
		t.Run(name, func(t *testing.T) {
			w := newNodesWorld(t, &dv1.DorisDisaggregatedCluster{})
			w.keep(keep)
			w.expectReconciled()
			w.expectMetaService("before the change")
			test(t, w)
		})
	}
}

// A compute node takes the address of the meta service from the first FE, and refuses an
// FE that has another one. So only the meta service gets a changed port.
func TestMetaServicePortChange(t *testing.T) {
	eachMetaServiceWorld(t, func(t *testing.T, w *nodesWorld) {
		starts := w.nodes["d-fe-0"].starts
		for i, port := range []int{5100, 5200, 5000} {
			w.setMetaServicePort(port)
			for step := range 6 {
				w.operate()
				w.expectMetaService(fmt.Sprintf("port %d, step %d, before the nodes", port, step))
				w.settle()
				w.expectMetaService(fmt.Sprintf("port %d, step %d", port, step))
				if t.Failed() {
					return
				}
			}
			w.expectReconciled()
			w.expectStarts(starts)
			if err := w.connect(fmt.Sprintf("d-ms.test:%d", port)); err != nil {
				t.Errorf("the configured port does not work: %v", err)
			}
			for _, name := range []string{"d-ms-0", "d-ms-1"} {
				if n := w.nodes[name]; n.settings["brpc_listen_port"] != strconv.Itoa(port) || n.starts != i+2 {
					t.Errorf("%s listens on %s after %d starts, want %d after %d", name, n.settings["brpc_listen_port"], n.starts, port, i+2)
				}
			}
		}
		for len(w.recorder.Events) != 0 {
			if event := <-w.recorder.Events; strings.Contains(event, "ServiceReverted") {
				t.Errorf("the Operator takes its own change for a manual one: %s", event)
			}
		}
	})
}

// The new nodes of a cluster, and an FE that is created again, get the address that the
// others have.
func TestMetaServiceAddressOfNewNodes(t *testing.T) {
	eachMetaServiceWorld(t, func(t *testing.T, w *nodesWorld) {
		w.setMetaServicePort(5100)
		w.finish()
		w.change(func() { w.cluster.(*dv1.DorisDisaggregatedCluster).Spec.ComputeGroups[0].Replicas = ptr.To(int32(3)) })
		w.finish()
		w.expectReconciled()
		if len(w.members()) != 4 {
			t.Fatalf("got the nodes %q, want one FE and three compute nodes", w.members())
		}
		w.expectMetaService("after a scale-out")

		w.must(w.api.Delete(context.Background(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-fe", Namespace: "test"}}))
		w.must(w.api.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "d-fe-0", Namespace: "test"}}))
		w.finish()
		w.expectReconciled()
		w.expectMetaService("after FE is created again")
	})
}

// The meta service of release 26.0.1 does not declare its own port. The upgrade does not
// restart it, but a change of the port does. Until the first Pod with the new port is
// ready, the others have to serve.
func TestMetaServicePortChangeAfterAnUpgrade(t *testing.T) {
	eachMetaServiceWorld(t, func(t *testing.T, w *nodesWorld) {
		st := w.workload("d-ms")
		st.Spec.Template.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "broker-ipc-port", ContainerPort: 8000}}
		w.must(w.api.Update(context.Background(), st))
		w.settle()
		w.settle()
		started := w.nodes["d-ms-0"].starts
		w.finish()
		w.expectReconciled()
		w.expectMetaService("after the upgrade")
		if got := w.nodes["d-ms-0"].starts; got != started {
			t.Errorf("the upgrade restarted the meta service")
		}

		fe := w.nodes["d-fe-0"].starts
		w.setMetaServicePort(5100)
		for step := range 8 {
			w.operate()
			w.expectMetaService(fmt.Sprintf("step %d after the change", step))
			w.settle()
			if step == 0 {
				w.setStarting("d-ms-1")
				w.operate()
				w.expectMetaService("while the first Pod with the new port starts")
				w.setStarting("")
			}
		}
		w.expectReconciled()
		w.expectStarts(fe)
		if n := w.nodes["d-ms-0"]; n.settings["brpc_listen_port"] != "5100" || n.starts != started+1 {
			t.Errorf("the meta service listens on %s after %d starts, want 5100 after %d", n.settings["brpc_listen_port"], n.starts, started+1)
		}
	})
}
