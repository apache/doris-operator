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
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestApplyRejectsForeignOwnedResource(t *testing.T) {
	expected := metav1.OwnerReference{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: "doris", UID: "current"}
	for _, test := range []struct {
		name   string
		owners []metav1.OwnerReference
		ok     bool
	}{
		{"legacy owner", []metav1.OwnerReference{expected}, true},
		{"old cluster UID", []metav1.OwnerReference{{APIVersion: expected.APIVersion, Kind: expected.Kind, Name: expected.Name, UID: "old"}}, false},
		{"unowned collision", nil, false},
		{"foreign controller", []metav1.OwnerReference{expected, {APIVersion: "other/v1", Kind: "Other", Name: "other", UID: "other", Controller: ptr.To(true)}}, false},
	} {
		for _, kind := range []string{"Service", "StatefulSet"} {
			t.Run(test.name+"/"+kind, func(t *testing.T) {
				var old, desired client.Object
				if kind == "Service" {
					old = &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "collision", Namespace: "test", OwnerReferences: test.owners}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "original"}}}
					desired = &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "collision", Namespace: "test", OwnerReferences: []metav1.OwnerReference{expected}}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "new"}}}
				} else {
					old = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "collision", Namespace: "test", OwnerReferences: test.owners}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))}}
					desired = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "collision", Namespace: "test", OwnerReferences: []metav1.OwnerReference{expected}}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(2))}}
				}
				c := fake.NewClientBuilder().WithObjects(old).Build()
				var err error
				if kind == "Service" {
					err = k8s.ApplyService(context.Background(), c, record.NewFakeRecorder(10), &dorisv1.DorisCluster{}, desired.(*corev1.Service), resource.ServiceDeepEqual)
				} else {
					err = k8s.ApplyStatefulSet(context.Background(), c, desired.(*appsv1.StatefulSet), func(*appsv1.StatefulSet, *appsv1.StatefulSet) bool { return false })
				}
				if (err == nil) != test.ok {
					t.Fatalf("allowed=%v err=%v", test.ok, err)
				}
				if !test.ok {
					got := old.DeepCopyObject().(client.Object)
					if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), got); err != nil {
						t.Fatal(err)
					}
					if kind == "Service" && got.(*corev1.Service).Spec.Selector["app"] != "original" {
						t.Fatal("foreign selector overwritten")
					}
					if kind == "StatefulSet" && *got.(*appsv1.StatefulSet).Spec.Replicas != 1 {
						t.Fatal("foreign replicas overwritten")
					}
				}
			})
		}
	}
}

// cg-1 and cg_1 are one compute group, and both could write the same Service. A
// Service of any other group is refused.
func TestServiceOfAnotherComputeGroup(t *testing.T) {
	service := func(id string) *corev1.Service {
		labels := map[string]string{dv1.DorisDisaggregatedClusterName: "d", dv1.DorisDisaggregatedComputeGroupUniqueId: id}
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "d-cg-1", Namespace: "test", Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{Kind: "DorisDisaggregatedCluster", Name: "d", UID: "d"}}}, Spec: corev1.ServiceSpec{Selector: labels}}
	}
	for id, ok := range map[string]bool{"cg-1": true, "cg_1": true, "cg1": false, "cg-2": false} {
		if err := k8s.ValidateServiceOwnership(service("cg_1"), service(id)); (err == nil) != ok {
			t.Errorf("Service of %s for cg_1: got %v", id, err)
		}
	}
}

func TestHPAUpdateRejectsForeignOwner(t *testing.T) {
	old := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "cn-hpa", Namespace: "test", OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: "other"}}}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 3}}
	desired := old.DeepCopy()
	desired.OwnerReferences = []metav1.OwnerReference{{Name: "doris", UID: "current"}}
	desired.Spec.MaxReplicas = 7
	c := fake.NewClientBuilder().WithObjects(old).Build()
	if err := k8s.CreateOrUpdateClientObject(context.Background(), c, desired); err == nil {
		t.Fatal("foreign HPA was adopted")
	}
	got := &autoscalingv2.HorizontalPodAutoscaler{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.MaxReplicas != 3 {
		t.Fatal("foreign HPA was overwritten")
	}
}

// The pre-check reads a StatefulSet by its name only, so the label counts too.
func TestLostOwner(t *testing.T) {
	now := metav1.Now()
	for _, test := range []struct {
		name string
		edit func(*metav1.ObjectMeta)
		want bool
	}{
		{"of the cluster", func(*metav1.ObjectMeta) {}, true},
		{"without the label", func(object *metav1.ObjectMeta) { object.Labels = nil }, false},
		{"label of another cluster", func(object *metav1.ObjectMeta) { object.Labels[dorisv1.OwnerReference] = "e" }, false},
		{"name that the Operator does not use", func(object *metav1.ObjectMeta) { object.Name = "d-copy" }, false},
		{"with an owner", func(object *metav1.ObjectMeta) {
			object.OwnerReferences = []metav1.OwnerReference{{Kind: "Other", Name: "d", UID: "other"}}
		}, false},
		{"being deleted", func(object *metav1.ObjectMeta) { object.DeletionTimestamp = &now }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			object := metav1.ObjectMeta{Name: "d-be", Namespace: "test", Labels: map[string]string{dorisv1.OwnerReference: "d"}}
			test.edit(&object)
			cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "test", UID: "current"}}
			if got := k8s.LostOwner(cluster, &appsv1.StatefulSet{ObjectMeta: object}); got != test.want {
				t.Errorf("got %t, want %t", got, test.want)
			}
		})
	}
}
