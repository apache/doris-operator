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

package runtimeconfig

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func fakeClient(objects ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = v1.AddToScheme(scheme)
	_ = dv1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// owner keeps the online settings.
func owner() *v1.DorisCluster {
	return &v1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "cluster-uid"},
		Spec: v1.DorisClusterSpec{RuntimeConfigPersistence: &v1.RuntimeConfigPersistenceSpec{Enabled: true}}}
}

func workload(kind string) *appsv1.StatefulSet {
	n := int32(2)
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cluster-" + kind, Namespace: "test", UID: types.UID(kind + "-uid"), Generation: 3, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner(), v1.GroupVersion.WithKind("DorisCluster"))}}, Spec: appsv1.StatefulSetSpec{Replicas: &n, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: kind, Image: "doris:test", Env: []corev1.EnvVar{{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}}, VolumeMounts: []corev1.VolumeMount{{Name: "log", MountPath: "/opt/apache-doris/" + kind + "/log"}, {Name: "config", MountPath: "/etc/doris", ReadOnly: true}}}}, Volumes: []corev1.Volume{{Name: "log", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "existing"}}}, {Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "user-config"}}}}}}}}}
}

func TestPrepareComponentsAndKeepTemplates(t *testing.T) {
	for _, kind := range []string{"fe", "be", "compute"} {
		t.Run(kind, func(t *testing.T) {
			obj := owner()
			st := workload(kind)
			before := st.DeepCopy()
			if err := Prepare(context.Background(), fakeClient(), obj, st, nil); err != nil {
				t.Fatal(err)
			}
			pod := st.Spec.Template.Spec
			if len(pod.InitContainers) != 1 || pod.InitContainers[0].Image != "doris:test" {
				t.Fatalf("init=%+v", pod.InitContainers)
			}
			if !reflect.DeepEqual(before.Spec.VolumeClaimTemplates, st.Spec.VolumeClaimTemplates) {
				t.Fatal("PVC templates changed")
			}
			main := pod.Containers[0]
			if main.VolumeMounts[len(main.VolumeMounts)-1].SubPathExpr != storeDir+"/$(POD_NAME)" {
				t.Fatal(main.VolumeMounts)
			}
			if main.VolumeMounts[1].Name != configVolume || main.VolumeMounts[1].ReadOnly {
				t.Fatal("base config not staged")
			}
			for _, v := range pod.Volumes {
				if v.Name == "config" && v.ConfigMap.Name != "user-config" {
					t.Fatal("user ConfigMap changed")
				}
			}
			// Reconcile should produce the same template and selected storage.
			again := before.DeepCopy()
			if err := Prepare(context.Background(), fakeClient(st), obj, again, nil); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(st.Spec, again.Spec) || !reflect.DeepEqual(st.Annotations, again.Annotations) {
				t.Fatal("non-idempotent prepare")
			}
		})
	}
}

func TestStorageSafety(t *testing.T) {
	ctx := context.Background()
	blocked := func(st *appsv1.StatefulSet, config map[string]interface{}, texts ...string) {
		t.Helper()
		err := Prepare(ctx, fakeClient(), owner(), st, config)
		held, ok := condition.From(err)
		if !ok || held.Waiting || held.Reason != condition.ReasonRuntimeConfigPersistenceBlocked {
			t.Fatalf("%s: got error %v, want a blocked component", st.Name, err)
		}
		for _, text := range append(texts, "or set runtimeConfigPersistence.enabled to false") {
			if !strings.Contains(err.Error(), text) {
				t.Errorf("%s: the error %q does not contain %q", st.Name, err, text)
			}
		}
	}
	// Doris can clear the directory of the file cache.
	st := workload("compute")
	st.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath = "/cache"
	blocked(st, map[string]interface{}{"file_cache_path": `[{"path":"/cache"}]`}, "no persistent volume", "the log directory of BE", "file cache")
	st = workload("fe")
	st.Spec.Template.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	blocked(st, nil, "no persistent volume", "the metadata or the log directory of FE")
	blocked(workload("fe"), map[string]interface{}{"custom_config_dir": "/tmp/custom"}, "fe.conf sets custom_config_dir to /tmp/custom", "Remove custom_config_dir")

	// Names and directories that the feature needs.
	st = workload("be")
	st.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: initName}}
	blocked(st, nil, initName, "init container")
	st = workload("be")
	st.Spec.Template.Spec.Volumes = append(st.Spec.Template.Spec.Volumes, corev1.Volume{Name: configVolume})
	blocked(st, nil, configVolume, "volume")
	st = workload("be")
	st.Spec.Template.Spec.Containers[0].VolumeMounts[1].MountPath = RuntimeDir
	blocked(st, nil, RuntimeDir, "volume config")
	st = workload("be")
	st.Spec.Template.Spec.Containers[0].VolumeMounts[1].MountPath = "/opt/apache-doris/be/conf"
	blocked(st, nil, "volume config at /opt/apache-doris/be/conf", "Mount it at /etc/doris")

	// A user-owned durable path is respected.
	for _, dir := range []string{"/opt/apache-doris/fe/log/custom", "${DORIS_HOME}/log/custom"} {
		st = workload("fe")
		if err := Prepare(ctx, fakeClient(), owner(), st, map[string]interface{}{"custom_config_dir": dir}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(workload("fe"), st) {
			t.Fatalf("explicit path %s replaced", dir)
		}
	}
	// VolumeClaimTemplates also represent durable storage before the Pod exists.
	st = workload("fe")
	st.Spec.Template.Spec.Volumes = st.Spec.Template.Spec.Volumes[1:]
	st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "log"}}}
	if err := Prepare(ctx, fakeClient(), owner(), st, nil); err != nil {
		t.Fatal(err)
	}
	if len(st.Spec.Template.Spec.InitContainers) == 0 {
		t.Fatal("claim template not recognized")
	}
}

