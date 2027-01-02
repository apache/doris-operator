// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"maps"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"strings"
	"testing"
)

func liveService() *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "fe", Namespace: "test", Labels: map[string]string{"app": "fe"}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, SessionAffinity: corev1.ServiceAffinityNone, LoadBalancerIP: "10.0.0.1", Selector: map[string]string{"app": "fe"}, Ports: []corev1.ServicePort{{Name: "query", Port: 9030, TargetPort: intstr.FromInt32(9030)}}}}
}
func TestApplyServiceCorrectsLiveDrift(t *testing.T) {
	// The hash does not tell who changed loadBalancerIP.
	named := map[string]string{"selector": "selector", "port": "ports", "type": "type", "sessionAffinity": "sessionAffinity", "publishNotReady": "publishNotReadyAddresses"}
	for _, key := range []string{v1.ComponentResourceHash, dv1.DisaggregatedSpecHashValueAnnotation} {
		for _, field := range []string{"selector", "port", "type", "loadBalancerIP", "sessionAffinity", "publishNotReady", "labels"} {
			t.Run(key+"/"+field, func(t *testing.T) {
				old := liveService()
				resource.ServiceDeepEqualWithAnnoKey(old, old.DeepCopy(), key)
				old.Spec.ClusterIP = "10.2.0.1"
				old.Spec.ClusterIPs = []string{"10.2.0.1"}
				old.Spec.Ports[0].NodePort = 30090
				old.Spec.Ports[0].Protocol = corev1.ProtocolTCP
				old.Spec.AllocateLoadBalancerNodePorts = ptr.To(true)
				old.Annotations["cloud.example/allocated"] = "keep"
				switch field {
				case "selector":
					old.Spec.Selector = map[string]string{"app": "wrong"}
				case "port":
					old.Spec.Ports[0].Port = 19030
				case "type":
					old.Spec.Type = corev1.ServiceTypeNodePort
				case "loadBalancerIP":
					old.Spec.LoadBalancerIP = "10.0.0.2"
				case "sessionAffinity":
					old.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
				case "publishNotReady":
					old.Spec.PublishNotReadyAddresses = true
				case "labels":
					old.Labels["app"] = "wrong"
				}
				c := fake.NewClientBuilder().WithObjects(old).Build()
				desired := liveService()
				eq := func(n, o *corev1.Service) bool { return resource.ServiceDeepEqualWithAnnoKey(n, o, key) }
				recorder := record.NewFakeRecorder(10)
				if err := k8s.ApplyService(context.Background(), c, recorder, &v1.DorisCluster{}, desired, eq); err != nil {
					t.Fatal(err)
				}
				if setting := named[field]; setting == "" && len(recorder.Events) != 0 {
					t.Errorf("event without a known manual change: %s", <-recorder.Events)
				} else if setting != "" {
					if len(recorder.Events) != 1 {
						t.Fatalf("%d events about the manual change", len(recorder.Events))
					}
					if event := <-recorder.Events; !strings.HasPrefix(event, "Warning ServiceReverted ") || !strings.Contains(event, " fe: "+setting+".") {
						t.Errorf("event about the manual change: %s", event)
					}
				}
				got := &corev1.Service{}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), got); err != nil {
					t.Fatal(err)
				}
				if got.Spec.Selector["app"] != "fe" || got.Spec.Ports[0].Port != 9030 || got.Spec.Type != corev1.ServiceTypeLoadBalancer || got.Spec.LoadBalancerIP != "10.0.0.1" || got.Spec.SessionAffinity != corev1.ServiceAffinityNone || got.Spec.PublishNotReadyAddresses || got.Labels["app"] != "fe" {
					t.Fatalf("live drift not repaired: %+v", got.Spec)
				}
				if got.Spec.ClusterIP != "10.2.0.1" || got.Spec.Ports[0].NodePort != 30090 || got.Annotations["cloud.example/allocated"] != "keep" {
					t.Fatal("allocated fields or external annotation changed")
				}
				repeat := liveService()
				if !eq(repeat, got) {
					t.Fatal("repeat reconcile not equal")
				}
			})
		}
	}
}

