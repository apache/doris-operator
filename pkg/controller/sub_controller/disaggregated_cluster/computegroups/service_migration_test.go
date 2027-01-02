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

package computegroups

import (
	"context"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestComputeServiceNameConflictWithoutWebhook(t *testing.T) {
	ctx := context.Background()
	for _, reverse := range []bool{false, true} {
		controller := &DisaggregatedComputeGroupsController{}
		d := newServiceTestDDC()
		a, b, unrelated := newServiceTestCG("cg1"), newServiceTestCG("cg1_external"), newServiceTestCG("independent")
		unrelated.Image = "doris:be"
		unrelated.LogNotStore = true
		unrelated.SecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64), RunAsGroup: new(int64)}
		existing := controller.newExternalService(d, a, nil)
		existing.Spec.ClusterIP = "10.0.0.7"
		if reverse {
			existing = controller.newInternalService(d, b, nil)
			a, b = b, a
		}
		d.Spec.ComputeGroups = []dv1.ComputeGroup{*a, *b, *unrelated}
		fe := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.GetFEServiceName()}, Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "10.0.0.5"}}}}}
		cl := fake.NewClientBuilder().WithObjects(fe, existing).Build()
		controller.K8sclient = cl
		controller.K8srecorder = record.NewFakeRecorder(20)
		before := &corev1.Service{}
		key := client.ObjectKeyFromObject(existing)
		if err := cl.Get(ctx, key, before); err != nil {
			t.Fatal(err)
		}
		err := controller.Sync(ctx, d, nil)
		if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(err.Error(), existing.Name) {
			t.Fatalf("expected blocked collision: %v", err)
		}
		after := &corev1.Service{}
		if err := cl.Get(ctx, key, after); err != nil || !equality.Semantic.DeepEqual(before, after) {
			t.Fatalf("changed the occupied Service: %v %+v", err, after)
		}
		for _, name := range []string{d.GetCGServiceName(unrelated), d.GetCGExternalServiceName(unrelated)} {
			if e := cl.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: name}, &corev1.Service{}); e != nil {
				t.Fatalf("unrelated Service %s skipped: %v (sync: %v)", name, e, err)
			}
		}
	}
}

func TestComputeGroupServiceMigration(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []string{"legacy", "fixed NodePort", "wrong owner", "wrong group", "wrong selector", "occupied access", "access belongs to another group"} {
		t.Run(tc, func(t *testing.T) {
			c := &DisaggregatedComputeGroupsController{}
			d, g := newServiceTestDDC(), newServiceTestCG("cg1")
			if tc == "fixed NodePort" {
				g.Service = &dv1.ExportService{Type: corev1.ServiceTypeNodePort, PortMaps: []dv1.PortMap{{TargetPort: 9050, NodePort: 31050}}}
			}
			legacy := c.newExternalService(d, g, nil)
			legacy.Name = d.GetCGServiceName(g)
			legacy.UID = "old"
			legacy.Spec.ClusterIP = "10.0.0.2"
			objects := []client.Object{legacy}
			switch tc {
			case "wrong owner":
				legacy.OwnerReferences[0].UID = "other"
			case "wrong group":
				legacy.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] = "other"
			case "wrong selector":
				legacy.Spec.Selector[dv1.DorisDisaggregatedPodType] = "fe"
			case "occupied access", "access belongs to another group":
				access := c.newExternalService(d, g, nil)
				if tc == "occupied access" {
					access.OwnerReferences = nil
				} else {
					access.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] = "cg1_external"
				}
				objects = append(objects, access)
			}
			cl := fake.NewClientBuilder().WithObjects(objects...).Build()
			c.K8sclient = cl
			sync := func() error {
				return c.reconcileServices(ctx, d, c.newInternalService(d, g, nil), c.newExternalService(d, g, nil))
			}
			err := sync()
			var got corev1.Service
			if e := cl.Get(ctx, client.ObjectKeyFromObject(legacy), &got); e != nil {
				t.Fatal(e)
			}
			if tc != "legacy" && tc != "fixed NodePort" {
				if err == nil || got.UID != "old" || got.Spec.ClusterIP != legacy.Spec.ClusterIP {
					t.Fatalf("expected to retain old Service: %v %+v", err, got)
				}
				return
			}
			if err != nil || got.Spec.ClusterIP != "None" || !got.Spec.PublishNotReadyAddresses {
				t.Fatalf("migration failed: %v %+v", err, got.Spec)
			}
			if err := sync(); err != nil {
				t.Fatal(err)
			}
			var access corev1.Service
			if err := cl.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: d.GetCGExternalServiceName(g)}, &access); err != nil {
				t.Fatal(err)
			}
			if tc == "fixed NodePort" && !sharesNodePort(legacy, &access) {
				t.Fatal("lost fixed NodePort")
			}
			for _, service := range []*corev1.Service{&got, &access} {
				if service.Annotations[dv1.DisaggregatedSpecHashValueAnnotation] == "" {
					t.Errorf("Service %s has no hash, so its first manual change would not be reported", service.Name)
				}
			}
		})
	}
}

func TestMissingFEHoldsComputeGroupObservation(t *testing.T) {
	d := newServiceTestDDC()
	d.Spec.ComputeGroups = []dv1.ComputeGroup{*newServiceTestCG("group")}
	c := &DisaggregatedComputeGroupsController{}
	c.K8sclient = fake.NewClientBuilder().Build()
	err := c.Sync(context.Background(), d, nil)
	if state, ok := condition.From(err); !ok || !state.Waiting || state.Reason != condition.ReasonWaitFEAvailable {
		t.Fatalf("skipped group must report waiting: %v", err)
	}
}