// The settings stay on the volume that has them, also if a better one is added. If their
// volume is removed, they move to another one.
func TestSettingsFollowTheirVolume(t *testing.T) {
	withMeta := func() *appsv1.StatefulSet {
		st := workload("fe")
		pod := &st.Spec.Template.Spec
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "meta", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "meta"}}})
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "meta", MountPath: "/opt/apache-doris/fe/doris-meta"})
		return st
	}
	withoutLog := func() *appsv1.StatefulSet {
		st := withMeta()
		st.Spec.Template.Spec.Volumes = st.Spec.Template.Spec.Volumes[1:]
		st.Spec.Template.Spec.Containers[0].VolumeMounts = st.Spec.Template.Spec.Containers[0].VolumeMounts[1:]
		return st
	}
	prepare := func(st *appsv1.StatefulSet, live ...client.Object) *appsv1.StatefulSet {
		t.Helper()
		if err := Prepare(context.Background(), fakeClient(live...), owner(), st, nil); err != nil {
			t.Fatal(err)
		}
		return st
	}
	podOf := func(st *appsv1.StatefulSet) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster-fe-0", Namespace: "test"}, Spec: st.Spec.Template.Spec}
	}

	onMeta := prepare(withoutLog())
	if got := storageOf(onMeta).Volume; got != "meta" {
		t.Fatalf("the settings are on volume %q, want meta", got)
	}
	added := prepare(withMeta(), onMeta)
	if got := storageOf(added).Volume; got != "meta" || Moves(onMeta, added) {
		t.Errorf("a new log volume moves the settings to volume %q", got)
	}
	// The running nodes can only save their settings on a volume that they have.
	both := prepare(withMeta(), withoutLog())
	if container, _ := SaveCommand(both, podOf(withoutLog())); container != "fe" {
		t.Errorf("switched on together with a new log volume, the settings are lost: they go to volume %q", storageOf(both).Volume)
	}

	onLog := prepare(withMeta())
	if got := storageOf(onLog).Volume; got != "log" {
		t.Fatalf("the settings are on volume %q, want log", got)
	}
	if container, _ := SaveCommand(onLog, podOf(onLog)); container != "" || Moves(onLog, onLog) {
		t.Error("the Operator saves settings that are in their place")
	}
	removed := prepare(withoutLog(), onLog)
	container, command := SaveCommand(removed, podOf(onLog))
	if container != "fe" || !Moves(onLog, removed) {
		t.Fatalf("the settings do not move: %q %q", container, command)
	}
	want := []string{RuntimeDir, "/opt/apache-doris/fe/doris-meta/.doris-runtime-config/cluster-fe-0", "fe_custom.conf"}
	if got := command[len(command)-3:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("the Operator saves %q, want %q", got, want)
	}
	from, to := filepath.Join(t.TempDir(), "from"), filepath.Join(t.TempDir(), "to")
	save := func() string {
		t.Helper()
		args := append(append([]string{}, command[1:len(command)-3]...), from, to, "fe_custom.conf")
		if output, err := exec.Command(command[0], args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		saved, err := os.ReadFile(filepath.Join(to, "fe_custom.conf"))
		if err != nil {
			t.Fatal(err)
		}
		return string(saved)
	}
	if err := os.MkdirAll(from, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "fe_custom.conf"), []byte("online = 5\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := save(); got != "online = 5\n" {
		t.Errorf("saved %q", got)
	}
	// A node without such settings must not get older ones from the volume.
	if err := os.Remove(filepath.Join(from, "fe_custom.conf")); err != nil {
		t.Fatal(err)
	}
	if got := save(); got != "" {
		t.Errorf("a node without online settings keeps %q", got)
	}
}

