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
	"reflect"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The preview keeps a policy annotation of the live cluster only when
// applying a manifest without it keeps it too.
func TestPreviewKeepsThePolicyAnnotationsThatTheApplyKeeps(t *testing.T) {
	const heap, config = feheap.PolicyAnnotation, runtimeconfig.PolicyAnnotation
	owns := func(manager string, operation metav1.ManagedFieldsOperationType, key string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: operation, APIVersion: "doris.selectdb.com/v1", FieldsType: "FieldsV1",
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{".":{},"f:` + key + `":{}}}}`)}}
	}
	operator := []metav1.ManagedFieldsEntry{owns("dorisoperator", metav1.ManagedFieldsOperationUpdate, heap), owns("dorisoperator", metav1.ManagedFieldsOperationUpdate, config)}
	for _, tc := range []struct {
		name        string
		live        map[string]string
		managed     []metav1.ManagedFieldsEntry
		manifest    string
		want        map[string]string
		kept        []string
		renderError string
	}{
		{name: "Operator records", live: map[string]string{heap: feheap.Legacy, config: runtimeconfig.Legacy}, managed: operator,
			want: map[string]string{heap: feheap.Legacy, config: runtimeconfig.Legacy}, kept: []string{heap + "=legacy", config + "=legacy"}},
		{name: "kubectl apply set the value", live: map[string]string{heap: "bogus", config: runtimeconfig.Legacy,
			corev1.LastAppliedConfigAnnotation: `{"apiVersion":"doris.selectdb.com/v1","kind":"DorisCluster","metadata":{"annotations":{"` + heap + `":"bogus"},"name":"demo","namespace":"test"}}`},
			managed: operator[1:], want: map[string]string{config: runtimeconfig.Legacy}, kept: []string{config + "=legacy"}},
		{name: "server-side apply set the value", live: map[string]string{heap: "bogus"},
			managed: []metav1.ManagedFieldsEntry{owns("kubectl", metav1.ManagedFieldsOperationApply, heap)}, want: map[string]string{}},
		{name: "Helm set the value", live: map[string]string{heap: "bogus"},
			managed: []metav1.ManagedFieldsEntry{owns("helm", metav1.ManagedFieldsOperationUpdate, heap)}, want: map[string]string{}},
		{name: "kubectl annotate set the value", live: map[string]string{heap: "bogus"},
			managed:     []metav1.ManagedFieldsEntry{owns("kubectl-annotate", metav1.ManagedFieldsOperationUpdate, heap)},
			want:        map[string]string{heap: "bogus"},
			kept:        []string{heap + " (an unsupported value)"},
			renderError: "the " + heap + " annotation must be auto or legacy"},
		{name: "the manifest sets the value", live: map[string]string{heap: feheap.Legacy, config: runtimeconfig.Legacy}, managed: operator,
			manifest: heap + ": auto", want: map[string]string{heap: feheap.Auto, config: runtimeconfig.Legacy}, kept: []string{config + "=legacy"}},
		{name: "the manifest sets an invalid value", live: map[string]string{config: runtimeconfig.Legacy}, managed: operator[1:],
			manifest: config + ": VerifyOnly", want: map[string]string{config: "VerifyOnly"},
			renderError: "the " + config + " annotation must be auto, legacy, enabled or disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			yaml := "apiVersion: doris.selectdb.com/v1\nkind: DorisCluster\nmetadata:\n  name: demo\n  namespace: test\n"
			if tc.manifest != "" {
				yaml += "  annotations: {" + tc.manifest + "}\n"
			}
			m, err := decodeManifest(strings.NewReader(yaml + "spec:\n  feSpec: {image: example/fe, replicas: 1}\n"))
			if err != nil {
				t.Fatal(err)
			}
			scheme, err := preflightScheme()
			if err != nil {
				t.Fatal(err)
			}
			live := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "test", Annotations: tc.live, ManagedFields: tc.managed},
				Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Image: "example/fe", Replicas: ptr.To(int32(1))}}}}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
			existing, kept, err := dryRunCluster(ctx, api, m.object)
			if err != nil || !existing {
				t.Fatalf("existing=%v err=%v", existing, err)
			}
			got := map[string]string{}
			for _, key := range policyAnnotations {
				if value, present := m.object.GetAnnotations()[key]; present {
					got[key] = value
				}
			}
			if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(kept, tc.kept) {
				t.Fatalf("policy annotations %v and kept %q, want %v and %q", got, kept, tc.want, tc.kept)
			}
			var results report
			if _, _, err := buildComponents(ctx, &templateClient{Client: api}, m.object); err != nil {
				results.renderFailure("cluster configuration", err)
			}
			if tc.renderError == "" && len(results) != 0 || tc.renderError != "" &&
				(len(results) != 1 || results[0].Status != blocked || results[0].Message != tc.renderError) {
				t.Fatalf("render failure %+v, want %q", results, tc.renderError)
			}
		})
	}
}
