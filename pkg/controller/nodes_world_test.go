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
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	prepareStep   = "prepare-runtime-config"
	storageRecord = "doris.apache.org/runtime-config-storage"
	metaService   = "meta_service_endpoint"
	// imageConf is the fe.conf in the image.
	imageConf = `JAVA_OPTS_FOR_JDK_17="-Xmx8192m -Xms8192m -Dkey=value"` + "\n"
	rootHash  = "*6BB4837EB74329105EE4568DDA7DC67ED2CA2AD9"
)

// nodesWorld is a frontendWorld with one FE that also runs two BEs, and the meta
// service of a disaggregated cluster. A Pod runs the scripts of the Operator that
// prepare its configuration, and reads its settings like Doris.
type nodesWorld struct {
	*frontendWorld
	// root has a directory for each volume and each container.
	root  string
	nodes map[string]*node
	// unreachable is a Pod that runs no command.
	unreachable string
	// starting is a Pod of the meta service that is not ready.
	starting string
}

// node is the running container of a Pod.
type node struct {
	pod  *corev1.Pod
	kind string
	// starts counts the Pods with the name.
	starts int
	// settings are the ones that Doris has in memory.
	settings map[string]string
}

func eachNodesWorld(t *testing.T, test func(*testing.T, *nodesWorld)) {
	for name, cluster := range map[string]client.Object{"integrated": &dorisv1.DorisCluster{}, "disaggregated": &dv1.DorisDisaggregatedCluster{}} {
		t.Run(name, func(t *testing.T) { test(t, newNodesWorld(t, cluster)) })
	}
}

func newNodesWorld(t *testing.T, cluster client.Object) *nodesWorld {
	t.Helper()
	w := &nodesWorld{frontendWorld: newFrontendWorld(t, cluster, 1, 1), root: t.TempDir(), nodes: map[string]*node{}}
	run := sc.ExecInPod
	sc.ExecInPod = w.exec
	t.Cleanup(func() { sc.ExecInPod = run })
	for name, data := range map[string]map[string]string{"be-conf": {"be.conf": ""}, "ms-conf": {"doris_cloud.conf": "brpc_listen_port = 5000\n"}} {
		w.must(w.api.Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"}, Data: data}))
	}
	w.must(w.api.Create(context.Background(), &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: w.service(), Namespace: "test"},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: podIP(0)}}}}}))
	w.change(func() {
		root := ptr.To(int64(0))
		claim := corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("10Gi")}}}
		switch c := w.cluster.(type) {
		case *dorisv1.DorisCluster:
			be := &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Image: "apache/doris:be-4.1.6", Replicas: ptr.To(int32(2))}}
			be.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: "be-conf", ResolveKey: "be.conf"}
			be.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: root, RunAsGroup: root}
			be.PersistentVolumes = []dorisv1.PersistentVolume{{Name: "be-storage", MountPath: "/opt/apache-doris/be/storage", PersistentVolumeClaimSpec: claim}}
			c.Spec.BeSpec = be
		case *dv1.DorisDisaggregatedCluster:
			spec := func(image, conf, dir string) dv1.CommonSpec {
				return dv1.CommonSpec{Image: image, Replicas: ptr.To(int32(2)), ConfigMaps: []dv1.ConfigMap{{Name: conf, MountPath: "/etc/doris"}},
					SecurityContext:   &corev1.PodSecurityContext{RunAsUser: root, RunAsGroup: root},
					PersistentVolumes: []dv1.PersistentVolume{{MountPaths: []string{dir}, PersistentVolumeClaimSpec: claim}}}
			}
			c.Spec.MetaService = dv1.MetaService{CommonSpec: spec("apache/doris:ms-4.1.6", "ms-conf", "/opt/apache-doris/ms/log"), FDB: dv1.FDB{Address: "fdb:4500"}}
			c.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "cg1", CommonSpec: spec("apache/doris:be-4.1.6", "be-conf", "/opt/apache-doris/be/log")}}
			w.reconciler.(*DisaggregatedClusterReconciler).Scs["ms"] = &metaservice.DisaggregatedMSController{
				DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{K8sclient: w.api, APIReader: w.api, K8srecorder: w.recorder}}
		}
	})
	w.finish()
	w.expectReconciled()
	w.expectStarts(1)
	return w
}

// workloads returns the StatefulSets of the nodes that can keep online settings.
func (w *nodesWorld) workloads() []string {
	if _, ok := w.cluster.(*dorisv1.DorisCluster); ok {
		return []string{"d-fe", "d-be"}
	}
	return []string{"d-fe", "d-cg1"}
}