// prepareShell returns the store of a Pod and a function that runs the script there.
func prepareShell(t *testing.T, kind string) (store, out string, run func(pod string) (string, error)) {
	t.Helper()
	root := t.TempDir()
	volume, src, home := filepath.Join(root, "store"), filepath.Join(root, "source"), filepath.Join(root, "home")
	out = filepath.Join(root, "out")
	for _, dir := range []string{volume, src, out, filepath.Join(home, "conf")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, kind+".conf"), []byte("port=1234\n"), 0644); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("/runtime-store", volume, "/runtime-source", src, "/runtime-prepared", out).Replace(prepareScript)
	return filepath.Join(volume, storeDir), out, func(pod string) (string, error) {
		cmd := exec.Command("bash", "-ec", script)
		cmd.Env = append(os.Environ(), "POD_NAME="+pod, "RUNTIME_COMPONENT="+kind, "RUNTIME_BASE="+kind+".conf", "RUNTIME_HOME="+home)
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
}

func TestPrepareShellPreservesOverrides(t *testing.T) {
	for _, kind := range []string{"fe", "be"} {
		t.Run(kind, func(t *testing.T) {
			store, out, run := prepareShell(t, kind)
			// A new volume says why Doris has the settings of the configuration file.
			output, err := run("cluster-0")
			if err != nil || !strings.Contains(output, "no settings that were changed online. Doris starts with "+kind+".conf") {
				t.Fatalf("%v: %s", err, output)
			}
			custom := filepath.Join(store, "cluster-0", kind+"_custom.conf")
			if err := os.WriteFile(custom, []byte("dynamic=value\n"), 0644); err != nil {
				t.Fatal(err)
			}
			// A ConfigMap/image restart cannot overwrite runtime modifications.
			if output, err := run("cluster-0"); err != nil || output != "" {
				t.Fatalf("%v: %s", err, output)
			}
			got, _ := os.ReadFile(custom)
			if string(got) != "dynamic=value\n" {
				t.Fatal(string(got))
			}
			got, _ = os.ReadFile(filepath.Join(out, kind+".conf"))
			if string(got) != "port=1234\n\ncustom_config_dir = "+RuntimeDir+"\n" {
				t.Fatal(string(got))
			}
			// Another Pod on a shared volume has its own settings.
			if output, err := run("cluster-1"); err != nil {
				t.Fatalf("scale-out blocked: %v: %s", err, output)
			}
			if got, err = os.ReadFile(filepath.Join(store, "cluster-1", kind+"_custom.conf")); err != nil || len(got) != 0 {
				t.Fatalf("%v: %s", err, got)
			}
		})
	}
}

