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

package computegroups

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func configTestController(t *testing.T, objects ...client.Object) (*DisaggregatedComputeGroupsController, *record.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), appv1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	recorder := record.NewFakeRecorder(20)
	return &DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
		K8sclient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), K8srecorder: recorder}}, recorder
}

func configTestCluster(spec dv1.CommonSpec) (*dv1.DorisDisaggregatedCluster, *dv1.ComputeGroup) {
	spec.Image, spec.Replicas = "apache/doris:be-4.1.6", ptr.To(int32(3))
	spec.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	spec.ConfigMaps = []dv1.ConfigMap{{Name: "be-conf", MountPath: "/etc/doris"}}
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default"}}
	ddc.Spec.FeSpec.ConfigMaps = []dv1.ConfigMap{{Name: "fe-conf", MountPath: "/etc/doris"}}
	ddc.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "cg1", CommonSpec: spec}}
	return ddc, &ddc.Spec.ComputeGroups[0]
}

func configTestFile(name, key, content string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string]string{key: content}}
}

// 26.0.1 chose the volumes for the default directories if it could not read
// be.conf. A StatefulSet cannot change its claims, whose names follow the
// directories, so these volumes stay.
func TestRenderStatefulSetWithUnreadConfig(t *testing.T) {
	const cache = `file_cache_path = [{"path":"/mnt/cache","total_size":1073741824}]` + "\n"
	const self = "LD_LIBRARY_PATH = ${LD_LIBRARY_PATH}:/lib\n"
	claim := corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}
	follows := dv1.PersistentVolume{PersistentVolumeClaimSpec: claim}
	placed := dv1.PersistentVolume{MountPaths: []string{"/mnt/cache"}, PersistentVolumeClaimSpec: claim}
	written := func(live *appv1.StatefulSet) { resource.RecordTemplate(live, live, live) }
	old := func(live *appv1.StatefulSet) {
		for i := range live.Spec.VolumeClaimTemplates {
			live.Spec.VolumeClaimTemplates[i].Spec.StorageClassName = ptr.To("old")
		}
	}
	kept := func(live *appv1.StatefulSet) {
		resource.MarkDefaultVolumes(live, true)
		resource.RecordTemplate(live, live, live)
	}
	for name, tc := range map[string]struct {
		spec dv1.CommonSpec
		conf string
		edit func(*appv1.StatefulSet)
		// keeps tells that the volumes stay, and reminds that the cache is not on them.
		keeps, reminds bool
	}{
		"volumes follow be.conf":           {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: cache + self, keeps: true, reminds: true},
		"cache on a volume":                {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{placed, follows}}, conf: cache + self, keeps: true},
		"the class changed as well":        {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: cache + self, edit: old, keeps: true, reminds: true},
		"the line is removed later":        {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: cache, edit: kept, keeps: true, reminds: true},
		"cache moved to the volume":        {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: self, edit: kept},
		"cache changed by the user":        {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: cache, edit: written},
		"names do not follow the cache":    {spec: dv1.CommonSpec{PersistentVolume: &follows}, conf: cache + self},
		"no volume":                        {conf: cache + self},
		"the directories were not changed": {spec: dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{follows}}, conf: self},
	} {
		t.Run(name, func(t *testing.T) {
			ddc, cg := configTestCluster(tc.spec)
			empty, _ := configTestController(t)
			live, err := empty.newStatefulset(ddc, cg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.edit != nil {
				tc.edit(live)
			}
			dcgs, recorder := configTestController(t, live, configTestFile("be-conf", resource.BE_RESOLVEKEY, tc.conf))
			config, err := dcgs.GetConfigValuesFromConfigMaps("default", resource.BE_RESOLVEKEY, cg.ConfigMaps)
			if err != nil {
				t.Fatal(err)
			}
			st, err := dcgs.RenderStatefulSet(context.Background(), ddc, cg, config)
			if err != nil {
				t.Fatal(err)
			}
			if keeps := st.Annotations[resource.DefaultVolumesAnnotation] != ""; keeps != tc.keeps {
				t.Errorf("keeps the volumes of the earlier release: %t, want %t", keeps, tc.keeps)
			}
			if tc.keeps && !slices.EqualFunc(st.Spec.VolumeClaimTemplates, live.Spec.VolumeClaimTemplates, func(a, b corev1.PersistentVolumeClaim) bool { return a.Name == b.Name }) {
				t.Errorf("Kubernetes cannot change the claims %+v to %+v", live.Spec.VolumeClaimTemplates, st.Spec.VolumeClaimTemplates)
			}
			reminded := false
			for len(recorder.Events) != 0 {
				event := <-recorder.Events
				reminded = reminded || strings.HasPrefix(event, "Warning VolumesNotMoved d-cg1 keeps its volumes") && strings.Contains(event, "The file cache in /mnt/cache is not on a volume")
			}
			if reminded != tc.reminds {
				t.Errorf("names the cache that is not on a volume: %t, want %t", reminded, tc.reminds)
			}
		})
	}
}

// The compute nodes register at this port of FE.
func TestRenderStatefulSetReadsFEQueryPort(t *testing.T) {
	for content, port := range map[string]string{
		"query_port = 9130\nLD_LIBRARY_PATH = ${LD_LIBRARY_PATH}:/lib\n": "9130",
		"query_port = 9130\nunused = ${broken\n":                         "9130",
		"query_port = ${broken\n":                                        "",
	} {
		dcgs, _ := configTestController(t, configTestFile("fe-conf", resource.FE_RESOLVEKEY, content))
		ddc, cg := configTestCluster(dv1.CommonSpec{})
		st, err := dcgs.RenderStatefulSet(context.Background(), ddc, cg, nil)
		if port == "" {
			if blocked, ok := condition.From(err); !ok || blocked.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(err.Error(), `fe.conf in ConfigMap "fe-conf": the Operator needs query_port`) {
				t.Errorf("the Operator guessed the query port: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(st.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: resource.ENV_FE_PORT, Value: port}) {
			t.Errorf("%q: the compute nodes do not use port %s: %+v", content, port, st.Spec.Template.Spec.Containers[0].Env)
		}
	}
}
