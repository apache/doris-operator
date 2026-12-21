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

package autoscaling

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	app "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// A whole-Pod Resource metric counts restartable init containers (sidecars)
// like the HPA does, while a ContainerResource metric counts only its
// container. Plain init containers are never counted.
func TestResourceMetricCountsSidecarsLikeTheHPA(t *testing.T) {
	now := time.Now()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/metrics.k8s.io/v1beta1/namespaces/ns/pods" {
			t.Error(r.URL)
		}
		fmt.Fprintf(w, `{"items":[{"metadata":{"name":"cn-0","namespace":"ns"},"timestamp":"%s",`+
			`"containers":[{"name":"cn","usage":{"cpu":"100m"}},{"name":"doris-cgroup-helper","usage":{"cpu":"100m"}}]}]}`, now.UTC().Format(time.RFC3339))
	}))
	defer server.Close()
	always := core.ContainerRestartPolicyAlways
	cpu := func(v string) core.ResourceRequirements {
		return core.ResourceRequirements{Requests: core.ResourceList{core.ResourceCPU: resource.MustParse(v)}}
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cn-0", Namespace: "ns"},
		Spec: core.PodSpec{
			InitContainers: []core.Container{{Name: "prepare-helper-config", Resources: cpu("1")},
				{Name: "doris-cgroup-helper", RestartPolicy: &always, Resources: cpu("100m")}},
			Containers: []core.Container{{Name: "cn", Resources: cpu("500m")}}},
		Status: core.PodStatus{StartTime: &metav1.Time{Time: now.Add(-time.Hour)}}}
	p := &Pool{STS: &app.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns"}}, Pods: map[string]*core.Pod{pod.Name: pod},
		Selector: labels.Everything(), Status: &api.PoolStatus{}, engine: &Engine{metrics: metricReader{server.URL, server.Client()}}, now: now}
	hundred := int32(100)
	target := v2.MetricTarget{Type: v2.UtilizationMetricType, AverageUtilization: &hundred}

	whole, _, err := p.measure(context.Background(), v2.MetricSpec{Type: v2.ResourceMetricSourceType,
		Resource: &v2.ResourceMetricSource{Name: core.ResourceCPU, Target: target}})
	// (100m + 100m) / (500m + 100m), as the HPA computes it.
	if err != nil || math.Abs(whole-1.0/3) > 1e-9 {
		t.Fatalf("whole Pod: %v %v", whole, err)
	}
	main, _, err := p.measure(context.Background(), v2.MetricSpec{Type: v2.ContainerResourceMetricSourceType,
		ContainerResource: &v2.ContainerResourceMetricSource{Name: core.ResourceCPU, Container: "cn", Target: target}})
	if err != nil || math.Abs(main-0.2) > 1e-9 {
		t.Fatalf("main container: %v %v", main, err)
	}
}
