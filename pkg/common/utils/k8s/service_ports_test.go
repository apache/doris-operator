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

package k8s_test

import (
	"context"
	"fmt"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const queryPort, flightPort = "query-port", "arrow-flight"

// portsOf declares the ports with a number, the query port first.
func portsOf(query, flight int32) (ports []corev1.ContainerPort) {
	for i, port := range []int32{query, flight} {
		if port != 0 {
			ports = append(ports, corev1.ContainerPort{Name: []string{queryPort, flightPort}[i], ContainerPort: port, Protocol: corev1.ProtocolTCP})
		}
	}
	return ports
}

func portedStatefulSet(container string, ports []corev1.ContainerPort) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "test", UID: "statefulset", Annotations: map[string]string{v1.ComponentResourceHash: "v2-hash"}},
		Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{}, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: container, Ports: ports}}}}}}
}

// applyPorts applies a Service with the ports of the configuration, and returns its
// targets by name.
func applyPorts(t *testing.T, c client.Client, query, flight int32) map[string]intstr.IntOrString {
	t.Helper()
	ctx, recorder := context.Background(), record.NewFakeRecorder(10)
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "test"}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, Selector: map[string]string{"app": "d"}}}
	for _, port := range portsOf(query, flight) {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Name: port.Name, Port: port.ContainerPort, TargetPort: intstr.FromInt32(port.ContainerPort)})
	}
	if err := k8s.ApplyService(ctx, c, recorder, &v1.DorisCluster{}, service, resource.ServiceDeepEqual); err != nil {
		t.Fatal(err)
	}
	if len(recorder.Events) != 0 {
		t.Errorf("unexpected event: %s", <-recorder.Events)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(service), service); err != nil {
		t.Fatal(err)
	}
	targets := map[string]intstr.IntOrString{}
	for i, port := range service.Spec.Ports {
		targets[port.Name] = port.TargetPort
		if port.NodePort == 0 { // the API server assigns it
			service.Spec.Ports[i].NodePort = 30000 + int32(i)
		} else if port.NodePort != 30000+int32(i) {
			t.Errorf("port %s lost its node port and has %d", port.Name, port.NodePort)
		}
	}
	if err := c.Update(ctx, service); err != nil {
		t.Fatal(err)
	}
	return targets
}

func runPods(t *testing.T, c client.Client, st *appsv1.StatefulSet, containers ...[]corev1.ContainerPort) {
	t.Helper()
	for i, ports := range containers {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("d-%d", i), Namespace: "test", UID: types.UID(fmt.Sprintf("pod-%d", i)), Labels: map[string]string{"app": "d"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: st.Spec.Template.Spec.Containers[0].Name, Ports: ports}, {Name: "sidecar", Ports: []corev1.ContainerPort{{Name: queryPort, ContainerPort: 1}}}}}}
		if ports == nil {
			pod.Spec.Containers = pod.Spec.Containers[:1]
		}
		if err := c.Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
}

// While a changed port has not reached all Pods, each of them needs its connections on
// the port that it has. Otherwise the target is the number, because the Pods of a CN and
// of earlier releases do not declare every port.
func TestServiceFollowsThePortsOfThePods(t *testing.T) {
	name, number := intstr.FromString, intstr.FromInt32
	for _, tc := range []struct {
		name          string
		pods          [][]corev1.ContainerPort
		query, flight intstr.IntOrString
	}{
		{"no Pods", nil, number(9130), number(8070)},
		{"all Pods have the port", [][]corev1.ContainerPort{portsOf(9130, 8070), portsOf(9130, 8070)}, number(9130), number(8070)},
		{"no Pod has the port yet", [][]corev1.ContainerPort{portsOf(9030, 8070), portsOf(9030, 8070)}, name(queryPort), number(8070)},
		{"one Pod has the port", [][]corev1.ContainerPort{portsOf(9030, 8070), portsOf(9130, 8070)}, name(queryPort), number(8070)},
		{"Pods without declared ports", [][]corev1.ContainerPort{nil, nil}, number(9130), number(8070)},
		{"Pods without the Arrow Flight port", [][]corev1.ContainerPort{portsOf(9030, 0), portsOf(9030, 0)}, name(queryPort), number(8070)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := portedStatefulSet("fe", portsOf(9030, 8070))
			c := fake.NewClientBuilder().WithObjects(st).Build()
			applyPorts(t, c, 9030, 8070)
			runPods(t, c, st, tc.pods...)
			got := applyPorts(t, c, 9130, 8070)
			if got[queryPort] != tc.query || got[flightPort] != tc.flight {
				t.Errorf("got the targets %v, want %s and %s", got, tc.query.String(), tc.flight.String())
			}
			if err := c.DeleteAllOf(context.Background(), &corev1.Pod{}, client.InNamespace("test")); err != nil {
				t.Fatal(err)
			}
			if got := applyPorts(t, c, 9130, 8070); got[queryPort] != number(9130) {
				t.Errorf("the target is still %v after the last Pod with the old port", got[queryPort])
			}
		})
	}
}

// An earlier Operator could take the ports from a file that Doris does not read. If the
// Pods stay, their declarations stay wrong as well, and this Operator has recorded that.
func TestServiceIgnoresPortsThatAreDeclaredWrong(t *testing.T) {
	st := portedStatefulSet("fe", portsOf(9030, 8071))
	resource.RecordTemplate(portedStatefulSet("fe", portsOf(9030, 8070)), st, st)
	if kept := resource.KeptSettings(st); len(kept) == 0 {
		t.Fatal("the StatefulSet has no record of the wrong port")
	}
	c := fake.NewClientBuilder().WithObjects(st).Build()
	runPods(t, c, st, portsOf(9030, 8071))
	if got := applyPorts(t, c, 9030, 8070); got[flightPort] != intstr.FromInt32(8070) {
		t.Errorf("the target of the wrong port is %v", got[flightPort])
	}
	// The other declarations are right, so a change of theirs is followed.
	if got := applyPorts(t, c, 9130, 8070); got[flightPort] != intstr.FromInt32(8070) || got[queryPort] != intstr.FromString(queryPort) {
		t.Errorf("got the targets %v after a change of the query port", got)
	}
}
