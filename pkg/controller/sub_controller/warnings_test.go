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
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
)

func TestCheckSystemInitialization(t *testing.T) {
	owner := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test"}}
	statefulSet := func(uid *int64, custom bool) *appv1.StatefulSet {
		st := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-be", Namespace: "test"}}
		pod := &st.Spec.Template.Spec
		pod.SecurityContext = &corev1.PodSecurityContext{RunAsUser: uid}
		pod.InitContainers = []corev1.Container{{Name: resource.DefaultSystemInitContainerName,
			SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), Privileged: ptr.To(true)}}}
		if custom {
			pod.InitContainers = append(pod.InitContainers, corev1.Container{Name: resource.SystemInitContainerName,
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}})
		}
		return st
	}
	for _, tc := range []struct {
		name    string
		st      *appv1.StatefulSet
		backend bool
		want    string
	}{
		{name: "non-root backend", st: statefulSet(ptr.To(int64(10001)), true), backend: true,
			want: "Warning SystemInitializationNonRoot doris-be runs its systemInitialization init container as non-root UID 10001, so commands that need root, such as sysctl, fail or are ignored. Use systemInitMode for vm.max_map_count and swap, and prepare other node settings in advance."},
		{name: "non-root FE", st: statefulSet(ptr.To(int64(10001)), true),
			want: "Warning SystemInitializationNonRoot doris-be runs its systemInitialization init container as non-root UID 10001, so commands that need root, such as sysctl, fail or are ignored. Prepare the node settings in advance instead."},
		{name: "root", st: statefulSet(ptr.To(int64(0)), true), backend: true},
		{name: "image identity", st: statefulSet(nil, true), backend: true},
		{name: "only the default init", st: statefulSet(ptr.To(int64(10001)), false), backend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(2)
			CheckSystemInitialization(recorder, owner, tc.st, tc.backend)
			close(recorder.Events)
			var events []string
			for event := range recorder.Events {
				events = append(events, event)
			}
			if tc.want == "" && len(events) != 0 || tc.want != "" && (len(events) != 1 || events[0] != tc.want) {
				t.Fatalf("got events %q, want %q", events, tc.want)
			}
		})
	}
	// Some controller tests run without a recorder.
	CheckSystemInitialization(nil, owner, statefulSet(ptr.To(int64(10001)), true), true)
}

func TestCheckCNNodeRole(t *testing.T) {
	dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test"}}
	for _, tc := range []struct {
		name   string
		config map[string]interface{}
		warn   bool
	}{
		{name: "no ConfigMap", config: map[string]interface{}{}, warn: true},
		{name: "mixed", config: map[string]interface{}{"be_node_role": "mix"}, warn: true},
		{name: "computation", config: map[string]interface{}{"be_node_role": "computation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(2)
			CheckCNNodeRole(recorder, dcr, tc.config)
			close(recorder.Events)
			var events []string
			for event := range recorder.Events {
				events = append(events, event)
			}
			want := "Warning CNNodeRoleNotComputation the be.conf of doris-cn does not set be_node_role = computation, so its Pods register as mixed nodes that can store tablets, by default on an emptyDir, and replacing or scaling in a CN Pod, for example with an HPA, can remove data replicas. Set be_node_role = computation in the be.conf of the CN ConfigMap (spec.cnSpec.configMapInfo); for a running CN, first check with SHOW BACKENDS that its TabletNum is 0, because FE stops using the replicas on a computation node."
			if !tc.warn && len(events) != 0 || tc.warn && (len(events) != 1 || events[0] != want) {
				t.Fatalf("got events %q", events)
			}
		})
	}
	CheckCNNodeRole(nil, dcr, nil)
}
