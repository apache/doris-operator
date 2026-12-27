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

package preflight

import (
	"bytes"
	"context"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Preflight repeats what the Operator reports for an existing cluster, so
// that a user sees a blocked component before applying another change.
func TestPreflightRepeatsClusterConditions(t *testing.T) {
	ctx := context.Background()
	manifest, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe, replicas: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	live := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "test"},
		Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Image: "example/fe", Replicas: ptr.To(int32(1))}}},
		Status: v1.DorisClusterStatus{Conditions: []metav1.Condition{
			{Type: "Reconciled", Status: metav1.ConditionFalse, Reason: "VolumePermissionMigrationBlocked",
				Message: "spec.beSpec: PVC permission migration for demo-be: finish the existing PVC migration first"},
			{Type: "VolumePermissionMigration", Status: metav1.ConditionTrue, Reason: "PodWaiting",
				Message: "spec.beSpec: 1 of 3 PVCs verified; Pod demo-be-1 init container migrate-volume-permissions is waiting (ImagePullBackOff)"},
		}}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).WithStatusSubresource(live).Build()
	existing, _, err := dryRunCluster(ctx, api, manifest.object)
	if err != nil || !existing {
		t.Fatalf("existing=%v err=%v", existing, err)
	}
	var results report
	results.addClusterConditions(manifest.object)
	var output bytes.Buffer
	if err := results.write(&output, "text", false); err != nil {
		t.Fatal(err)
	}
	want := "[ADVICE] cluster status: the Operator reports Reconciled=False (VolumePermissionMigrationBlocked): spec.beSpec: PVC permission migration for demo-be: finish the existing PVC migration first\n" +
		"[ADVICE] cluster status: the Operator reports VolumePermissionMigration=True (PodWaiting): spec.beSpec: 1 of 3 PVCs verified; Pod demo-be-1 init container migrate-volume-permissions is waiting (ImagePullBackOff)\n"
	if output.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", output.String(), want)
	}

	for reason, reported := range map[string]int{"Idle": 0, "Verified": 0, "PodWaiting": 1} {
		manifest.object.Object["status"] = map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Reconciled", "status": "True", "reason": "Reconciled"},
			map[string]interface{}{"type": "VolumePermissionMigration", "status": "False", "reason": reason},
		}}
		var got report
		if got.addClusterConditions(manifest.object); len(got) != reported {
			t.Fatalf("no migration, %s: %+v", reason, got)
		}
	}
}
