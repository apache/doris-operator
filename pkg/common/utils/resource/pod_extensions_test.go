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

package resource

import (
	"reflect"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func trustStoreExtensions() v1.PodExtensions {
	return v1.PodExtensions{
		ExtraVolumes: []v1.ExtraVolume{
			{Name: "ca", Secret: &corev1.SecretVolumeSource{SecretName: "minio-ca"}},
			{Name: "trust", EmptyDir: &corev1.EmptyDirVolumeSource{}},
			{Name: "settings", ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}},
		},
		InitContainers: []corev1.Container{
			{Name: "prepare", Image: DEFAULT_INIT_IMAGE, Command: []string{"prepare"}, VolumeMounts: []corev1.VolumeMount{
				{Name: "ca", MountPath: "/ca", ReadOnly: true}, {Name: "trust", MountPath: "/work"},
			}},
			{Name: "verify", Image: "verify:1", VolumeMounts: []corev1.VolumeMount{{Name: "trust", MountPath: "/check", ReadOnly: true}}},
		},
		ExtraVolumeMounts: []corev1.VolumeMount{{Name: "trust", MountPath: "/opt/trust", ReadOnly: true}},
	}
}

func managedTemplate() *appsv1.StatefulSet {
	st := &appsv1.StatefulSet{}
	st.Spec.Template.Spec = corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: DefaultSystemInitContainerName, Image: DEFAULT_INIT_IMAGE}, {Name: "prepare-runtime-config"}},
		Containers: []corev1.Container{{Name: "be", Image: "doris:be", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
			VolumeMounts: []corev1.VolumeMount{{Name: "auth", MountPath: "/credentials"}}}, {Name: "sidecar"}},
		Volumes: []corev1.Volume{{Name: "auth"}},
	}
	st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{}}
	st.Spec.VolumeClaimTemplates[0].Name = "data"
	return st
}

func TestPodExtensions(t *testing.T) {
	st := managedTemplate()
	original := st.DeepCopy()
	if _, err := WithPodExtensions(st, &v1.PodExtensions{}, "spec.beSpec"); err != nil || !reflect.DeepEqual(st, original) {
		t.Fatalf("empty extensions changed the workload: %v", err)
	}
	ext := trustStoreExtensions()
	before := ext.DeepCopy()
	if _, err := WithPodExtensions(st, &ext, "spec.beSpec"); err != nil {
		t.Fatal(err)
	}
	pod := &st.Spec.Template.Spec
	if len(pod.InitContainers) != 4 || !reflect.DeepEqual(pod.InitContainers[:2], original.Spec.Template.Spec.InitContainers) ||
		pod.InitContainers[2].Name != "prepare" || pod.InitContainers[3].Name != "verify" {
		t.Fatalf("init order: %+v", pod.InitContainers)
	}
	UseNewDefaultInitContainerImage(&st.Spec.Template)
	if pod.InitContainers[0].Image != "doris:be" || pod.InitContainers[2].Image != DEFAULT_INIT_IMAGE {
		t.Fatal("default image substitution affected a user container")
	}
	if len(pod.Volumes) != 4 || pod.Volumes[1].Secret.SecretName != "minio-ca" || pod.Volumes[2].EmptyDir == nil || pod.Volumes[3].ConfigMap.Name != "settings" {
		t.Fatal("missing volume source")
	}
	if !reflect.DeepEqual(pod.Containers[0].VolumeMounts[1:], ext.ExtraVolumeMounts) || len(pod.Containers[1].VolumeMounts) != 0 {
		t.Fatal("main mount isolation")
	}
	for i, c := range pod.InitContainers[2:] {
		if !reflect.DeepEqual(c.VolumeMounts, ext.InitContainers[i].VolumeMounts) {
			t.Fatal("unexpected inherited mount")
		}
		sc := c.SecurityContext
		if sc == nil || ptr.Deref(sc.Privileged, false) || ptr.Deref(sc.AllowPrivilegeEscalation, true) || sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
			t.Fatal("unexpected init permissions")
		}
	}
	pod.InitContainers[2].Command[0] = "changed"
	pod.Volumes[1].Secret.SecretName = "changed"
	pod.Containers[0].VolumeMounts[1].MountPath = "/changed"
	if !reflect.DeepEqual(ext, *before) {
		t.Fatal("rendered pod aliases input fields")
	}
}

func TestPodExtensionConflicts(t *testing.T) {
	for _, tc := range []struct {
		field  string
		change func(*v1.PodExtensions)
	}{
		{"extraVolumes[1].name", func(p *v1.PodExtensions) { p.ExtraVolumes[1].Name = "ca" }},
		{"extraVolumes[0]", func(p *v1.PodExtensions) { p.ExtraVolumes[0].EmptyDir = &corev1.EmptyDirVolumeSource{} }},
		{"extraVolumes[2]", func(p *v1.PodExtensions) { p.ExtraVolumes[2].ConfigMap = nil }},
		{"extraVolumes[2].name", func(p *v1.PodExtensions) { p.ExtraVolumes[2].Name = "data" }},
		{"extraVolumes[2].name", func(p *v1.PodExtensions) { p.ExtraVolumes[2].Name = "auth" }},
		{"extraVolumeMounts[0]", func(p *v1.PodExtensions) { p.ExtraVolumeMounts[0].MountPath = "/credentials/key" }},
		{"extraVolumeMounts[0]", func(p *v1.PodExtensions) { p.ExtraVolumeMounts[0].MountPath = "/etc" }},
		{"extraVolumeMounts[0]", func(p *v1.PodExtensions) { p.ExtraVolumeMounts[0].MountPath = "/opt/apache-doris/fe/conf" }},
		{"extraVolumeMounts[0]", func(p *v1.PodExtensions) { p.ExtraVolumeMounts[0].Name = "auth" }},
		{"extraVolumeMounts[0]", func(p *v1.PodExtensions) { p.ExtraVolumeMounts[0].SubPath = "../secret" }},
		{"initContainers[0].name", func(p *v1.PodExtensions) { p.InitContainers[0].Name = "be" }},
		{"initContainers[0].name", func(p *v1.PodExtensions) { p.InitContainers[0].Name = "prepare-runtime-config" }},
		{"initContainers[1].name", func(p *v1.PodExtensions) { p.InitContainers[1].Name = "prepare" }},
		{"initContainers[0].image", func(p *v1.PodExtensions) { p.InitContainers[0].Image = "" }},
		{"initContainers[0].volumeMounts", func(p *v1.PodExtensions) { p.InitContainers[0].VolumeMounts[0].Name = "auth" }},
		{"initContainers[0].volumeMounts", func(p *v1.PodExtensions) { p.InitContainers[0].VolumeMounts[0].MountPath = "/work" }},
		{"initContainers[1].securityContext", func(p *v1.PodExtensions) {
			p.InitContainers[1].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}
		}},
		{"initContainers[1].securityContext", func(p *v1.PodExtensions) {
			p.InitContainers[1].SecurityContext = &corev1.SecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(0))}
		}},
		{"initContainers[1]", func(p *v1.PodExtensions) {
			p.InitContainers[1].RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
		}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ext := trustStoreExtensions()
			tc.change(&ext)
			st := managedTemplate()
			before := st.DeepCopy()
			_, err := WithPodExtensions(st, &ext, "spec.beSpec")
			if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(err.Error(), "spec.beSpec."+tc.field) {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(st, before) {
				t.Fatal("invalid extensions partially applied")
			}
		})
	}
}
