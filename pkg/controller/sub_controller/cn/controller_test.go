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
package cn

import (
	"context"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newCnController(t *testing.T, objects ...client.Object) *Controller {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add appsv1 to scheme failed, err=%s", err.Error())
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme failed, err=%s", err.Error())
	}
	if err := autoscalingv2.AddToScheme(scheme); err != nil {
		t.Fatalf("add autoscalingv2 to scheme failed, err=%s", err.Error())
	}
	return New(fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), record.NewFakeRecorder(10))
}

// Sync only calls ClearResources when CnSpec is nil, so a cluster whose cnSpec was removed while
// status.cnStatus is still set must not dereference the spec.
func Test_ClearResources(t *testing.T) {
	cc := newCnController(t)
	cluster := &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: v1.DorisClusterSpec{
			CnSpec: nil,
		},
		Status: v1.DorisClusterStatus{
			CnStatus: &v1.CnStatus{
				ComponentStatus: v1.ComponentStatus{
					ComponentCondition: v1.ComponentCondition{
						Phase: v1.Reconciling,
					},
				},
			},
		},
	}

	cleared, err := cc.ClearResources(context.Background(), cluster)
	if err != nil {
		t.Errorf("Test_ClearResources clear resources failed, err=%s", err.Error())
	}
	if !cleared {
		t.Error("Test_ClearResources expected resources to be cleared")
	}
}

// A cluster that never had cn has neither a spec nor a status for it.
func Test_ClearResources_NoCnStatus(t *testing.T) {
	cc := newCnController(t)
	cluster := &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-no-cn",
			Namespace: "default",
		},
	}

	cleared, err := cc.ClearResources(context.Background(), cluster)
	if err != nil {
		t.Errorf("Test_ClearResources_NoCnStatus failed, err=%s", err.Error())
	}
	if !cleared {
		t.Error("Test_ClearResources_NoCnStatus expected resources to be cleared")
	}
}

func configRestartCluster(replicas int32) (*v1.DorisCluster, *corev1.ConfigMap, *corev1.Endpoints) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cn-config", Namespace: "default"},
		Data:       map[string]string{"be.conf": "file_cache_path = old\n"},
	}
	cluster := &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1.DorisClusterSpec{
			EnableRestartWhenConfigChange: true,
			FeSpec:                        &v1.FeSpec{},
			CnSpec: &v1.CnSpec{
				BaseSpec: v1.BaseSpec{
					Replicas:                 &replicas,
					Image:                    "apache/doris:be-test",
					ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))},
					ConfigMapInfo:            v1.ConfigMapInfo{ConfigMapName: "cn-config"},
				},
			},
		},
	}
	feEndpoints := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GenerateExternalServiceName(cluster, v1.Component_FE), Namespace: "default"},
		Subsets:    []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "127.0.0.1"}}}},
	}
	return cluster, cm, feEndpoints
}

// With enableRestartWhenConfigChange, a be.conf change in the cn configmap must stamp a restart on the
// cn pod template, and the next pass must keep it rather than roll the pods a second time.
func Test_Sync_RestartWhenConfigChange(t *testing.T) {
	cluster, cm, feEndpoints := configRestartCluster(1)
	cc := newCnController(t, cm, feEndpoints)
	ctx := context.Background()
	stName := v1.GenerateComponentStatefulSetName(cluster, v1.Component_CN)
	digest := func() string {
		var st appv1.StatefulSet
		if err := cc.K8sclient.Get(ctx, types.NamespacedName{Namespace: "default", Name: stName}, &st); err != nil {
			t.Fatalf("get cn statefulset failed, err=%s", err.Error())
		}
		if st.Spec.Template.Annotations[v1.CNRestartAt] != "" {
			t.Fatal("config change wrote a manual restart timestamp")
		}
		return st.Spec.Template.Annotations[sub_controller.CoreConfigHashAnnotation]
	}
	// the reconciler reads the cr fresh each pass and only writes status back, so drop in-memory spec edits.
	stored := cluster.DeepCopy()
	reconcile := func() {
		cluster = stored.DeepCopy()
		cluster.Status = stored.Status
		defer func() { stored.Status = *cluster.Status.DeepCopy() }()
		if err := cc.Sync(ctx, cluster, nil); err != nil {
			t.Fatalf("cn sync failed, err=%s", err.Error())
		}
		if err := cc.UpdateComponentStatus(cluster); err != nil {
			t.Fatalf("cn update status failed, err=%s", err.Error())
		}
		// no pods exist under the fake client, so mark cn available as a running cluster would be.
		cluster.Status.CnStatus.ComponentCondition.Phase = v1.Available
	}

	reconcile()
	if cluster.Status.CnStatus.CoreConfigMapHashValue == "" {
		t.Fatal("cn status should record the core configmap hash")
	}
	initial := digest()
	if initial != cluster.Status.CnStatus.CoreConfigMapHashValue {
		t.Fatal("first template did not record its configuration")
	}
	var live appv1.StatefulSet
	if err := cc.K8sclient.Get(ctx, types.NamespacedName{Namespace: "default", Name: stName}, &live); err != nil {
		t.Fatal(err)
	}
	live.Status = appv1.StatefulSetStatus{CurrentRevision: "r1", UpdateRevision: "r1", ReadyReplicas: 1, UpdatedReplicas: 1}
	if err := cc.K8sclient.Status().Update(ctx, &live); err != nil {
		t.Fatal(err)
	}

	cm.Data["be.conf"] = "file_cache_path = new\n"
	if err := cc.K8sclient.Update(ctx, cm); err != nil {
		t.Fatalf("update cn configmap failed, err=%s", err.Error())
	}
	cluster = stored.DeepCopy()
	if err := cc.Sync(ctx, cluster, nil); err != nil {
		t.Fatalf("cn sync failed, err=%s", err.Error())
	}
	stored.Status = *cluster.Status.DeepCopy()
	if cluster.Status.CnStatus.ComponentCondition.Phase != v1.Restarting {
		t.Errorf("cn phase should be restarting, got %s", cluster.Status.CnStatus.ComponentCondition.Phase)
	}
	first := digest()
	if first == "" || first == initial {
		t.Fatal("changed configuration did not reach the CN template")
	}
	reconcile()
	if got := digest(); got != first {
		t.Fatalf("digest changed on a retry: %q != %q", got, first)
	}
}

