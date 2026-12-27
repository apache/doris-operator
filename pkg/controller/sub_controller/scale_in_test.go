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

package sub_controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The claims of the FEs tell how many there were before the cluster was created
// again with fewer.
func TestWaitForFrontendCountsTheClaims(t *testing.T) {
	fe := map[string]string{"app": "fe"}
	claim := func(name string, labels map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: labels}}
	}
	deleted := claim("meta-doris-fe-2", fe)
	deleted.Finalizers, deleted.DeletionTimestamp = []string{"kubernetes.io/pvc-protection"}, ptr.To(metav1.Now())
	const hint = ". feSpec.replicas is 1, but PVCs of 3 FEs exist. If this cluster had 3 FEs before it was deleted and created again, " +
		"FE starts only while more than half of its voting FEs run: set replicas to 3, and electionNumber to its earlier value"
	for _, tc := range []struct {
		name     string
		replicas int32
		claims   []*corev1.PersistentVolumeClaim
		want     string
	}{
		{"fewer replicas than claims", 1, []*corev1.PersistentVolumeClaim{claim("meta-doris-fe-0", fe), claim("meta-doris-fe-1", fe), claim("meta-doris-fe-2", fe)}, hint},
		{"a gap in the claims", 1, []*corev1.PersistentVolumeClaim{claim("meta-doris-fe-2", fe)}, hint},
		{"as many replicas", 3, []*corev1.PersistentVolumeClaim{claim("meta-doris-fe-2", fe)}, ""},
		{"claim of a removed FE", 1, []*corev1.PersistentVolumeClaim{claim("meta-doris-fe-0", fe), deleted}, ""},
		{"claims of others", 1, []*corev1.PersistentVolumeClaim{claim("meta-doris-fe-2", nil), claim("other-doris-fe-2", fe), claim("meta-doris-fe-old", fe)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-fe", Namespace: "test"}, Spec: appv1.StatefulSetSpec{Replicas: &tc.replicas,
				Selector: &metav1.LabelSelector{MatchLabels: fe}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{*claim("meta", nil)}}}
			c := fake.NewClientBuilder().WithObjects(live)
			for _, pvc := range tc.claims {
				c.WithObjects(pvc.DeepCopy())
			}
			for _, name := range []string{"doris-fe", "missing"} {
				wait := errors.New("FE is not ready")
				err := WaitForFrontend(context.Background(), c.Build(), client.ObjectKey{Namespace: "test", Name: name}, wait)
				held, ok := condition.From(err)
				if !ok || !held.Waiting || held.Reason != condition.ReasonWaitFEAvailable || !errors.Is(err, wait) {
					t.Fatalf("got %+v", err)
				}
				if got := strings.TrimPrefix(err.Error(), wait.Error()); (name == "doris-fe" && got != tc.want) || (name == "missing" && got != "") {
					t.Errorf("%s: got the hint %q, want %q", name, got, tc.want)
				}
			}
		})
	}
}

func TestFrontendInPod(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "doris-fe-1", Namespace: "test"}, Status: corev1.PodStatus{PodIP: "10.0.0.11"}}
	ipv6 := pod.DeepCopy()
	ipv6.Status.PodIP = "fd00::11"
	pending := pod.DeepCopy()
	pending.Status.PodIP = ""
	for _, tc := range []struct {
		name, host string
		pod        *corev1.Pod
		want       bool
	}{
		{"hostname", "doris-fe-1.doris-fe-internal.test.svc.cluster.local", pod, true},
		{"custom cluster domain", "doris-fe-1.doris-fe-internal.test.svc.example.org", pod, true},
		{"hostname of a Pod without an IP", "doris-fe-1.doris-fe-internal.test.svc.cluster.local", pending, true},
		{"another ordinal", "doris-fe-10.doris-fe-internal.test.svc.cluster.local", pod, false},
		{"another namespace", "doris-fe-1.doris-fe-internal.other.svc.cluster.local", pod, false},
		{"IP", "10.0.0.11", pod, true},
		{"earlier IP", "10.0.0.99", pod, false},
		{"IP and a Pod without an IP", "10.0.0.11", pending, false},
		{"IPv6 as Java writes it", "fd00:0:0:0:0:0:0:11", ipv6, true},
		{"empty", "", pending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FrontendInPod(tc.host, tc.pod, "doris-fe-internal"); got != tc.want {
				t.Fatalf("FrontendInPod(%q) = %v, want %v", tc.host, got, tc.want)
			}
		})
	}
}
