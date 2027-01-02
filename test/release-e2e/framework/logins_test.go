//go:build release_e2e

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

package framework

import (
	"encoding/base64"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestPasswordHashIsTheOneOfDoris(t *testing.T) {
	// From doc/operation/initial_password.md.
	if hash := PasswordHash("123456"); hash != "*6BB4837EB74329105EE4568DDA7DC67ED2CA2AD9" {
		t.Errorf("hash %s", hash)
	}
}

func TestMentionsLooksIntoSecrets(t *testing.T) {
	list := `{"items": [
		{"kind": "Pod", "metadata": {"namespace": "a", "name": "clean"}, "spec": {"env": "nothing"}},
		{"kind": "ConfigMap", "metadata": {"namespace": "a", "name": "open"}, "data": {"fe.conf": "x = word"}},
		{"kind": "Secret", "metadata": {"namespace": "a", "name": "encoded"}, "data": {"k": "` + base64.StdEncoding.EncodeToString([]byte("a word here")) + `"}},
		{"kind": "Secret", "metadata": {"namespace": "a", "name": "empty"}}]}`
	found, err := mentions([]byte(list), []string{"other", "word"})
	if want := []string{"ConfigMap a/open", "Secret a/encoded"}; err != nil || !reflect.DeepEqual(found, want) {
		t.Errorf("found %v, %v, want %v", found, err, want)
	}
}

func TestAccountsNamesThePodOfEachStatement(t *testing.T) {
	log := "|Client=10.0.0.1:4711\n|User=root\n|Client=10.0.0.2:1\n|User=second\n|Client=10.0.0.2:2\n|User=second\n|Client=10.0.0.9:1\n|User=first\n|Client=10.0.0.2:3\n|User=first\n"
	found := accounts(log, map[string]string{"10.0.0.1": "load", "10.0.0.2": "be-0"})
	if want := map[string][]string{"load": {"root"}, "be-0": {"second", "first"}}; !reflect.DeepEqual(found, want) {
		t.Errorf("found %v, want %v", found, want)
	}
}

func TestUnchangedIgnoresNewAndDeletedPods(t *testing.T) {
	before := map[string]string{"stays": "1", "changes": "1", "leaves": "1"}
	now := map[string]string{"stays": "1", "changes": "2", "comes": "1"}
	if found := unchanged(before, now); !reflect.DeepEqual(found, []string{"stays"}) {
		t.Errorf("found %v", found)
	}
}

func TestMountedIgnoresTheOrder(t *testing.T) {
	user, password := map[string]any{"id": "username", "version": "1"}, map[string]any{"id": "password", "version": "2"}
	one, other := mounted(map[string]any{"objects": []any{user, password}}), mounted(map[string]any{"objects": []any{password, user}})
	if one != "password=2 username=1" || other != one {
		t.Errorf("%q and %q", one, other)
	}
}

func TestReadersListsInitContainersFirst(t *testing.T) {
	mount := []corev1.VolumeMount{{Name: "login"}}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Volumes: []corev1.Volume{
			{Name: "login", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{VolumeAttributes: map[string]string{"secretProviderClass": "a"}}}},
			{Name: "data"},
		},
		InitContainers: []corev1.Container{{Name: "init", VolumeMounts: mount}},
		Containers:     []corev1.Container{{Name: "fe", VolumeMounts: mount}, {Name: "sidecar", VolumeMounts: []corev1.VolumeMount{{Name: "data"}}}},
	}}
	if found := Readers(pod, "a"); !reflect.DeepEqual(found, []string{"init", "fe"}) {
		t.Errorf("found %v", found)
	}
	if found := Readers(pod, "b"); len(found) != 0 {
		t.Errorf("found %v", found)
	}
}
