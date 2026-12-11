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

package preflight

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestOperatorCapabilityEvidence(t *testing.T) {
	for _, tc := range []struct {
		images []string
		old    bool
	}{
		{[]string{"apache/doris:operator-25.8.0"}, true},
		{[]string{"docker.io/apache/doris:operator-26.0.1"}, true},
		{[]string{"apache/doris:operator-latest"}, false},
		{[]string{"registry:5000/internal/doris-operator:v25.8.0"}, false},
		{[]string{"apache/doris@sha256:" + strings.Repeat("a", 64)}, false},
		{[]string{"apache/doris:operator-26.0.1", "apache/doris:operator-latest"}, false},
	} {
		var objects []client.Object
		for i, image := range tc.images {
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("doris-operator-%d", i), Namespace: "test"}}
			deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "operator", Image: image}}
			objects = append(objects, deployment)
		}
		var result report
		if old := checkOperator(context.Background(), fake.NewClientBuilder().WithObjects(objects...).Build(), "test", &result); old != tc.old ||
			!old && (len(result) != 1 || result[0].Status != pending) {
			t.Errorf("%v: %v", tc.images, result)
		}
	}
}

func TestOperatorReleaseOfDigestPinnedImage(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		image, status, message string
		old                    bool
	}{
		{"apache/doris:operator-26.0.1" + digest, advice, "test/doris-operator declares release 26.0.1", true},
		{"registry.example:5000/apache/doris-operator:26.0.1" + digest, advice, "declares release 26.0.1", true},
		{"docker.io/apache/doris:operator-26.0.2" + digest, passed, "test/doris-operator has rolled out Apache Doris Operator 26.0.2", false},
		{"apache/doris" + digest, pending, "test/doris-operator pins its image by digest without a tag, so its release is unknown", false},
	} {
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "doris-operator", Namespace: "test"},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 10, UpdatedReplicas: 1, ReadyReplicas: 1}}
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "operator", Image: tc.image}}
		var result report
		old := checkOperator(context.Background(), fake.NewClientBuilder().WithObjects(deployment).Build(), "test", &result)
		if old != tc.old || len(result) != 1 || result[0].Status != tc.status || !strings.Contains(result[0].Message, tc.message) {
			t.Errorf("%s: old=%v %+v", tc.image, old, result)
		}
	}
	// The BE startup check of the 4.1.5 image rejects nofile=unlimited.
	c := component{template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "be", Image: "apache/doris:be-4.1.5" + digest}}}}}
	var nodes report
	nodes.checkBENodeSettings(c, "node", nodeSettings{mapCount: operatorresource.MinBEMapCount, nofile: "unlimited"}, false, "admin")
	if len(nodes) != 1 || nodes[0].Status != blocked {
		t.Fatalf("a digest-pinned 4.1.5 BE image was not recognized: %+v", nodes)
	}
}

func TestProbeIdentityResourcesAndStorageAnnotations(t *testing.T) {
	c := component{template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(10001))},
		Containers: []corev1.Container{{Name: "be", Image: "custom/be", SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0))},
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
				"example.com/gpu": resource.MustParse("1"),
			}}}},
	}}}
	probe := c.probePod("id -u; id -g")
	if cpu := probe.Spec.Containers[0].Resources.Requests.Cpu(); cpu.String() != "250m" ||
		len(probe.Spec.Containers[0].Resources.Requests) != 2 ||
		len(c.template.Spec.Containers[0].Resources.Requests) != 3 {
		t.Fatal("probe did not preserve quota inputs or modified the workload")
	}
	u, g := configuredRuntimeIDs(c.template.Spec)
	id, err := parseRuntimeID("0\n25010\n")
	if err != nil || !id.matches(u, g) || id.matches(ptr.To(int64(10001)), g) {
		t.Fatalf("explicit root UID or image GID was lost: %v %v", id, err)
	}
	var report report
	report.checkBENodeSettings(c, "node", nodeSettings{uid: 0, gid: 25010, mapCount: operatorresource.MinBEMapCount, nofile: "unlimited"}, false, "admin")
	if report[0].Status != pending {
		t.Fatalf("custom image's nofile handling is unknown: %v", report)
	}
	tracking := map[string]string{operatorresource.PVCManagerAnnotationApache: "operator", dorisv1.ComponentResourceHash: "hash"}
	if hasStorageAnnotations(tracking) {
		t.Fatal("operator tracking annotations changed probe eligibility")
	}
	tracking["storage.example.com/binding"] = "specific"
	if !hasStorageAnnotations(tracking) {
		t.Fatal("storage annotation should require separate evidence")
	}
}

func TestProbeCleanupUsesUIDAfterCancellation(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "disposable", Namespace: "test", UID: "original",
		Labels: map[string]string{probeRunLabel: "disposable"}}}
	var checked bool
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, _ client.WithWatch, _ client.Object, opts ...client.DeleteOption) error {
			var options client.DeleteOptions
			options.ApplyOptions(opts)
			checked = ctx.Err() == nil && options.Preconditions != nil && ptr.Deref(options.Preconditions.UID, "") == pod.UID
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.Name, errors.New("sensitive admission detail"))
		},
	}).Build()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (probeRunner{api: c}).cleanup(ctx, pod)
	var result report
	result.probeFailure("probe", err, false)
	if !checked || len(result) != 1 || result[0].Status != blocked || strings.Contains(result[0].Message, "sensitive") {
		t.Fatalf("cleanup must use the original UID and redact API detail: %v", result)
	}
}