// BE saves in the same file which disks are broken, and which meta service it belongs to.
// It must check both again when it starts. The user set the other lines.
func TestPrepareShellDropsWhatBackendLearned(t *testing.T) {
	const kept = "# THIS IS AN AUTO GENERATED CONFIG FILE.\n\ncloud_unique_id = 1:a:b\nmy_broken_storage_path = c\n"
	const saved = "broken_storage_path = /disk1;\n" + kept + "  meta_service_endpoint=ms:5000\n"
	for _, test := range []struct{ name, kind, content, want string }{
		{"BE", "be", saved, kept},
		{"nothing else", "be", "broken_storage_path = /disk1;\n", ""},
		{"nothing learned", "be", kept, kept},
		{"FE", "fe", saved, saved},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _, run := prepareShell(t, test.kind)
			if output, err := run("cluster-0"); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			custom := filepath.Join(store, "cluster-0", test.kind+"_custom.conf")
			if err := os.WriteFile(custom, []byte(test.content), 0644); err != nil {
				t.Fatal(err)
			}
			if output, err := run("cluster-0"); err != nil || output != "" {
				t.Fatalf("%v: %s", err, output)
			}
			if got, _ := os.ReadFile(custom); string(got) != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
	// BE starts even if the file cannot be written.
	store, _, run := prepareShell(t, "be")
	custom := filepath.Join(store, "cluster-0", "be_custom.conf")
	if err := os.MkdirAll(custom+".new", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(custom, []byte(saved), 0644); err != nil {
		t.Fatal(err)
	}
	if output, err := run("cluster-0"); err != nil || !strings.Contains(output, "Cannot write to the volume") {
		t.Fatalf("%v: %s", err, output)
	}
	if got, _ := os.ReadFile(custom); string(got) != saved {
		t.Errorf("got %q, want %q", got, saved)
	}
}

func TestShellImageDefaultsAndConfigMapSeed(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	src := filepath.Join(root, "source")
	out := filepath.Join(root, "out")
	home := filepath.Join(root, "home")
	for _, dir := range []string{store, out, filepath.Join(home, "conf")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "conf", "be.conf"), []byte("image_default = true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("/runtime-store", store, "/runtime-source", src, "/runtime-prepared", out).Replace(prepareScript)
	run := func() {
		t.Helper()
		cmd := exec.Command("bash", "-ec", script)
		cmd.Env = append(os.Environ(), "POD_NAME=cluster-0", "RUNTIME_COMPONENT=be", "RUNTIME_BASE=be.conf", "RUNTIME_HOME="+home)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	run()
	base, _ := os.ReadFile(filepath.Join(out, "be.conf"))
	if !strings.Contains(string(base), "image_default = true") {
		t.Fatal("image defaults lost")
	}
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "be_custom.conf"), []byte("seed=initial\n"), 0644); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(store, storeDir, "cluster-0", "be_custom.conf")
	if err := os.Remove(custom); err != nil {
		t.Fatal(err)
	}
	run()
	value, _ := os.ReadFile(custom)
	if string(value) != "seed=initial\n" {
		t.Fatal("ConfigMap seed lost")
	}
	if _, err := os.Stat(filepath.Join(out, "be_custom.conf")); !os.IsNotExist(err) {
		t.Fatal("mutable file exposed through source ConfigMap")
	}
	if err := os.WriteFile(custom, []byte("seed=changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run()
	value, _ = os.ReadFile(custom)
	if string(value) != "seed=changed\n" {
		t.Fatal("runtime override replaced by seed")
	}
}

func TestPrepareInitSecurityContext(t *testing.T) {
	ctx := context.Background()

	t.Run("root privileged and capabilities add stripped to nil when empty", func(t *testing.T) {
		obj := owner()
		st := workload("be")
		st.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
			Privileged:   ptr.To(true),
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}},
		}
		if err := Prepare(ctx, fakeClient(), obj, st, nil); err != nil {
			t.Fatal(err)
		}
		init := st.Spec.Template.Spec.InitContainers[0]
		if init.Name != initName {
			t.Fatalf("unexpected init container %q", init.Name)
		}
		if init.SecurityContext != nil {
			t.Fatalf("expected nil SecurityContext after stripping privileged/add, got %#v", init.SecurityContext)
		}
		// Main container keeps its original SecurityContext intact.
		mainSC := st.Spec.Template.Spec.Containers[0].SecurityContext
		if !ptr.Deref(mainSC.Privileged, false) || len(mainSC.Capabilities.Add) != 1 {
			t.Fatalf("main SecurityContext was mutated: %#v", mainSC)
		}
	})

	t.Run("root with explicit uid/gid strips privilege and preserves identity", func(t *testing.T) {
		obj := owner()
		st := workload("be")
		st.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
			RunAsUser:    ptr.To(int64(0)),
			RunAsGroup:   ptr.To(int64(0)),
			Privileged:   ptr.To(true),
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}},
		}
		if err := Prepare(ctx, fakeClient(), obj, st, nil); err != nil {
			t.Fatal(err)
		}
		want := &corev1.SecurityContext{
			RunAsUser:  ptr.To(int64(0)),
			RunAsGroup: ptr.To(int64(0)),
		}
		if got := st.Spec.Template.Spec.InitContainers[0].SecurityContext; !reflect.DeepEqual(got, want) {
			t.Fatalf("init SecurityContext = %#v, want %#v", got, want)
		}
	})

	t.Run("restricted PSA security context preserved and deep copied", func(t *testing.T) {
		obj := owner()
		st := workload("be")
		restricted := &corev1.SecurityContext{
			RunAsUser:                ptr.To(int64(10001)),
			RunAsGroup:               ptr.To(int64(10001)),
			RunAsNonRoot:             ptr.To(true),
			Privileged:               ptr.To(false),
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			SELinuxOptions:           &corev1.SELinuxOptions{Level: "s0:c123,c456"},
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		}
		want := restricted.DeepCopy()
		st.Spec.Template.Spec.Containers[0].SecurityContext = restricted
		if err := Prepare(ctx, fakeClient(), obj, st, nil); err != nil {
			t.Fatal(err)
		}
		initSC := st.Spec.Template.Spec.InitContainers[0].SecurityContext
		if !reflect.DeepEqual(initSC, want) {
			t.Fatalf("init SecurityContext = %#v, want %#v", initSC, want)
		}
		// Mutating main.SecurityContext afterwards must not mutate init.SecurityContext.
		*restricted.RunAsUser = 0
		*restricted.Privileged = true
		restricted.Capabilities.Drop[0] = "NET_RAW"
		restricted.SeccompProfile.Type = corev1.SeccompProfileTypeUnconfined
		if !reflect.DeepEqual(initSC, want) {
			t.Fatalf("mutating main SecurityContext mutated init SecurityContext: got %#v, want %#v", initSC, want)
		}
	})
}