// Only a manual change gets an event. A change of the cluster and the first
// write after an upgrade also differ from the live Service.
func TestApplyServiceFollowsTheClusterWithoutEvent(t *testing.T) {
	for name, change := range map[string]func(live, desired *corev1.Service){
		"changed cluster": func(live, desired *corev1.Service) {
			resource.ServiceDeepEqual(live, live.DeepCopy())
			desired.Spec.Type = corev1.ServiceTypeNodePort
		},
		"Service without a hash": func(live, _ *corev1.Service) {
			live.Spec.Type = corev1.ServiceTypeNodePort
		},
	} {
		t.Run(name, func(t *testing.T) {
			live, desired := liveService(), liveService()
			change(live, desired)
			wanted := desired.Spec.Type
			c := fake.NewClientBuilder().WithObjects(live).Build()
			recorder := record.NewFakeRecorder(10)
			if err := k8s.ApplyService(context.Background(), c, recorder, &v1.DorisCluster{}, desired, resource.ServiceDeepEqual); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(live), live); err != nil {
				t.Fatal(err)
			}
			if live.Spec.Type != wanted {
				t.Errorf("type %s, want %s", live.Spec.Type, wanted)
			}
			if len(recorder.Events) != 0 {
				t.Errorf("unexpected event: %s", <-recorder.Events)
			}
		})
	}
}

// A Service has the hash from the start. Otherwise the first manual change after the
// cluster was created looks like one of the cluster, and is reverted without a word.
func TestApplyServiceReportsTheFirstManualChange(t *testing.T) {
	for _, key := range []string{v1.ComponentResourceHash, dv1.DisaggregatedSpecHashValueAnnotation} {
		t.Run(key, func(t *testing.T) {
			ctx, c, recorder := context.Background(), fake.NewClientBuilder().Build(), record.NewFakeRecorder(10)
			apply := func() *corev1.Service {
				t.Helper()
				service := liveService()
				if err := k8s.ApplyService(ctx, c, recorder, &v1.DorisCluster{}, service, func(n, o *corev1.Service) bool {
					return resource.ServiceDeepEqualWithAnnoKey(n, o, key)
				}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(service), service); err != nil {
					t.Fatal(err)
				}
				return service
			}
			created := apply()
			if len(recorder.Events) != 0 {
				t.Fatalf("event about a new Service: %s", <-recorder.Events)
			}
			created.Spec.Ports[0].Port = 19030
			if err := c.Update(ctx, created); err != nil {
				t.Fatal(err)
			}
			if got := apply(); got.Spec.Ports[0].Port != 9030 || len(recorder.Events) != 1 {
				t.Fatalf("port %d, %d events about the manual change", got.Spec.Ports[0].Port, len(recorder.Events))
			}
			if event := <-recorder.Events; !strings.Contains(event, "ServiceReverted") || !strings.Contains(event, " fe: ports.") {
				t.Errorf("event about the manual change: %s", event)
			}
		})
	}
}

func TestServiceDefaultsAndAllocatedPortsAreEqual(t *testing.T) {
	desired := liveService()
	old := desired.DeepCopy()
	old.Spec.ClusterIP = "10.2.0.1"
	old.Spec.Ports[0].Protocol = corev1.ProtocolTCP
	old.Spec.Ports[0].NodePort = 30090
	old.Annotations = map[string]string{"cloud.example/allocated": "keep"}
	old.Labels["external"] = "keep"
	if !resource.ServiceDeepEqual(desired, old) {
		t.Fatal("API defaults or external metadata cause unnecessary update")
	}
}

