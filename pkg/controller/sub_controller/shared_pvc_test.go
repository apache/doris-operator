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
	"context"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSharedPVCConsumers(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	recorder := record.NewFakeRecorder(5)
	d := SubDefaultController{K8sclient: c, K8srecorder: recorder}
	cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}, Spec: v1.DorisClusterSpec{BeSpec: &v1.BeSpec{}, SharedPersistentVolumeClaims: []v1.SharedPersistentVolumeClaim{
		{PersistentVolumeClaimName: "jars", MountPath: "${DORIS_HOME}/jdbc_drivers/", ReadOnly: true, SupportComponents: []v1.ComponentType{v1.Component_BE}},
	}}}
	if err := d.CheckSharedPVCs(ctx, cluster, v1.Component_FE, nil); err != nil {
		t.Fatal(err)
	}
	check := func(reason string, wait bool) {
		t.Helper()
		err := d.CheckSharedPVCs(ctx, cluster, v1.Component_BE, map[string]interface{}{"storage_root_path": "/data1;/data2"})
		if reason == "" && err == nil {
			return
		}
		if held, ok := condition.From(err); !ok || held.Reason != reason || held.Waiting != wait {
			t.Fatalf("want %q waiting=%v, got %v", reason, wait, err)
		}
	}
	check(string(CheckSharePVC), true)
	pvc := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "jars", Namespace: "ns"}, Spec: core.PersistentVolumeClaimSpec{AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce}}}
	if err := c.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	check(condition.ReasonInvalidConfiguration, false)
	pvc.Spec.AccessModes = []core.PersistentVolumeAccessMode{core.ReadWriteMany}
	if err := c.Update(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	check("", false)
	claims := cluster.Spec.SharedPersistentVolumeClaims
	vols, mounts, paths := resource.BuildSharedVolumesAndVolumeMounts(claims, v1.Component_BE)
	if len(mounts) != 1 || !mounts[0].ReadOnly || !vols[0].PersistentVolumeClaim.ReadOnly || paths[0] != "/opt/apache-doris/be/jdbc_drivers" {
		t.Fatalf("unexpected mounts %+v", mounts)
	}
	claims[0].MountPath = "$DORIS_HOME/jdbc_drivers"
	claims[0].ReadOnly = false
	_, mounts, _ = resource.BuildSharedVolumesAndVolumeMounts(claims, v1.Component_BE)
	if mounts[0].ReadOnly || mounts[0].MountPath != paths[0] {
		t.Fatalf("legacy mount changed: %+v", mounts)
	}
	for _, p := range []string{"relative", "/", "/data2/sub", "$DORIS_HOME", "$DORIS_HOME/conf", "/data1"} {
		claims[0].MountPath = p
		check(condition.ReasonInvalidConfiguration, false)
	}
	// Legacy shared paths remain attached to the same external claim.
	live := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "a-be", Namespace: "ns"}}
	live.Spec.Template = resource.NewPodTemplateSpec(cluster, nil, v1.Component_BE)
	live.Spec.Template.Spec.Containers = []core.Container{resource.NewBaseMainContainer(cluster, nil, v1.Component_BE)}
	if err := c.Create(ctx, live); err != nil {
		t.Fatal(err)
	}
	check("", false)
	if len(recorder.Events) == 0 {
		t.Fatal("missing overlap warning")
	}
	claims[0].MountPath = "/data10"
	check("", false)
	cluster.Spec.SharedPersistentVolumeClaims = append(claims, claims[0])
	check(condition.ReasonInvalidConfiguration, false)
}