func (w *nodesWorld) backend() string { return w.workloads()[1] }

// finish runs the Operator and Kubernetes until every node has its last template.
func (w *nodesWorld) finish() {
	w.t.Helper()
	for range 8 {
		w.reconcile()
	}
}

func (w *nodesWorld) reconcile() {
	w.t.Helper()
	w.operate()
	w.settle()
}

func (w *nodesWorld) settle() {
	w.t.Helper()
	w.frontendWorld.settle()
	for _, name := range []string{"d-ms", "d-be", "d-cg1"} {
		w.roll(name)
	}
	var pods corev1.PodList
	w.must(w.api.List(context.Background(), &pods, client.InNamespace("test")))
	for i := range pods.Items {
		if n := w.nodes[pods.Items[i].Name]; n == nil || n.pod.UID != pods.Items[i].UID {
			w.boot(&pods.Items[i])
		}
	}
	// FE tells the compute nodes where the meta service is. They note it.
	for _, name := range slices.Sorted(maps.Keys(w.nodes)) {
		if endpoint := w.endpoint(); strings.HasPrefix(name, "d-cg1-") && endpoint != "" && w.nodes[name].settings[metaService] == "" {
			w.set(name, metaService, endpoint)
		}
	}
}

// roll does the work of the StatefulSet controller. It replaces one Pod at a time.
func (w *nodesWorld) roll(name string) {
	w.t.Helper()
	ctx := context.Background()
	var st appsv1.StatefulSet
	if err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &st); apierrors.IsNotFound(err) {
		return
	} else if w.must(err); st.UID == "" {
		st.UID = types.UID(name)
		w.must(w.api.Update(ctx, &st))
	}
	hash := fnv.New32a()
	fmt.Fprint(hash, st.Spec.Template.String())
	revision, updated, replaced := fmt.Sprintf("r%x", hash.Sum32()), int32(0), false
	for n := *st.Spec.Replicas - 1; n >= 0; n-- {
		pod := corev1.Pod{}
		err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: fmt.Sprintf("%s-%d", name, n)}, &pod)
		if w.must(client.IgnoreNotFound(err)); err == nil && pod.Labels[appsv1.ControllerRevisionHashLabelKey] != revision && !replaced {
			w.must(w.api.Delete(ctx, &pod))
			err, replaced = apierrors.NewNotFound(corev1.Resource("pods"), pod.Name), true
		}
		if err != nil {
			w.create(&st, fmt.Sprintf("%s-%d", name, n), revision)
			updated++
		} else if pod.Labels[appsv1.ControllerRevisionHashLabelKey] == revision {
			updated++
		}
	}
	st.Status = appsv1.StatefulSetStatus{ObservedGeneration: st.Generation, Replicas: *st.Spec.Replicas, ReadyReplicas: *st.Spec.Replicas,
		AvailableReplicas: *st.Spec.Replicas, CurrentReplicas: *st.Spec.Replicas, UpdatedReplicas: updated, CurrentRevision: revision, UpdateRevision: revision}
	w.must(w.api.Status().Update(ctx, &st))
}

func (w *nodesWorld) create(st *appsv1.StatefulSet, name, revision string) {
	w.t.Helper()
	ctx := context.Background()
	w.created++
	labels := maps.Clone(st.Spec.Template.Labels)
	labels[appsv1.ControllerRevisionHashLabelKey] = revision
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(fmt.Sprintf("%s-%d", name, w.created)), Labels: labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: *st.Spec.Template.Spec.DeepCopy()}
	for _, claim := range st.Spec.VolumeClaimTemplates {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: *claim.ObjectMeta.DeepCopy(), Spec: claim.Spec}
		pvc.Name, pvc.Namespace, pvc.UID = claim.Name+"-"+name, "test", types.UID(fmt.Sprintf("%s-%s-%d", claim.Name, name, w.created))
		if err := w.api.Create(ctx, pvc); !apierrors.IsAlreadyExists(err) {
			w.must(err)
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}})
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	for _, c := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: c.Name, Ready: true, Started: ptr.To(true), Image: c.Image,
			ImageID: "docker.io/doris@sha256:" + strings.Repeat("a", 64), State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
	}
	w.must(w.api.Create(ctx, pod))
}

// kindOf returns the directory of a component in the image, and its configuration file.
func kindOf(container string) (kind, file string) {
	switch container {
	case "fe":
		return "fe", "fe.conf"
	case "be", "compute":
		return "be", "be.conf"
	}
	return "ms", "doris_cloud.conf"
}

