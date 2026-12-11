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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestVerifyOnlyPreviewUsesFinalTemplateWithoutChangingTheCluster(t *testing.T) {
	ctx := context.Background()
	manifest, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  name: demo
  namespace: test
  uid: fixture-owner
  annotations:
    doris.apache.org/runtime-config-policy: legacy
spec:
  feSpec:
    image: example/fe
    securityContext: {runAsUser: 0, runAsGroup: 0}
  beSpec:
    image: example/be:nonroot
    replicas: 1
    enableWorkloadGroup: true
    systemInitMode: NodePrepared
    securityContext: {runAsUser: 10001, runAsGroup: 10001, runAsNonRoot: true}
    volumePermissionMigration:
      mode: VerifyOnly
      source: {uid: 0, gid: 0}
      target: {uid: 10001, gid: 10001}
    persistentVolumes:
    - name: data
      mountPath: /opt/apache-doris/be/storage
      persistentVolumeClaimSpec:
        accessModes: [ReadWriteOnce]
`))
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	var old v1.DorisCluster
	raw, _ := json.Marshal(manifest.object)
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	// The previous root BE keeps the same enableWorkloadGroup value.
	old.Spec.BeSpec.Image = "example/be:root"
	old.Spec.BeSpec.SystemInitMode = nil
	old.Spec.BeSpec.VolumePermissionMigration = nil
	old.Spec.BeSpec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	old.Annotations[runtimeconfig.PolicyAnnotation] = runtimeconfig.Legacy
	builder := fake.NewClientBuilder().WithScheme(scheme).Build()
	previous, err := be.New(builder, nil).RenderStatefulSet(ctx, &old, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hasHelper(previous.Spec.Template.Spec) || !ptr.Deref(previous.Spec.Template.Spec.Containers[0].SecurityContext.Privileged, false) {
		t.Fatal("root Workload Group did not use the privileged main container")
	}
	previous.UID = "old-sts"
	previous.Status.UpdateRevision = "old"
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: resource.BuildPVCName(previous.Name, "0", "data"), Namespace: previous.Namespace, UID: "actual-pvc",
	}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: previous.Name + "-0", Namespace: previous.Namespace, UID: "old-pod",
		Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: "old"},
		OwnerReferences: []metav1.OwnerReference{{UID: previous.UID, Controller: ptr.To(true)}},
	}, Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{Name: "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}},
	}}}}
	writeFailed := func() error {
		t.Error("template preview wrote to the cluster")
		return errors.New("unexpected cluster write")
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, claim, pod).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return writeFailed()
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return writeFailed()
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return writeFailed()
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return writeFailed()
		},
	}).Build()
	preview := &templateClient{Client: api}
	components, _, err := buildComponents(ctx, preview, manifest.object)
	if err != nil {
		t.Fatal(err)
	}
	be := components[1]
	if be.renderErr != nil {
		t.Fatal(be.renderErr)
	}
	if nodeInit(be.admissionPod().Spec) != nil || !hasHelper(be.template.Spec) ||
		ptr.Deref(be.template.Spec.Containers[0].SecurityContext.Privileged, false) ||
		be.source == nil || be.source.UID != 0 || be.target == nil || be.target.UID != 10001 ||
		len(be.progress) != 1 || be.progress[0].UID != claim.UID || be.progress[0].Repair {
		t.Fatalf("incorrect final template or migration evidence: %+v", be)
	}
	if len(preview.migrations) != 1 {
		t.Fatal("the normal controller migration plan was not evaluated")
	}
	var results report
	results.addTemplate(be)
	var output bytes.Buffer
	if err := results.write(&output, "json", false); err != nil ||
		!strings.Contains(output.String(), `"volumePermissionMigration":"VerifyOnly"`) ||
		!strings.Contains(output.String(), `"uid":"actual-pvc"`) ||
		!strings.Contains(output.String(), `"name":"doris-cgroup-helper"`) {
		t.Fatalf("missing structured evidence: %s (%v)", output.String(), err)
	}
}

func TestPreviewLeavesImageOnlyIdentityPendingWithoutProbe(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: private.example/fe}
`))
	if err != nil {
		t.Fatal(err)
	}
	components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
	if err != nil {
		t.Fatal(err)
	}
	if len(components) != 1 || !errors.Is(components[0].renderErr, errIdentityEvidence) {
		t.Fatalf("expected missing image evidence: %+v", components)
	}
	var results report
	results.renderFailure("image", components[0].renderErr)
	if results[0].Status != pending {
		t.Fatalf("unresolved identity should remain pending: %v", results)
	}
}

// Preparation dry-runs the Pods of a new migration revision. The preview
// leaves that check to the report, which checks the complete representative
// Pod, and still writes nothing to the cluster.
func TestPreviewLeavesTheMigrationAdmissionCheckToTheReport(t *testing.T) {
	ctx := context.Background()
	api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Error("template preview wrote to the cluster")
			return errors.New("unexpected cluster write")
		},
	}).Build()
	preview := &templateClient{Client: api}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "doris-migration-check-", Namespace: "test"}}
	if err := preview.Create(ctx, pod, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if err := preview.Create(ctx, pod); err == nil {
		t.Fatal("the preview accepted a Pod write")
	}
}
