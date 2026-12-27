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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