// at returns the directory in which a path of a container really is.
func (w *nodesWorld) at(pod *corev1.Pod, c *corev1.Container, name string) string {
	w.t.Helper()
	var mount corev1.VolumeMount
	for _, m := range c.VolumeMounts {
		if (name == m.MountPath || strings.HasPrefix(name, m.MountPath+"/")) && len(m.MountPath) > len(mount.MountPath) {
			mount = m
		}
	}
	if mount.Name == "" {
		return filepath.Join(w.root, string(pod.UID), "container-"+c.Name, name)
	}
	dir := filepath.Join(w.root, string(pod.UID), mount.Name)
	// The claims of a StatefulSet come last, and replace a volume with the same name.
	for _, v := range slices.Backward(pod.Spec.Volumes) {
		if v.Name == mount.Name && v.PersistentVolumeClaim != nil {
			var claim corev1.PersistentVolumeClaim
			w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: v.PersistentVolumeClaim.ClaimName}, &claim))
			dir = filepath.Join(w.root, string(claim.UID))
			break
		}
	}
	return filepath.Join(dir, strings.ReplaceAll(mount.SubPath+mount.SubPathExpr, "$(POD_NAME)", pod.Name), strings.TrimPrefix(name, mount.MountPath))
}

func (w *nodesWorld) write(file, content string) {
	w.t.Helper()
	w.must(os.MkdirAll(filepath.Dir(file), 0o755))
	w.must(os.WriteFile(file, []byte(content), 0o644))
}

func settingsOf(file string) map[string]string {
	settings := map[string]string{}
	content, _ := os.ReadFile(file)
	for _, line := range strings.Split(string(content), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			settings[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return settings
}

// boot starts the containers of a new Pod.
func (w *nodesWorld) boot(pod *corev1.Pod) {
	w.t.Helper()
	starts := 1
	if before := w.nodes[pod.Name]; before != nil {
		starts += before.starts
	}
	w.mount(pod)
	for i := range pod.Spec.InitContainers {
		if c := &pod.Spec.InitContainers[i]; strings.HasPrefix(c.Name, "prepare-") {
			w.run(pod, c, c.Command)
		}
	}
	kind, _ := kindOf(pod.Spec.Containers[0].Name)
	w.nodes[pod.Name] = &node{pod: pod, kind: kind, starts: starts}
	w.start(w.nodes[pod.Name])
}

// again starts the main container of a Pod again, as Kubernetes does after it has failed.
func (w *nodesWorld) again(name string) {
	w.t.Helper()
	w.mount(w.nodes[name].pod)
	w.start(w.nodes[name])
}

// mount brings the present content of the volumes to a Pod.
func (w *nodesWorld) mount(pod *corev1.Pod) {
	w.t.Helper()
	for _, v := range pod.Spec.Volumes {
		files := map[string]string{}
		if v.ConfigMap != nil {
			var cm corev1.ConfigMap
			w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: v.ConfigMap.Name}, &cm))
			files = cm.Data
		} else if v.CSI != nil {
			files = map[string]string{"username": "root", "passwordHash": rootHash}
		}
		for name, data := range files {
			w.write(filepath.Join(w.root, string(pod.UID), v.Name, name), data)
		}
	}
}

// start starts Doris, after what the Operator does before.
func (w *nodesWorld) start(n *node) {
	w.t.Helper()
	main := &n.pod.Spec.Containers[0]
	_, file := kindOf(main.Name)
	image := slices.IndexFunc(main.Command, func(arg string) bool { return strings.HasSuffix(arg, "_entrypoint.sh") })
	inside := w.run(n.pod, main, append(slices.Clone(main.Command[:image]), "true"))

	conf := w.at(n.pod, main, "/etc/doris/"+file)
	_, err := os.Stat(conf)
	if err != nil {
		conf = w.at(n.pod, main, "/opt/apache-doris/"+n.kind+"/conf/"+file)
	}
	n.settings = settingsOf(conf)
	_, integrated := w.cluster.(*dorisv1.DorisCluster)
	if n.kind == "fe" && (err != nil || integrated && !readOnly(n.pod, "/etc/doris")) {
		// The images before 4.1.6 add it to their own file, and those of an integrated
		// cluster also to a mounted one, if they can.
		n.settings[resource.ENABLE_FQDN] = "true"
	}
	for key, value := range n.settings {
		n.settings[key] = inside.Replace(value)
	}
	maps.Copy(n.settings, settingsOf(w.custom(n)))
}