func TestServiceLiveReconcileWithAPIDefaulting(t *testing.T) {
	environment := &envtest.Environment{}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}); err != nil {
		t.Fatal(err)
	}
	service := liveService()
	resource.ServiceDeepEqual(service, service.DeepCopy())
	if err := c.Create(ctx, service); err != nil {
		t.Fatal(err)
	}
	allocatedIP, nodePort := service.Spec.ClusterIP, service.Spec.Ports[0].NodePort
	if err := c.Patch(ctx, service, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"selector":{"app":"wrong"},"publishNotReadyAddresses":true}}`))); err != nil {
		t.Fatal(err)
	}
	recorder := record.NewFakeRecorder(10)
	if err := k8s.ApplyService(ctx, c, recorder, &v1.DorisCluster{}, liveService(), resource.ServiceDeepEqual); err != nil {
		t.Fatal(err)
	}
	if event := <-recorder.Events; !strings.Contains(event, " fe: selector, publishNotReadyAddresses.") {
		t.Errorf("event about the manual changes: %s", event)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(service), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Selector["app"] != "fe" || got.Spec.PublishNotReadyAddresses || got.Spec.ClusterIP != allocatedIP || got.Spec.Ports[0].NodePort != nodePort {
		t.Fatalf("incorrect repaired service: %+v", got.Spec)
	}
	rv := got.ResourceVersion
	if err := k8s.ApplyService(ctx, c, recorder, &v1.DorisCluster{}, liveService(), resource.ServiceDeepEqual); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(service), got); err != nil {
		t.Fatal(err)
	}
	if got.ResourceVersion != rv || len(recorder.Events) != 0 {
		t.Fatal("unchanged service was patched again")
	}
}

// A load balancer that the cluster gives up must not stay open.
func TestServiceLosesAnnotationsThatTheClusterGivesUp(t *testing.T) {
	environment := &envtest.Environment{}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}); err != nil {
		t.Fatal(err)
	}
	const scheme, ranges, foreign = "service.beta.kubernetes.io/aws-load-balancer-scheme", "service.beta.kubernetes.io/load-balancer-source-ranges", "example.com/note"
	wanted := func(serviceType corev1.ServiceType, annotations map[string]string) *corev1.Service {
		service := liveService()
		service.Spec.Type, service.Spec.LoadBalancerIP, service.Annotations = serviceType, "", annotations
		return service
	}
	recorder := record.NewFakeRecorder(10)
	apply := func(service *corev1.Service) *corev1.Service {
		t.Helper()
		if err := k8s.ApplyService(ctx, c, recorder, &v1.DorisCluster{}, service, resource.ServiceDeepEqual); err != nil {
			t.Fatal(err)
		}
		got := &corev1.Service{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(service), got); err != nil {
			t.Fatal(err)
		}
		delete(got.Annotations, v1.ComponentResourceHash)
		return got
	}
	expect := func(got *corev1.Service, serviceType corev1.ServiceType, annotations map[string]string) {
		t.Helper()
		if got.Spec.Type != serviceType || !maps.Equal(got.Annotations, annotations) {
			t.Fatalf("type %s, annotations %v; want %s, %v", got.Spec.Type, got.Annotations, serviceType, annotations)
		}
	}

	open := apply(wanted(corev1.ServiceTypeLoadBalancer, map[string]string{scheme: "internet-facing", ranges: "203.0.113.7/32"}))
	if err := client.WithFieldOwner(c, "someone-else").Patch(ctx, open, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"example.com/note":"keep"}}}`))); err != nil {
		t.Fatal(err)
	}
	expect(apply(wanted(corev1.ServiceTypeLoadBalancer, map[string]string{ranges: "203.0.113.7/32"})), corev1.ServiceTypeLoadBalancer, map[string]string{ranges: "203.0.113.7/32", foreign: "keep"})
	closed := apply(wanted(corev1.ServiceTypeClusterIP, nil))
	expect(closed, corev1.ServiceTypeClusterIP, map[string]string{foreign: "keep"})
	if again := apply(wanted(corev1.ServiceTypeClusterIP, nil)); again.ResourceVersion != closed.ResourceVersion || len(recorder.Events) != 0 {
		t.Fatal("unchanged service was patched again, or an event reports a change by hand")
	}
}
