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

package controller

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Exercise schema pruning, Kubernetes defaults and removal on an existing FE.
func TestPodExtensionsRoundTrip(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(cfg, client.Options{Scheme: conditionScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ext := dorisv1.PodExtensions{
		ExtraVolumes: []dorisv1.ExtraVolume{{Name: "ca", Secret: &corev1.SecretVolumeSource{SecretName: "minio-ca"}}, {Name: "trust", EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		InitContainers: []corev1.Container{{Name: "import-ca", Image: "jdk:17", Command: []string{"keytool"}, VolumeMounts: []corev1.VolumeMount{
			{Name: "ca", MountPath: "/input", ReadOnly: true}, {Name: "trust", MountPath: "/output"},
		}}},
		ExtraVolumeMounts: []corev1.VolumeMount{{Name: "trust", MountPath: "/opt/trust", ReadOnly: true}},
	}
	dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "integrated", Namespace: "default"}}
	dcr.Spec.FeSpec = &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Image: "doris:fe", Replicas: ptr.To(int32(1)), PodExtensions: *ext.DeepCopy()}}
	if err := api.Create(ctx, dcr); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dcr.Spec.FeSpec.PodExtensions, ext) {
		t.Fatal("DorisCluster dropped extensions")
	}
	ddc := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "disaggregated", Namespace: "default"},
	}
	ddc.Spec.FeSpec = dv1.FeSpec{ElectionNumber: ptr.To(int32(1)), CommonSpec: dv1.CommonSpec{
		Image: "doris:fe", Replicas: ptr.To(int32(1)), PodExtensions: *ext.DeepCopy(),
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001))},
	}}
	ddc.Spec.MetaService.Image = "doris:ms"
	if err := api.Create(ctx, ddc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ddc.Spec.FeSpec.PodExtensions, ext) {
		t.Fatal("DorisDisaggregatedCluster dropped extensions")
	}
	fe := &disaggregated_fe.DisaggregatedFEController{}
	fe.K8sclient = api
	fe.K8srecorder = record.NewFakeRecorder(30)
	apply := func() *appsv1.StatefulSet {
		t.Helper()
		// The manager cache supplies the GVK used by the owner reference.
		cluster := ddc.DeepCopy()
		cluster.SetGroupVersionKind(dv1.GroupVersion.WithKind("DorisDisaggregatedCluster"))
		st, err := fe.RenderStatefulSet(ctx, cluster, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := k8s.ApplyStatefulSet(ctx, api, st, func(a, b *appsv1.StatefulSet) bool {
			return resource.StatefulsetDeepEqualWithKey(a, b, dv1.DisaggregatedSpecHashValueAnnotation, false)
		}); err != nil {
			t.Fatal(err)
		}
		live := &appsv1.StatefulSet{}
		if err := api.Get(ctx, client.ObjectKeyFromObject(st), live); err != nil {
			t.Fatal(err)
		}
		return live
	}
	created := apply()
	if inits := created.Spec.Template.Spec.InitContainers; len(inits) == 0 || inits[len(inits)-1].Name != "import-ca" {
		t.Fatal("init missing from FE")
	}
	if created.ResourceVersion != apply().ResourceVersion {
		t.Fatal("unchanged template was patched")
	}
	ddc.Spec.FeSpec.ExtraVolumes[0].Secret.SecretName = "minio-ca-v2"
	if err := api.Update(ctx, ddc); err != nil {
		t.Fatal(err)
	}
	rotated := apply()
	if rotated.ResourceVersion == created.ResourceVersion || rotated.ResourceVersion != apply().ResourceVersion {
		t.Fatal("changing a Secret reference must update the template exactly once")
	}
	ddc.Spec.FeSpec.PodExtensions = dorisv1.PodExtensions{}
	if err := api.Update(ctx, ddc); err != nil {
		t.Fatal(err)
	}
	current := apply().Spec.Template.Spec
	for _, c := range current.InitContainers {
		if c.Name == "import-ca" {
			t.Fatal("init was retained after removal")
		}
	}
	for _, v := range current.Volumes {
		if v.Name == "ca" || v.Name == "trust" {
			t.Fatal("volume retained after removal")
		}
	}
}

func TestPodExtensionAdmission(t *testing.T) {
	ctx := context.Background()
	mounts := []corev1.VolumeMount{{Name: "unknown", MountPath: "/opt/trust"}}
	dcr := &dorisv1.DorisCluster{}
	dcr.Spec.CnSpec = &dorisv1.CnSpec{}
	dcr.Spec.CnSpec.ExtraVolumeMounts = mounts
	ddc := &dv1.DorisDisaggregatedCluster{}
	ddc.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "batch"}}
	ddc.Spec.ComputeGroups[0].ExtraVolumeMounts = mounts
	check := func(err error, field string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), field+".extraVolumeMounts[0].name") {
			t.Fatalf("expected mount error for %s, got %v", field, err)
		}
	}
	_, err := dcr.ValidateCreate(ctx, dcr)
	check(err, "spec.cnSpec")
	_, err = dcr.ValidateUpdate(ctx, &dorisv1.DorisCluster{}, dcr)
	check(err, "spec.cnSpec")
	_, err = ddc.ValidateCreate(ctx, ddc)
	check(err, "spec.computeGroups[0]")
	_, err = ddc.ValidateUpdate(ctx, &dv1.DorisDisaggregatedCluster{}, ddc)
	check(err, "spec.computeGroups[0]")
}