// The restart for a changed be.conf waits while it would stop a CN that works although another one
// does not. The other changes go on.
func Test_Sync_RestartWaitsForABrokenPod(t *testing.T) {
	cluster, cm, feEndpoints := configRestartCluster(2)
	cc := newCnController(t, cm, feEndpoints)
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: v1.GenerateComponentStatefulSetName(cluster, v1.Component_CN)}
	sync := func() (appv1.StatefulSet, error) {
		t.Helper()
		err := cc.Sync(ctx, cluster, nil)
		var st appv1.StatefulSet
		if get := cc.K8sclient.Get(ctx, key, &st); get != nil {
			t.Fatalf("%v, sync: %v", get, err)
		}
		return st, err
	}
	st, err := sync()
	if err != nil {
		t.Fatal(err)
	}
	initial := st.Spec.Template.Annotations[sub_controller.CoreConfigHashAnnotation]
	st.UID = "statefulset"
	if err := cc.K8sclient.Update(ctx, &st); err != nil {
		t.Fatal(err)
	}
	pods := make([]*corev1.Pod, 2)
	for i, ready := range []corev1.ConditionStatus{corev1.ConditionFalse, corev1.ConditionTrue} {
		pods[i] = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", key.Name, i), Namespace: "default", Labels: st.Spec.Selector.MatchLabels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&st, appv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}}
		if err := cc.K8sclient.Create(ctx, pods[i]); err != nil {
			t.Fatal(err)
		}
	}

	cm.Data["be.conf"] = "file_cache_path = new\n"
	if err := cc.K8sclient.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.CnSpec.Replicas = ptr.To(int32(3))
	st, err = sync()
	if !sub_controller.IsChangeHeld(err) || !strings.Contains(err.Error(), pods[0].Name+" is not Ready") {
		t.Fatalf("got the error %v", err)
	}
	if got := st.Spec.Template.Annotations[sub_controller.CoreConfigHashAnnotation]; got != initial || *st.Spec.Replicas != 3 {
		t.Fatalf("the restart began, or there is no new Pod: %d replicas", *st.Spec.Replicas)
	}

	pods[0].Status.Conditions[0].Status = corev1.ConditionTrue
	if err := cc.K8sclient.Status().Update(ctx, pods[0]); err != nil {
		t.Fatal(err)
	}
	st, err = sync()
	if got := st.Spec.Template.Annotations[sub_controller.CoreConfigHashAnnotation]; err != nil || got == initial {
		t.Fatalf("the restart did not begin: %v", err)
	}
}

