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

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// declaredPort returns the number of a port that a Pod declares, or 0.
func declaredPort(pod *corev1.Pod, name string) int32 {
	for _, c := range pod.Spec.Containers {
		for _, port := range c.Ports {
			if port.Name == name {
				return port.ContainerPort
			}
		}
	}
	return 0
}

// route returns the FE that takes a connection to an address: the one with this host,
// or the last Ready one of a Service, which is not the master. All Ready FEs of the
// Service must listen on the port.
func (w *frontendWorld) route(addr string) (int, error) {
	host, port, _ := strings.Cut(addr, ":")
	refused := fmt.Errorf("dial tcp %s: connection refused", addr)
	var pods corev1.PodList
	var service corev1.Service
	ctx, taken := context.Background(), -1
	name, _, _ := strings.Cut(host, ".")
	isService := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &service) == nil
	if err := w.api.List(ctx, &pods, client.InNamespace("test"), client.MatchingLabels(service.Spec.Selector)); err != nil {
		return 0, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		_, suffix, isFE := strings.Cut(pod.Name, "d-fe-")
		if !isFE {
			continue
		}
		ordinal := w.ordinal(suffix)
		listens := strconv.Itoa(int(declaredPort(pod, "query-port")))
		if !isService {
			if (host == podHost(ordinal) || host == podIP(ordinal)) && port == listens {
				return ordinal, nil
			}
			continue
		}
		for _, p := range service.Spec.Ports {
			target := p.TargetPort.IntVal
			if p.TargetPort.Type == intstr.String {
				target = declaredPort(pod, p.TargetPort.StrVal)
			}
			if strconv.Itoa(int(p.Port)) != port || target == 0 || !sc.PodReadyForService(pod) {
				continue
			}
			if strconv.Itoa(int(target)) != listens {
				return 0, fmt.Errorf("%w by %s, which listens on %s", refused, pod.Name, listens)
			}
			taken = ordinal
		}
	}
	if taken < 0 {
		return 0, refused
	}
	return taken, nil
}

func (w *frontendWorld) service() string {
	if _, ok := w.cluster.(*dorisv1.DorisCluster); ok {
		return "d-fe-service"
	}
	return "d-fe"
}

// expectService checks that a client reaches every Ready FE through the Service.
func (w *frontendWorld) expectService(when string, port int32) {
	w.t.Helper()
	if _, err := w.route(fmt.Sprintf("%s.test:%d", w.service(), port)); err != nil {
		w.t.Errorf("%s: %v", when, err)
	}
}

// expectPlainService checks that the targets of the Service are numbers again.
func (w *frontendWorld) expectPlainService() {
	w.t.Helper()
	var service corev1.Service
	w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: w.service()}, &service))
	for _, port := range service.Spec.Ports {
		if port.TargetPort != intstr.FromInt32(port.Port) {
			w.t.Errorf("port %s has the target %s, want %d", port.Name, port.TargetPort.String(), port.Port)
		}
	}
}

// operate runs the Operator before Kubernetes reacts to the last change.
func (w *frontendWorld) operate() {
	w.t.Helper()
	if _, err := w.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.cluster)}); err != nil {
		w.t.Logf("reconcile: %v", err)
	}
}

// The FEs get a changed port one after another. Each of them takes connections all
// the time, and those of the Operator arrive as well.
func TestServiceFollowsTheFrontendsDuringAPortChange(t *testing.T) {
	eachFrontendWorld(t, 3, 3, func(t *testing.T, w *frontendWorld) {
		w.expectService("before the change", 9030)
		for i, port := range []int32{9130, 9030} {
			w.setConf(fmt.Sprintf("enable_fqdn_mode = true\nquery_port = %d\n", port))
			for step := range 12 {
				w.operate()
				w.expectService(fmt.Sprintf("port %d, step %d", port, step), port)
				w.settle()
			}
			w.expectReconciled()
			w.expectFE(3, 3*(i+1))
			w.expectPlainService()
		}
		for len(w.recorder.Events) != 0 {
			if event := <-w.recorder.Events; strings.Contains(event, "ServiceReverted") {
				t.Errorf("the Operator takes its own change for a manual one: %s", event)
			}
		}
	})
}

// An FE that waits for the upgrade of the backends keeps its old port until then. The
// backends need FE to become Ready.
func TestServiceFollowsAFrontendThatWaitsForTheBackends(t *testing.T) {
	eachFrontendWorld(t, 1, 1, func(t *testing.T, w *frontendWorld) {
		w.addOldBackend()
		w.change(func() { w.setBackend(true) })
		w.reconcile()
		w.change(func() { w.setImage("apache/doris:fe-4.1.7") })
		w.setConf("enable_fqdn_mode = true\nquery_port = 9130\n")
		for range 3 {
			w.reconcile()
			w.expectService("while FE waits", 9130)
		}
		w.expectFE(1, 0)
	})
}
