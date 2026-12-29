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

package charts_test

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	ddcfe "github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestFEHeapMemory(t *testing.T) {
	const values = `feSpec:
  heapMemory: 2Gi
  containerSecurityContext: {runAsUser: 0, runAsGroup: 0}
`
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	rec := record.NewFakeRecorder(10)
	check := func(st *appsv1.StatefulSet, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(st.Spec.Template.Spec.Containers[0].Command, " "), "-Xms2048m -Xmx2048m") {
			t.Fatal("heapMemory did not reach the FE container")
		}
	}
	var dcr v1.DorisCluster
	out := renderTemplate(t, "doris", "templates/doriscluster.yaml", values)
	if err := yaml.Unmarshal(out, &dcr); err != nil {
		t.Fatal(err)
	}
	check(fe.New(c, rec).RenderStatefulSet(ctx, &dcr, nil))
	ddc := renderDisaggregatedCluster(t, values)
	fc := &ddcfe.DisaggregatedFEController{}
	fc.K8sclient = c
	fc.K8srecorder = rec
	check(fc.RenderStatefulSet(ctx, &ddc, nil))
}

func TestDisaggregatedFEHeapConfig(t *testing.T) {
	for _, tc := range []struct{ name, values, want string }{
		{"default", "", "-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80"},
		{"small", "feSpec: {resources: {limits: {memory: 4Gi}}}", "-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80"},
		// The Operator replaces the heap in it. An FE of an earlier Operator that restarts
		// before keeps this one, and does not start without the key.
		{"fixed", "feSpec: {heapMemory: 2Gi}", "-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80"},
		{"unlimited", "feSpec: {resources: {limits: {memory: null}}}", "-Xmx8192m -Xms8192m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderTemplate(t, "doris-disaggregated", "templates/fe-configmap.yaml", tc.values)
			var cm corev1.ConfigMap
			if err := yaml.UnmarshalStrict(out, &cm); err != nil {
				t.Fatal(err)
			}
			conf := cm.Data["fe.conf"]
			if !strings.Contains(conf, "enable_fqdn_mode=true") || !strings.Contains(conf, "JAVA_OPTS_FOR_JDK_17=") || !strings.Contains(conf, tc.want) ||
				strings.Contains(conf, "8192m") != (tc.name == "unlimited") {
				t.Fatal(conf)
			}
		})
	}
}