func readOnly(pod *corev1.Pod, dir string) bool {
	mounts := pod.Spec.Containers[0].VolumeMounts
	i := slices.IndexFunc(mounts, func(m corev1.VolumeMount) bool { return m.MountPath == dir })
	return i >= 0 && (mounts[i].ReadOnly || slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == mounts[i].Name && v.ConfigMap != nil }))
}

// run runs a command of a container on its files. The result turns their names into the
// ones that the container sees.
func (w *nodesWorld) run(pod *corev1.Pod, c *corev1.Container, command []string) *strings.Replacer {
	w.t.Helper()
	names := []string{"/opt/apache-doris"}
	w.write(w.at(pod, c, "/opt/apache-doris/fe/conf/fe.conf"), imageConf)
	w.write(w.at(pod, c, "/opt/apache-doris/be/conf/be.conf"), "")
	for _, m := range c.VolumeMounts {
		w.must(os.MkdirAll(w.at(pod, c, m.MountPath), 0o755))
		names = append(names, m.MountPath)
	}
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	var outside, inside []string
	for _, name := range names {
		outside, inside = append(outside, name, w.at(pod, c, name)), append(inside, w.at(pod, c, name), name)
	}
	paths := strings.NewReplacer(outside...)
	args := slices.Clone(command)
	for i := range args {
		args[i] = paths.Replace(args[i])
	}
	process := exec.Command(args[0], args[1:]...)
	process.Env = append(os.Environ(), "POD_NAME="+pod.Name)
	for _, env := range c.Env {
		if env.ValueFrom == nil {
			process.Env = append(process.Env, env.Name+"="+paths.Replace(env.Value))
		}
	}
	if output, err := process.CombinedOutput(); err != nil {
		w.t.Errorf("%s does not start: %v: %s", pod.Name, err, output)
	}
	return strings.NewReplacer(inside...)
}

// custom returns the file in which a node saves its online settings.
func (w *nodesWorld) custom(n *node) string {
	w.t.Helper()
	dir := cmp.Or(n.settings["custom_config_dir"], "/opt/apache-doris/"+n.kind+"/conf")
	return w.at(n.pod, &n.pod.Spec.Containers[0], path.Join(dir, n.kind+"_custom.conf"))
}

// set changes a setting of a node online.
func (w *nodesWorld) set(name, key, value string) {
	w.t.Helper()
	n := w.nodes[name]
	saved := settingsOf(w.custom(n))
	n.settings[key], saved[key] = value, value
	content := "# THIS IS AN AUTO GENERATED CONFIG FILE.\n"
	for _, key := range slices.Sorted(maps.Keys(saved)) {
		content += key + " = " + saved[key] + "\n"
	}
	w.write(w.custom(n), content)
}

// exec is the command of the Operator in a Pod.
func (w *nodesWorld) exec(_ context.Context, _ *rest.Config, _, name, container string, command []string, _ time.Duration) (string, string, error) {
	n := w.nodes[name]
	if n == nil || name == w.unreachable {
		return "", "", errors.New("the node does not answer")
	}
	args := slices.Clone(command[1:])
	for i, arg := range args {
		if path.IsAbs(arg) {
			args[i] = w.at(n.pod, &n.pod.Spec.Containers[0], arg)
		}
	}
	output, err := exec.Command(command[0], args...).CombinedOutput()
	return "", string(output), err
}

// members returns the nodes that can keep online settings.
func (w *nodesWorld) members() (names []string) {
	for _, workload := range w.workloads() {
		for _, name := range slices.Sorted(maps.Keys(w.nodes)) {
			if strings.HasPrefix(name, workload+"-") {
				names = append(names, name)
			}
		}
	}
	return names
}

// restart replaces every Pod with the same template.
func (w *nodesWorld) restart() {
	w.t.Helper()
	for _, name := range w.members() {
		w.must(w.api.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"}}))
	}
	w.settle()
}

func (w *nodesWorld) workload(name string) *appsv1.StatefulSet {
	w.t.Helper()
	var st appsv1.StatefulSet
	w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: name}, &st))
	return &st
}

// endpoint returns the address of the meta service that FE has.
func (w *nodesWorld) endpoint() string {
	if fe := w.nodes["d-fe-0"]; fe != nil {
		for _, env := range fe.pod.Spec.Containers[0].Env {
			if env.Name == "MS_ENDPOINT" {
				return env.Value
			}
		}
	}
	return ""
}

func (w *nodesWorld) expectStarts(starts int) {
	w.t.Helper()
	for _, name := range w.members() {
		if got := w.nodes[name].starts; got != starts {
			w.t.Errorf("%s started %d times, want %d", name, got, starts)
		}
	}
}