// enableWorkloadGroup on CN follows the BE rule: the resolved identity
// selects a privileged root container or the CPU helper for non-root CN.
func Test_RenderStatefulSet_WorkloadGroupFollowsIdentity(t *testing.T) {
	for _, uid := range []int64{0, 10001} {
		replicas := int32(1)
		cluster := &v1.DorisCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster"},
			Spec: v1.DorisClusterSpec{CnSpec: &v1.CnSpec{
				EnableWorkloadGroup: true,
				BaseSpec: v1.BaseSpec{
					Replicas:                 &replicas,
					Image:                    "apache/doris:be-test",
					ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(uid), RunAsGroup: ptr.To(uid)},
				},
			}},
		}
		st, err := newCnController(t).RenderStatefulSet(context.Background(), cluster, map[string]interface{}{})
		if err != nil {
			t.Fatalf("uid %d: %v", uid, err)
		}
		pod := st.Spec.Template.Spec
		var main corev1.Container
		for _, c := range pod.Containers {
			if c.Name == "cn" {
				main = c
			}
		}
		env := ""
		for _, e := range main.Env {
			if e.Name == "ENABLE_WORKLOAD_GROUP" {
				env = e.Value
			}
		}
		helper := false
		for _, c := range pod.InitContainers {
			helper = helper || c.Name == "doris-cgroup-helper"
		}
		privileged := main.SecurityContext != nil && ptr.Deref(main.SecurityContext.Privileged, false)
		root, wantEnv := uid == 0, "false"
		if root {
			wantEnv = "true"
		}
		if privileged != root || helper == root || env != wantEnv {
			t.Fatalf("uid %d: privileged=%v helper=%v ENABLE_WORKLOAD_GROUP=%q", uid, privileged, helper, env)
		}
	}
}

// A CN registers as a computation node only when its be.conf says so. The
// Operator warns about the mixed role instead of changing it.
func Test_Sync_WarnsWhenCNIsNotAComputationNode(t *testing.T) {
	for conf, warn := range map[string]bool{"": true, "be_port = 9060\n": true, "be_node_role = computation\n": false} {
		cluster := &v1.DorisCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{}, CnSpec: &v1.CnSpec{BaseSpec: v1.BaseSpec{
				Replicas:                 ptr.To(int32(1)),
				Image:                    "apache/doris:be-test",
				ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))},
			}}},
		}
		feEndpoints := &corev1.Endpoints{
			ObjectMeta: metav1.ObjectMeta{Name: v1.GenerateExternalServiceName(cluster, v1.Component_FE), Namespace: "default"},
			Subsets:    []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "127.0.0.1"}}}},
		}
		objects := []client.Object{feEndpoints}
		if conf != "" {
			cluster.Spec.CnSpec.ConfigMapInfo = v1.ConfigMapInfo{ConfigMapName: "cn-config"}
			objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cn-config", Namespace: "default"},
				Data: map[string]string{"be.conf": conf}})
		}
		cc := newCnController(t, objects...)
		recorder := record.NewFakeRecorder(100)
		cc.K8srecorder = recorder
		if err := cc.Sync(context.Background(), cluster, nil); err != nil {
			t.Fatal(err)
		}
		close(recorder.Events)
		var warned bool
		for event := range recorder.Events {
			warned = warned || strings.HasPrefix(event, "Warning CNNodeRoleNotComputation the be.conf of test-cn does not set be_node_role = computation")
		}
		if warned != warn {
			t.Fatalf("be.conf %q: warned=%v", conf, warned)
		}
	}
}

func TestCNDefaultInitImage(t *testing.T) {
	const image = "registry.example/doris:be"
	for _, tc := range []struct {
		name, override, want string
		mode                 *string
		skip                 bool
	}{
		{name: "offline", want: image},
		{name: "operator", mode: ptr.To("Operator"), want: image},
		{name: "mirror", override: "registry.example/tool:1", want: "registry.example/tool:1"},
		{name: "explicit alpine", override: "selectdb/alpine:latest", want: "selectdb/alpine:latest"},
		{name: "prepared", mode: ptr.To("NodePrepared")},
		{name: "skipped", skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &v1.CnSpec{SystemInitMode: tc.mode, SkipDefaultSystemInit: tc.skip,
				BaseSpec: v1.BaseSpec{Image: image, ImagePullPolicy: corev1.PullNever, Replicas: ptr.To(int32(3)),
					ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}}}
			if tc.override != "" {
				spec.SystemInitialization = &v1.SystemInitialization{InitImage: tc.override, Command: []string{"true"}}
			}
			cluster := &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster"},
				Spec: v1.DorisClusterSpec{CnSpec: spec}}
			st, err := newCnController(t).RenderStatefulSet(context.Background(), cluster, nil)
			if err != nil {
				t.Fatal(err)
			}
			inits := st.Spec.Template.Spec.InitContainers
			if tc.want == "" {
				if len(inits) != 0 {
					t.Fatalf("unexpected init containers: %v", inits)
				}
				return
			}
			if len(inits) == 0 || inits[0].Name != "default-init" || inits[0].Image != tc.want {
				t.Fatalf("expected default-init to use %s, got %v", tc.want, inits)
			}
			if tc.override == "" {
				if len(inits) != 1 || inits[0].ImagePullPolicy != corev1.PullNever {
					t.Fatal("default-init must follow the CN pull policy")
				}
			} else if len(inits) != 2 || inits[1].Name != "init" || inits[1].Image != tc.override || inits[0].ImagePullPolicy != corev1.PullIfNotPresent {
				t.Fatal("changed the explicit initialization image or its pull policy")
			}
		})
	}
}
