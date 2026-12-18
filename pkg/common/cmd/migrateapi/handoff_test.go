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

package migrateapi

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	migration "github.com/apache/doris-operator/pkg/common/apimigration"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	qty "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestHandoff(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	crd, err := os.ReadFile("../../../../config/crd/bases/doris.apache.org_dorisclusters.yaml")
	check(err)
	check(os.WriteFile(filepath.Join(dir, "current.yaml"), crd, 0600))
	env := &envtest.Environment{UseExistingCluster: ptr.To(false), CRDDirectoryPaths: []string{dir}}
	cfg, err := env.Start()
	check(err)
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	meta, err := metadata.NewForConfig(cfg)
	check(err)
	check(migration.CheckReady(ctx, meta, ""))
	legacyFile := filepath.Join(dir, "legacy.yaml")
	check(os.WriteFile(legacyFile, bytes.ReplaceAll(crd, []byte(migration.Current.Group), []byte(migration.Legacy.Group)), 0600))
	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{legacyFile}})
	check(err)
	admin, err := env.AddUser(envtest.User{Name: "migration-test", Groups: []string{"system:masters"}}, nil)
	check(err)
	kube, err := admin.KubeConfig()
	check(err)
	kubeFile := filepath.Join(dir, "kubeconfig")
	check(os.WriteFile(kubeFile, kube, 0600))
	api, err := dynamic.NewForConfig(cfg)
	check(err)
	k, err := kubernetes.NewForConfig(cfg)
	check(err)
	const ns = "default"
	oldAPI := api.Resource(migration.Legacy).Namespace(ns)
	newAPI := api.Resource(migration.Current).Namespace(ns)
	in := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"authSecret": "secret-reference",
		"feSpec":     map[string]any{"image": "local/fe:1", "replicas": int64(1)},
	}}}
	in.SetName("test")
	in.SetKind("DorisCluster")
	in.SetAPIVersion(migration.Legacy.GroupVersion().String())
	in.SetAnnotations(map[string]string{"test": "keep", "kubectl.kubernetes.io/last-applied-configuration": "discard"})
	old, err := oldAPI.Create(ctx, in, metav1.CreateOptions{})
	check(err)
	old.Object["status"] = map[string]any{"feStatus": map[string]any{
		"accessService": "test-fe",
		"componentCondition": map[string]any{
			"phase": "available", "lastTransitionTime": "2026-01-01T00:00:00Z", "reason": "Healthy", "message": "Ready",
		},
	}}
	old, err = oldAPI.UpdateStatus(ctx, old, metav1.UpdateOptions{})
	check(err)
	if migration.CheckReady(ctx, meta, "") == nil {
		t.Fatal("missed legacy object")
	}
	check(migration.CheckReady(ctx, meta, "unrelated"))
	depAPI := k.AppsV1().Deployments(ns)
	template := func(name string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "local/fe:1"}}},
		}
	}
	selectPods := func(name string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}
	}
	dep, err := depAPI.Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "doris-operator"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1)), Selector: selectPods("operator"), Template: template("operator")},
	}, metav1.CreateOptions{})
	check(err)
	owner := metav1.OwnerReference{Name: "test", Kind: "DorisCluster", APIVersion: old.GetAPIVersion(), UID: old.GetUID()}
	stsAPI := k.AppsV1().StatefulSets(ns)
	st, err := stsAPI.Create(ctx, &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-fe", OwnerReferences: []metav1.OwnerReference{owner}},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), ServiceName: "test-fe", Selector: selectPods("test"), Template: template("test")},
	}, metav1.CreateOptions{})
	check(err)
	st.Status = appsv1.StatefulSetStatus{ReadyReplicas: 1, Replicas: 1, ObservedGeneration: st.Generation}
	st, err = stsAPI.UpdateStatus(ctx, st, metav1.UpdateOptions{})
	check(err)
	pods := k.CoreV1().Pods(ns)
	pod, err := pods.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-fe-0", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec:       st.Spec.Template.Spec}, metav1.CreateOptions{})
	check(err)
	claims := k.CoreV1().PersistentVolumeClaims(ns)
	pvc, err := claims.Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "data-test-fe-0",
			Annotations: map[string]string{resource.PVCCreatedForCluster: string(old.GetUID())},
			Finalizers:  []string{resource.PVCFinalizerLegacy},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeName:  "preserve",
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: qty.MustParse("1Gi")}},
		},
	}, metav1.CreateOptions{})
	check(err)
	services := k.CoreV1().Services(ns)
	svc, err := services.Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test-fe", OwnerReferences: []metav1.OwnerReference{owner}},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9030}}},
	}, metav1.CreateOptions{})
	check(err)
	path := filepath.Join(dir, "plan.json")
	run := func(action string) error {
		t.Helper()
		cmd := NewCommand()
		cmd.SilenceErrors = true
		args := []string{action, "--plan", path, "--kubeconfig", kubeFile}
		if action == "plan" {
			args = append(args, "--operator-namespace", ns, "--namespace", ns, "--name", "test")
		}
		cmd.SetArgs(args)
		return cmd.ExecuteContext(ctx)
	}
	if err := run("plan"); err == nil || !strings.Contains(err.Error(), "stop the original") {
		t.Fatalf("live operator: %v", err)
	}
	dep.Spec.Replicas = ptr.To(int32(0))
	_, err = depAPI.Update(ctx, dep, metav1.UpdateOptions{})
	check(err)
	check(run("plan"))
	if _, err := newAPI.Get(ctx, "test", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("plan persisted the target: %v", err)
	}
	raw, err := os.ReadFile(path)
	check(err)
	if bytes.Contains(raw, []byte("secret-reference")) {
		t.Fatal("saved CR contents")
	}
	svc.Labels = map[string]string{"changed": "yes"}
	svc, err = services.Update(ctx, svc, metav1.UpdateOptions{})
	check(err)
	if err := run("apply"); err == nil || !strings.Contains(err.Error(), "changed since plan") {
		t.Fatalf("stale plan: %v", err)
	}
	path = filepath.Join(dir, "fresh.json")
	check(run("plan"))

	// Crash after a successful PVC patch but before journaling its return
	// value. A retry must recognize the new owner and finish the handoff.
	raw, err = os.ReadFile(path)
	check(err)
	var partial plan
	check(json.Unmarshal(raw, &partial))
	session := session{api: api, meta: meta, plan: &partial, path: path}
	_, err = session.destination(ctx, old, "apply")
	check(err)
	objects, err := session.inspect(ctx, true)
	check(err)
	partial.InFlight = &patchIntent{UID: objects[0].UID, ToNew: true}
	check(session.save(false))
	_, err = session.move(ctx, objects[0], true)
	check(err)
	if migration.CheckReady(ctx, meta, "") == nil || run("verify") == nil {
		t.Fatal("accepted a half-migrated cluster")
	}
	check(run("apply"))
	check(run("apply"))
	check(run("verify"))
	check(migration.CheckReady(ctx, meta, ""))
	next, err := newAPI.Get(ctx, "test", metav1.GetOptions{})
	check(err)
	if next.GetUID() == old.GetUID() ||
		!reflect.DeepEqual(next.Object["status"], old.Object["status"]) ||
		next.GetAnnotations()["test"] != "keep" || next.GetAnnotations()["kubectl.kubernetes.io/last-applied-configuration"] != "" {
		t.Fatal("incorrect target metadata or status")
	}
	if err := run("plan"); err == nil {
		t.Fatal("accepted existing target")
	}
	checkObjects := func(parent *unstructured.Unstructured) {
		t.Helper()
		current, err := stsAPI.Get(ctx, st.Name, metav1.GetOptions{})
		check(err)
		if current.UID != st.UID ||
			!reflect.DeepEqual(current.Spec, st.Spec) ||
			current.OwnerReferences[0].UID != parent.GetUID() || current.OwnerReferences[0].APIVersion != parent.GetAPIVersion() {
			t.Fatal("StatefulSet changed or has wrong owner")
		}
		service, err := services.Get(ctx, svc.Name, metav1.GetOptions{})
		check(err)
		if service.UID != svc.UID || service.Spec.ClusterIP != svc.Spec.ClusterIP || service.OwnerReferences[0].UID != parent.GetUID() {
			t.Fatal("service changed or has wrong owner")
		}
		got, err := claims.Get(ctx, pvc.Name, metav1.GetOptions{})
		check(err)
		if got.UID != pvc.UID ||
			got.Spec.VolumeName != "preserve" ||
			!reflect.DeepEqual(got.Finalizers, pvc.Finalizers) || got.Annotations[resource.PVCCreatedForCluster] != string(parent.GetUID()) {
			t.Fatal("PVC was replaced or lost its binding, finalizers or marker")
		}
		p, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		check(err)
		if p.ResourceVersion != pod.ResourceVersion {
			t.Fatal("modified indirectly owned pod")
		}
	}
	checkObjects(next)
	check(run("rollback"))
	check(run("verify"))
	checkObjects(old)
	if migration.CheckReady(ctx, meta, "") == nil {
		t.Fatal("started with a reverted cluster")
	}
	check(run("apply"))
	checkObjects(next)
	raw, err = os.ReadFile(path)
	check(err)
	var saved plan
	check(json.Unmarshal(raw, &saved))
	if saved.TargetUID != next.GetUID() {
		t.Fatal("did not journal the new UID")
	}
}

func TestRejectForeignController(t *testing.T) {
	p := plan{SourceUID: "old", Name: "test"}
	_, err := p.identify(managed[0], metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{
		{Name: "test", Kind: "DorisCluster", APIVersion: migration.Legacy.GroupVersion().String(), UID: "old"},
		{Name: "other", Kind: "Other", UID: "foreign", Controller: ptr.To(true)},
	}})
	if err == nil {
		t.Fatal("accepted foreign controller")
	}
}
