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

package runtimeuser

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// A probe that cannot pull its image or cannot be scheduled stays until the
// cluster is corrected. Correcting the cluster changes its generation, and
// the probes of earlier generations are deleted.
func TestSupersededProbesAreDeleted(t *testing.T) {
	ctx := context.Background()
	owner, st, c := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext = nil
	owner.Generation = 1
	if err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil); err == nil {
		t.Fatal("the first probe finished at once")
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods); err != nil || len(pods.Items) != 1 {
		t.Fatalf("probes=%d err=%v", len(pods.Items), err)
	}
	failed := pods.Items[0]
	if !strings.HasPrefix(failed.Name, probePrefix) || failed.Annotations[probeGenerationAnnotation] != "1" {
		t.Fatalf("probe %s lacks the generation: %v", failed.Name, failed.Annotations)
	}
	failed.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "identity",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	if err := c.Status().Update(ctx, &failed); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(ctx, c, owner, st.DeepCopy(), BackendPolicy{}, nil); err == nil {
		t.Fatal("a probe that cannot pull its image passed")
	} else if reason, waiting := classification(t, err); reason != condition.ReasonImageIdentityBlocked || waiting {
		t.Fatalf("reason %s: %v", reason, err)
	}
	// The probe of the current generation is kept: it is read again.
	if err := DeleteSupersededProbes(ctx, c, owner); err != nil {
		t.Fatal(err)
	}
	if err := c.List(ctx, &pods); err != nil || len(pods.Items) != 1 {
		t.Fatalf("probes=%d err=%v", len(pods.Items), err)
	}

	// The corrected cluster has a new generation and a new probe.
	owner.Generation = 2
	corrected := st.DeepCopy()
	corrected.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry"}}
	if err := PrepareBackend(ctx, c, owner, corrected, BackendPolicy{}, nil); err == nil {
		t.Fatal("the new probe finished at once")
	}
	if err := DeleteSupersededProbes(ctx, c, owner); err != nil {
		t.Fatal(err)
	}
	if err := c.List(ctx, &pods); err != nil || len(pods.Items) != 1 || pods.Items[0].Name == failed.Name ||
		pods.Items[0].Annotations[probeGenerationAnnotation] != "2" {
		t.Fatalf("probes after the correction: %+v err=%v", pods.Items, err)
	}
}

func TestDeleteSupersededProbesKeepsOtherPods(t *testing.T) {
	ctx := context.Background()
	owner, _, c := fixture(t, 10001)
	owner.Generation = 3
	mine := []metav1.OwnerReference{{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: "doris", UID: owner.UID, Controller: ptr.To(true)}}
	other := []metav1.OwnerReference{{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: "other", UID: "other", Controller: ptr.To(true)}}
	for _, pod := range []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: probePrefix + "earlier", Annotations: map[string]string{probeGenerationAnnotation: "2"}, OwnerReferences: mine}},
		{ObjectMeta: metav1.ObjectMeta{Name: probePrefix + "unknown", OwnerReferences: mine}},
		{ObjectMeta: metav1.ObjectMeta{Name: probePrefix + "current", Annotations: map[string]string{probeGenerationAnnotation: "3"}, OwnerReferences: mine}},
		{ObjectMeta: metav1.ObjectMeta{Name: probePrefix + "other", Annotations: map[string]string{probeGenerationAnnotation: "1"}, OwnerReferences: other}},
		{ObjectMeta: metav1.ObjectMeta{Name: "doris-be-0", OwnerReferences: mine}},
	} {
		pod.Namespace = owner.Namespace
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	if err := DeleteSupersededProbes(ctx, c, owner); err != nil {
		t.Fatal(err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, pod := range pods.Items {
		names = append(names, pod.Name)
	}
	slices.Sort(names)
	// A probe without the generation, from an earlier Operator, may still
	// be read in the current generation.
	if want := []string{"doris-be-0", probePrefix + "current", probePrefix + "other", probePrefix + "unknown"}; !slices.Equal(names, want) {
		t.Fatalf("pods %v, want %v", names, want)
	}
}
