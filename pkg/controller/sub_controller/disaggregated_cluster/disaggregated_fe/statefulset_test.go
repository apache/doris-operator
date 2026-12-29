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

package disaggregated_fe

import (
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	kr "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/pointer"
	"k8s.io/utils/ptr"
)

func Test_NewPodTemplateSpec_TerminationGracePeriodSeconds(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ddc",
			Namespace: "default",
		},
		Spec: dv1.DorisDisaggregatedClusterSpec{
			FeSpec: dv1.FeSpec{
				CommonSpec: dv1.CommonSpec{
					Replicas: pointer.Int32(1),
					Image:    "apache/doris:fe-4.1.6",
				},
			},
		},
	}

	dfc := &DisaggregatedFEController{}
	pts := dfc.NewPodTemplateSpec(ddc, map[string]interface{}{})
	if pts.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("expected FE terminationGracePeriodSeconds")
	}
	if *pts.Spec.TerminationGracePeriodSeconds != resource.DEFAULT_FE_TERMINATION_GRACE_PERIOD_SECONDS {
		t.Errorf("expected FE terminationGracePeriodSeconds=%d, got %d", resource.DEFAULT_FE_TERMINATION_GRACE_PERIOD_SECONDS, *pts.Spec.TerminationGracePeriodSeconds)
	}
	foundPodInfoMount := false
	for _, c := range pts.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, vm := range c.VolumeMounts {
			if vm.Name == resource.POD_INFO_VOLUME_NAME && vm.MountPath == resource.POD_INFO_PATH {
				foundPodInfoMount = true
				break
			}
		}
	}
	if !foundPodInfoMount {
		t.Fatalf("expected FE container to keep podinfo mount %q at %q", resource.POD_INFO_VOLUME_NAME, resource.POD_INFO_PATH)
	}
}

// Before 25.3.0, the FE builder raised any claim request below 100Gi to
// 100Gi (#304). The metadata and log claims must keep the requested size.
func TestNewStatefulsetKeepsRequestedStorage(t *testing.T) {
	want := kr.MustParse("10Gi")
	// A new spec per case, so an in-place change in one case cannot leak
	// into the other.
	claim := func() corev1.PersistentVolumeClaimSpec {
		return corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: want},
			},
		}
	}
	for name, spec := range map[string]dv1.CommonSpec{
		"persistentVolume":  {PersistentVolume: &dv1.PersistentVolume{PersistentVolumeClaimSpec: claim()}},
		"persistentVolumes": {PersistentVolumes: []dv1.PersistentVolume{{PersistentVolumeClaimSpec: claim()}}},
	} {
		t.Run(name, func(t *testing.T) {
			spec.Replicas = ptr.To(int32(1))
			ddc := &dv1.DorisDisaggregatedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-ddc", Namespace: "default"},
				Spec:       dv1.DorisDisaggregatedClusterSpec{FeSpec: dv1.FeSpec{CommonSpec: spec}},
			}
			claims := (&DisaggregatedFEController{}).NewStatefulset(ddc, nil).Spec.VolumeClaimTemplates
			if len(claims) != 2 {
				t.Fatalf("expected claims for the metadata and log directories, got %d", len(claims))
			}
			for _, c := range claims {
				if got := c.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(want) != 0 {
					t.Errorf("claim %s requests %s, want %s", c.Name, got.String(), want.String())
				}
			}
		})
	}
}

// While a port changes, the Service finds the port of each pod by its name.
func TestServicePortsAreContainerPorts(t *testing.T) {
	config := map[string]interface{}{resource.HTTP_PORT: "8031", resource.QUERY_PORT: "9031", resource.ARROW_FLIGHT_SQL_PORT: "9999"}
	declared := map[string]int32{}
	for _, port := range resource.GetDisaggregatedContainerPorts(config, dv1.DisaggregatedFE) {
		declared[port.Name] = port.ContainerPort
	}
	ports := newFEServicePorts(config, nil)
	if len(ports) != 5 {
		t.Errorf("the Service has %d ports, want 5", len(ports))
	}
	for _, port := range ports {
		if declared[port.Name] != port.Port {
			t.Errorf("the container declares port %s as %d, and the Service as %d", port.Name, declared[port.Name], port.Port)
		}
	}
}
