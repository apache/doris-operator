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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// 26.0.1 mounted the volumes at the default directories if it could not read
// fe.conf. The metadata in a changed meta_dir is then inside the containers.
func TestRenderStatefulSetWithUnreadConfig(t *testing.T) {
	const metaDir, standard = "meta_dir = /data/meta\n", "/opt/apache-doris/fe/doris-meta"
	const self = "LD_LIBRARY_PATH = ${LD_LIBRARY_PATH}:/lib\n"
	claim := corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}
	one := dv1.CommonSpec{PersistentVolume: &dv1.PersistentVolume{PersistentVolumeClaimSpec: claim}}
	placed := dv1.CommonSpec{PersistentVolumes: []dv1.PersistentVolume{{MountPaths: []string{"/data/meta"}, PersistentVolumeClaimSpec: claim}}}
	written := func(live *appv1.StatefulSet) { resource.RecordTemplate(live, live, live) }
	for name, tc := range map[string]struct {
		spec   dv1.CommonSpec
		conf   string
		edit   func(*appv1.StatefulSet)
		held   bool
		mounts string
		keeps  bool
	}{
		"metadata inside the containers":  {spec: one, conf: metaDir + self, held: true},
		"only the line is removed":        {spec: one, conf: metaDir, held: true},
		"metadata moved":                  {spec: one, conf: self, mounts: standard},
		"metadata on a volume":            {spec: placed, conf: metaDir + self, mounts: "/data/meta", keeps: true},
		"no volume":                       {conf: metaDir + self, mounts: "/data/meta"},
		"meta_dir changed by the user":    {spec: one, conf: metaDir + self, edit: written, mounts: "/data/meta"},
		"meta_dir was the default before": {spec: placed, conf: metaDir + self, edit: written, mounts: "/data/meta"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			if err := errors.Join(corev1.AddToScheme(scheme), appv1.AddToScheme(scheme)); err != nil {
				t.Fatal(err)
			}
			ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default"}}
			ddc.Spec.FeSpec.CommonSpec = tc.spec
			ddc.Spec.FeSpec.Image, ddc.Spec.FeSpec.Replicas = "apache/doris:fe-4.1.6", ptr.To(int32(3))
			ddc.Spec.FeSpec.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
			ddc.Spec.FeSpec.ConfigMaps = []dv1.ConfigMap{{Name: "fe-conf", MountPath: "/etc/doris"}}
			live := (&DisaggregatedFEController{DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
				K8sclient: fake.NewClientBuilder().WithScheme(scheme).Build()}}).NewStatefulset(ddc, nil)
			if tc.edit != nil {
				tc.edit(live)
			}
			conf := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-conf", Namespace: "default"}, Data: map[string]string{"fe.conf": tc.conf}}
			dfc := &DisaggregatedFEController{DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
				K8sclient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(conf, live).Build(), K8srecorder: record.NewFakeRecorder(20)}}
			config, err := dfc.GetConfigValuesFromConfigMaps("default", resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
			if err != nil {
				t.Fatal(err)
			}
			st, err := dfc.RenderStatefulSet(ctx, ddc, config)
			if tc.held {
				blocked, ok := condition.From(err)
				if !ok || blocked.Reason != "StorageMigrationRequired" {
					t.Fatalf("the Operator replaces an FE whose metadata is inside the containers: %v", err)
				}
				for _, want := range []string{"/data/meta", `fe.conf in ConfigMap "fe-conf"`, "Then set meta_dir to " + standard} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the message lacks %q: %v", want, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(st.Spec.Template.Spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == tc.mounts }) {
				t.Errorf("nothing is mounted at %s: %+v", tc.mounts, st.Spec.Template.Spec.Containers[0].VolumeMounts)
			}
			if keeps := st.Annotations[resource.DefaultVolumesAnnotation] != ""; keeps != tc.keeps {
				t.Errorf("keeps the volumes of the earlier release: %t, want %t", keeps, tc.keeps)
			}
			if tc.keeps && !resource.ClaimTemplatesMatchExceptStorage(st.Spec.VolumeClaimTemplates, live.Spec.VolumeClaimTemplates) {
				t.Errorf("Kubernetes cannot change the claims %+v to %+v", live.Spec.VolumeClaimTemplates, st.Spec.VolumeClaimTemplates)
			}
		})
	}
}

// FE connects to the Meta Service at this port.
func TestRenderStatefulSetReadsMetaServicePort(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), appv1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]string{
		"brpc_listen_port = 5100\nunused = ${broken\n": "d-ms.default:5100",
		"brpc_listen_port = ${broken\n":                "",
	} {
		conf := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ms-conf", Namespace: "default"}, Data: map[string]string{resource.MS_RESOLVEKEY: content}}
		dfc := &DisaggregatedFEController{DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
			K8sclient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(conf).Build(), K8srecorder: record.NewFakeRecorder(20)}}
		ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default"}}
		ddc.Spec.FeSpec.Image = "apache/doris:fe-4.1.6"
		ddc.Spec.FeSpec.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
		ddc.Spec.MetaService.ConfigMaps = []dv1.ConfigMap{{Name: "ms-conf"}}
		st, err := dfc.RenderStatefulSet(context.Background(), ddc, nil)
		if want == "" {
			if blocked, ok := condition.From(err); !ok || blocked.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(err.Error(), "needs brpc_listen_port") {
				t.Errorf("the Operator guessed the port of the Meta Service: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(st.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "MS_ENDPOINT", Value: want}) {
			t.Errorf("FE does not connect to %s: %+v", want, st.Spec.Template.Spec.Containers[0].Env)
		}
	}
}
