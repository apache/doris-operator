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
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
)

// Kubernetes classifies a Pod as Guaranteed only when every container,
// including init containers and restartable sidecars, requests exactly its
// CPU and memory limits. The helper must not demote a Pod whose main
// container is configured for Guaranteed QoS.
func TestHelperKeepsGuaranteedQoS(t *testing.T) {
	ctx := context.Background()
	for _, component := range []string{"be", "cn", "compute"} {
		t.Run(component, func(t *testing.T) {
			owner, st, c := fixture(t, 10001)
			main := &st.Spec.Template.Spec.Containers[0]
			main.Name = component
			fixed := corev1.ResourceList{corev1.ResourceCPU: quantity.MustParse("2"), corev1.ResourceMemory: quantity.MustParse("3Gi")}
			main.Resources = corev1.ResourceRequirements{Requests: fixed.DeepCopy(), Limits: fixed.DeepCopy()}
			mode := resource.SystemInitNodePrepared
			if err := PrepareBackend(ctx, c, owner, st, BackendPolicy{WorkloadGroup: true, SystemInitMode: &mode}, nil); err != nil {
				t.Fatal(err)
			}
			if err := AttachHelper(st, true); err != nil {
				t.Fatal(err)
			}
			if !hasInit(st, helperName) {
				t.Fatal("expected the Workload Group helper")
			}
			pod := st.Spec.Template.Spec
			for _, container := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
				for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
					request, limit := container.Resources.Requests[name], container.Resources.Limits[name]
					if request.IsZero() || request.Cmp(limit) != 0 {
						t.Fatalf("container %s makes the Pod Burstable: %s request %s, limit %s", container.Name, name, request.String(), limit.String())
					}
				}
			}
		})
	}
}
