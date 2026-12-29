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
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/controller/internal/testclient"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	gomysql "github.com/go-sql-driver/mysql"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// fakeDoris answers the Operator over the MySQL protocol with the frontends of
// one cluster, and removes an observer as Doris does.
type fakeDoris struct {
	mu        sync.Mutex
	frontends []map[string]string
	// dropped has the Pod name or IP in each DROP OBSERVER.
	dropped []string
	// down refuses connections, denied the login and refuses DROP OBSERVER.
	down, denied, refuses bool
	// noMajority is set while too few voting FEs run.
	noMajority bool
	// noTimeout records a connection without a time limit.
	noTimeout bool
	// route returns the ordinal of the FE that takes a connection to an address.
	route func(addr string) (int, error)
}

func (d *fakeDoris) do(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

func (d *fakeDoris) add(host, role string, alive bool) {
	d.do(func() {
		master := len(d.frontends) == 0
		d.frontends = append(d.frontends, map[string]string{"Name": host, "Host": host, "EditLogPort": "9010", "HttpPort": "8030",
			"QueryPort": "9030", "RpcPort": "9020", "Role": role, "IsMaster": strconv.FormatBool(master), "ClusterId": "1", "Join": "true",
			"Alive": strconv.FormatBool(alive), "ReplayedJournalId": "100", "LastStartTime": "2026-12-27 10:00:00"})
	})
}

func (d *fakeDoris) hosts() (hosts []string) {
	d.do(func() {
		for _, fe := range d.frontends {
			hosts = append(hosts, fe["Host"])
		}
	})
	return hosts
}

func (d *fakeDoris) dial(ctx context.Context, addr string) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, limited := ctx.Deadline(); !limited {
		d.noTimeout = true
	}
	if d.down || d.noMajority {
		return nil, fmt.Errorf("dial tcp %s: connection refused", addr)
	}
	ordinal, err := d.route(addr)
	if err != nil {
		return nil, err
	}
	operator, doris := net.Pipe()
	go d.serve(doris, ordinal)
	return operator, nil
}

// serve is the FE with this ordinal.
func (d *fakeDoris) serve(c net.Conn, ordinal int) {
	defer c.Close()
	send := func(seq byte, body []byte) {
		n := len(body)
		_, _ = c.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, body...))
	}
	read := func() []byte {
		head := make([]byte, 4)
		if _, err := io.ReadFull(c, head); err != nil {
			return nil
		}
		body := make([]byte, int(head[0])|int(head[1])<<8|int(head[2])<<16)
		if _, err := io.ReadFull(c, body); err != nil {
			return nil
		}
		return body
	}
	fail := func(seq byte, code uint16, message string) {
		send(seq, append(binary.LittleEndian.AppendUint16([]byte{0xff}, code), "#HY000"+message...))
	}
	text := func(s string) []byte { return append([]byte{0xfc, byte(len(s)), byte(len(s) >> 8)}, s...) }
	ok := []byte{0, 0, 0, 2, 0, 0, 0}

	hello := append([]byte{10}, "5.7.99\x00\x01\x00\x00\x00abcdefgh\x00"...)
	hello = append(hello, 0x09, 0x82, 33, 2, 0, 0x08, 0, 21)
	hello = append(hello, make([]byte, 10)...)
	send(0, append(hello, "ijklmnopqrst\x00mysql_native_password\x00"...))
	if read() == nil {
		return
	}
	var denied bool
	if d.do(func() { denied = d.denied }); denied {
		fail(2, 1045, "Access denied")
		return
	}
	send(2, ok)
	for {
		request := read()
		if len(request) == 0 || request[0] == 1 {
			return
		}
		if request[0] != 3 {
			send(1, ok)
			continue
		}
		rows, err := d.answer(string(request[1:]), ordinal)
		if err != nil {
			fail(1, 1105, err.Error())
			continue
		}
		if len(rows) == 0 {
			send(1, ok)
			continue
		}
		columns := slices.Sorted(maps.Keys(rows[0]))
		seq := byte(1)
		next := func(body []byte) { send(seq, body); seq++ }
		next([]byte{byte(len(columns))})
		for _, name := range columns {
			next(slices.Concat(text("def"), []byte{0, 0, 0}, text(name), []byte{0, 12, 33, 0, 255, 255, 0, 0, 253, 0, 0, 0, 0, 0}))
		}
		end := []byte{0xfe, 0, 0, 2, 0}
		next(end)
		for _, row := range rows {
			var body []byte
			for _, name := range columns {
				body = append(body, text(row[name])...)
			}
			next(body)
		}
		next(end)
	}
}

func (d *fakeDoris) answer(statement string, ordinal int) (rows []map[string]string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if strings.EqualFold(statement, "show frontends") {
		for _, fe := range d.frontends {
			row := maps.Clone(fe)
			row["CurrentConnected"] = map[bool]string{true: "Yes", false: "No"}[fe["Host"] == podHost(ordinal) || fe["Host"] == podIP(ordinal)]
			rows = append(rows, row)
		}
		return rows, nil
	}
	address, drops := strings.CutPrefix(statement, `ALTER SYSTEM DROP OBSERVER "`)
	host, _, _ := strings.Cut(address, ":9010")
	if !drops || d.refuses {
		return nil, errors.New("errCode = 2, detailMessage = not in safe time,\ntry later: " + statement)
	}
	left := slices.DeleteFunc(slices.Clone(d.frontends), func(fe map[string]string) bool { return fe["Host"] == host && fe["Role"] == "OBSERVER" })
	if len(left) != len(d.frontends)-1 {
		return nil, errors.New("errCode = 2, detailMessage = observer does not exist: " + host)
	}
	if net.ParseIP(host) == nil {
		host, _, _ = strings.Cut(host, ".")
	}
	d.frontends, d.dropped = left, append(d.dropped, host)
	return nil, nil
}

// frontendWorld is the FE of a cluster with a fake API server, a fake
// StatefulSet controller and a fake Doris. The Operator and its SQL are real.
type frontendWorld struct {
	t          *testing.T
	api        client.Client
	recorder   *record.FakeRecorder
	reconciler reconcile.Reconciler
	cluster    client.Object
	doris      *fakeDoris
	// byIP registers new Pods by IP, as FE does in IP mode.
	byIP     bool
	starts   map[string]int
	restarts int
	// fails says which FEs exit after each start. If it is set, the StatefulSet
	// controller replaces one Pod after another, and waits for each to be Ready.
	fails func(pod *corev1.Pod) bool
	// created counts the claims, so that each gets another UID.
	created int
}

func newFrontendWorld(t *testing.T, cluster client.Object, replicas, voters int32) *frontendWorld {
	t.Helper()
	cluster.SetName("d")
	cluster.SetNamespace("test")
	cluster.SetUID("cluster")
	cluster.SetGeneration(1)
	w := &frontendWorld{t: t, cluster: cluster, doris: &fakeDoris{}, recorder: record.NewFakeRecorder(1000), starts: map[string]int{}}
	gomysql.RegisterDialContext("tcp", w.doris.dial)
	t.Cleanup(func() {
		gomysql.DeregisterDialContext("tcp")
		w.doris.do(func() {
			if w.doris.noTimeout {
				t.Error("the Operator connected to FE without a time limit")
			}
		})
	})

	claim := corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("10Gi")}}}
	root := ptr.To(int64(0))
	objects := []client.Object{cluster, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-conf", Namespace: "test"}, Data: map[string]string{"fe.conf": "enable_fqdn_mode = true\n"}}}
	switch c := cluster.(type) {
	case *dorisv1.DorisCluster:
		fe := &dorisv1.FeSpec{}
		fe.Image = "apache/doris:fe-4.1.6"
		fe.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: "fe-conf", ResolveKey: "fe.conf"}
		fe.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: root, RunAsGroup: root}
		fe.PersistentVolumes = []dorisv1.PersistentVolume{{Name: "fe-meta", MountPath: "/opt/apache-doris/fe/doris-meta", PersistentVolumeClaimSpec: claim}}
		c.Spec.FeSpec = fe
	case *dv1.DorisDisaggregatedCluster:
		fe := &c.Spec.FeSpec
		fe.Image = "apache/doris:fe-4.1.6"
		fe.ConfigMaps = []dv1.ConfigMap{{Name: "fe-conf", MountPath: "/etc/doris"}}
		fe.SecurityContext = &corev1.PodSecurityContext{RunAsUser: root, RunAsGroup: root}
		fe.PersistentVolumes = []dv1.PersistentVolume{{MountPaths: []string{"/opt/apache-doris/fe/doris-meta"}, PersistentVolumeClaimSpec: claim}}
		objects = append(objects, &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: c.GetMSServiceName(), Namespace: "test"},
			Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "10.9.9.9"}}}}})
	}
	w.setFE(replicas, voters)
	w.doris.route = w.route
	w.api = testclient.New(fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(objects...).
		WithStatusSubresource(&dorisv1.DorisCluster{}, &dv1.DorisDisaggregatedCluster{}, &appsv1.StatefulSet{}, &corev1.Pod{}).Build())
	w.reconciler = takeoverReconciler(w.api, w.recorder, cluster)
	if r, ok := w.reconciler.(*DisaggregatedClusterReconciler); ok {
		maps.DeleteFunc(r.Scs, func(name string, _ sc.DisaggregatedSubController) bool { return name == "ms" })
	}
	for range 3 {
		w.reconcile()
	}
	w.expectReconciled()
	w.expectFE(replicas, 0)
	return w
}

func (w *frontendWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// setFE sets the FE counts in the custom resource.
func (w *frontendWorld) setFE(replicas, voters int32) {
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.FeSpec.Replicas, c.Spec.FeSpec.ElectionNumber = &replicas, &voters
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.FeSpec.Replicas, c.Spec.FeSpec.ElectionNumber = &replicas, &voters
	}
}

// setBackend adds a BE to the custom resource, or removes it. The world does not
// run the Pods of a BE.
func (w *frontendWorld) setBackend(on bool) {
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.BeSpec = nil
		if on {
			c.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Image: "apache/doris:be-4.1.6", Replicas: ptr.To(int32(1))}}
		}
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.ComputeGroups = nil
		if on {
			c.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "cg1", CommonSpec: dv1.CommonSpec{Image: "apache/doris:be-4.1.6"}}}
		}
	}
}

// addOldBackend adds the StatefulSet of a BE that has not got its new image yet.
func (w *frontendWorld) addOldBackend() {
	w.t.Helper()
	backend := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-be", Namespace: "test"}}
	backend.Spec.Template.Spec.Containers = []corev1.Container{{Name: "be", Image: "apache/doris:be-4.1.5"}}
	if _, ok := w.cluster.(*dv1.DorisDisaggregatedCluster); ok {
		backend.Name, backend.Spec.Template.Spec.Containers[0].Name = "d-cg1", resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME
	}
	w.must(w.api.Create(context.Background(), backend))
}

func (w *frontendWorld) setImage(image string) {
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.FeSpec.Image = image
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.FeSpec.Image = image
	}
}

func (w *frontendWorld) setMemory(quantity string) {
	memory := corev1.ResourceList{corev1.ResourceMemory: apiresource.MustParse(quantity)}
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.FeSpec.Requests, c.Spec.FeSpec.Limits = memory, memory
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.FeSpec.Requests, c.Spec.FeSpec.Limits = memory, memory
	}
}

func (w *frontendWorld) setHeap(quantity string) {
	heap := ptr.To(apiresource.MustParse(quantity))
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.FeSpec.HeapMemory = heap
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.FeSpec.HeapMemory = heap
	}
}

// removeFrontendFile makes FE use the fe.conf of its image.
func (w *frontendWorld) removeFrontendFile() {
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.FeSpec.ConfigMapInfo = dorisv1.ConfigMapInfo{}
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.FeSpec.ConfigMaps = nil
	}
}

func (w *frontendWorld) setConf(conf string) {
	w.t.Helper()
	w.must(w.api.Update(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-conf", Namespace: "test"}, Data: map[string]string{"fe.conf": conf}}))
}

// change edits the custom resource as a user does.
func (w *frontendWorld) change(edit func()) {
	w.t.Helper()
	w.must(w.api.Get(context.Background(), client.ObjectKeyFromObject(w.cluster), w.cluster))
	edit()
	w.cluster.SetGeneration(w.cluster.GetGeneration() + 1)
	w.must(w.api.Update(context.Background(), w.cluster))
}

// reconcile runs the Operator, and the fake StatefulSet controller after it.
func (w *frontendWorld) reconcile() {
	w.t.Helper()
	if _, err := w.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.cluster)}); err != nil {
		w.t.Logf("reconcile: %v", err)
	}
	w.settle()
}

func (w *frontendWorld) statefulSet() *appsv1.StatefulSet {
	w.t.Helper()
	var st appsv1.StatefulSet
	w.must(w.api.Get(context.Background(), types.NamespacedName{Namespace: "test", Name: "d-fe"}, &st))
	return &st
}

func podHost(ordinal int) string {
	return fmt.Sprintf("d-fe-%d.d-fe-internal.test.svc.cluster.local", ordinal)
}

func podIP(ordinal int) string { return fmt.Sprintf("10.0.1.%d", ordinal+1) }

// settle does the work of the StatefulSet controller. A Pod keeps its IP.
func (w *frontendWorld) settle() {
	w.t.Helper()
	ctx := context.Background()
	if err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: "d-fe"}, &appsv1.StatefulSet{}); apierrors.IsNotFound(err) {
		return
	}
	st := w.statefulSet()
	if st.UID == "" {
		st.UID = "statefulset"
		w.must(w.api.Update(ctx, st))
	}
	hash := fnv.New32a()
	fmt.Fprint(hash, st.Spec.Template.String())
	revision := fmt.Sprintf("r%x", hash.Sum32())
	replicas, updated := *st.Spec.Replicas, int32(0)
	native, next := st.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType, -1
	for n := int(replicas) - 1; w.fails != nil && n >= 0; n-- {
		var pod corev1.Pod
		if w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: fmt.Sprintf("d-fe-%d", n)}, &pod) != nil {
			break
		} else if pod.Labels[appsv1.ControllerRevisionHashLabelKey] != revision {
			next = n
			break
		} else if !sc.PodReadyForService(&pod) {
			break
		}
	}
	for n := range 9 {
		var pod corev1.Pod
		err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: fmt.Sprintf("d-fe-%d", n)}, &pod)
		w.must(client.IgnoreNotFound(err))
		outdated := pod.Labels[appsv1.ControllerRevisionHashLabelKey] != revision
		if err == nil && (int32(n) >= replicas || outdated && native && (w.fails == nil || n == next)) {
			w.must(w.api.Delete(ctx, &pod))
			err = apierrors.NewNotFound(corev1.Resource("pods"), pod.Name)
		}
		if err != nil && int32(n) < replicas {
			w.start(st, n, revision)
			outdated = false
		}
		if int32(n) < replicas && !outdated {
			updated++
		}
	}
	ready := replicas
	if !w.elect(replicas) {
		ready = 0
	}
	st.Status = appsv1.StatefulSetStatus{ObservedGeneration: st.Generation, Replicas: replicas, ReadyReplicas: ready, AvailableReplicas: ready,
		CurrentReplicas: replicas, UpdatedReplicas: updated, CurrentRevision: revision, UpdateRevision: revision}
	w.must(w.api.Status().Update(ctx, st))

	// Kubernetes keeps a deleted claim until its Pod has stopped.
	var claims corev1.PersistentVolumeClaimList
	w.must(w.api.List(ctx, &claims, client.InNamespace("test")))
	for _, claim := range claims.Items {
		if i := strings.LastIndex(claim.Name, "-"); !claim.DeletionTimestamp.IsZero() && w.ordinal(claim.Name[i+1:]) >= int(replicas) {
			claim.Finalizers = slices.DeleteFunc(claim.Finalizers, func(name string) bool { return name == claimProtection })
			w.must(w.api.Update(ctx, &claim))
		}
	}
}

// claimProtection is the finalizer that Kubernetes adds to every claim.
const claimProtection = "kubernetes.io/pvc-protection"

func (w *frontendWorld) ordinal(text string) int {
	w.t.Helper()
	n, err := strconv.Atoi(text)
	w.must(err)
	return n
}

// elect lets the FEs work if more than half of the voting ones run, and reports
// whether they do.
func (w *frontendWorld) elect(replicas int32) bool {
	w.t.Helper()
	voters, running := 0, 0
	var pods corev1.PodList
	w.must(w.api.List(context.Background(), &pods, client.InNamespace("test")))
	down := map[string]bool{}
	for i := range pods.Items {
		down[pods.Items[i].Name] = w.fails != nil && w.fails(&pods.Items[i])
	}
	w.doris.do(func() {
		for _, fe := range w.doris.frontends {
			if fe["Role"] == "OBSERVER" {
				continue
			}
			voters++
			for n := range int(replicas) {
				if (fe["Host"] == podHost(n) || fe["Host"] == podIP(n)) && !down[fmt.Sprintf("d-fe-%d", n)] {
					running++
				}
			}
		}
		w.doris.noMajority = running*2 <= voters
	})
	works := running*2 > voters
	for _, pod := range pods.Items {
		if len(pod.Status.Conditions) != 1 {
			continue
		}
		// An FE without a master does not open its port.
		ready, state := works && !down[pod.Name], corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		if down[pod.Name] {
			state = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		}
		before := pod.Status.DeepCopy()
		pod.Status.Conditions[0].Status = map[bool]corev1.ConditionStatus{true: corev1.ConditionTrue, false: corev1.ConditionFalse}[ready]
		for i := range pod.Status.ContainerStatuses {
			c := &pod.Status.ContainerStatuses[i]
			c.Ready, c.Started, c.State = ready, ptr.To(ready), state
			if down[pod.Name] {
				c.RestartCount++
			}
		}
		if !equality.Semantic.DeepEqual(before, &pod.Status) {
			w.must(w.api.Status().Update(context.Background(), &pod))
		}
	}
	return works
}

// start creates a Pod, its claims and its registration in Doris.
func (w *frontendWorld) start(st *appsv1.StatefulSet, ordinal int, revision string) {
	ctx, name := context.Background(), fmt.Sprintf("d-fe-%d", ordinal)
	if w.starts[name]++; w.starts[name] > 1 {
		w.restarts++
	}
	labels := maps.Clone(st.Spec.Template.Labels)
	labels[appsv1.ControllerRevisionHashLabelKey] = revision
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(fmt.Sprintf("%s-%d", name, w.starts[name])), Labels: labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: *st.Spec.Template.Spec.DeepCopy()}
	for _, claim := range st.Spec.VolumeClaimTemplates {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name + "-" + name}}})
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: podIP(ordinal), Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	for _, c := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: c.Name, Ready: true, Image: c.Image, ImageID: "docker.io/doris@sha256:" + strings.Repeat("a", 64)})
	}
	w.must(w.api.Create(ctx, pod))
	for _, claim := range st.Spec.VolumeClaimTemplates {
		w.created++
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: *claim.ObjectMeta.DeepCopy(), Spec: claim.Spec}
		pvc.Name, pvc.Namespace, pvc.UID = claim.Name+"-"+name, "test", types.UID(fmt.Sprintf("claim-%d", w.created))
		pvc.Finalizers = append(pvc.Finalizers, claimProtection)
		for k, v := range st.Spec.Selector.MatchLabels {
			metav1.SetMetaDataLabel(&pvc.ObjectMeta, k, v)
		}
		if err := w.api.Create(ctx, pvc); !apierrors.IsAlreadyExists(err) {
			w.must(err)
		}
	}

	host, role := podHost(ordinal), "OBSERVER"
	if w.byIP {
		host = podIP(ordinal)
	}
	for _, env := range pod.Spec.Containers[0].Env {
		if voters, _ := strconv.Atoi(env.Value); env.Name == "ELECT_NUMBER" && ordinal < voters {
			role = "FOLLOWER"
		}
	}
	if !slices.Contains(w.doris.hosts(), host) {
		w.doris.add(host, role, true)
	}
	w.doris.do(func() {
		for _, fe := range w.doris.frontends {
			if fe["Host"] == host {
				fe["LastStartTime"] = fmt.Sprintf("2026-12-27 10:00:%02d", w.starts[name])
				fe["QueryPort"] = strconv.Itoa(int(declaredPort(pod, "query-port")))
			}
		}
	})
}

// useIPMode makes the cluster one that an earlier release started in IP mode.
func (w *frontendWorld) useIPMode() {
	w.t.Helper()
	w.byIP = true
	w.doris.do(func() {
		for i, fe := range w.doris.frontends {
			fe["Host"] = podIP(i)
		}
	})
	w.setConf("enable_fqdn_mode = false\n")
	w.reconcile()
	w.reconcile()
	w.expectReconciled()
}

// useProbeOf25 replaces what release 26.0.0 changed in the FE container.
func (w *frontendWorld) useProbeOf25() {
	w.t.Helper()
	st := w.statefulSet()
	fe := &st.Spec.Template.Spec.Containers[0]
	fe.ReadinessProbe.ProbeHandler = corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/api/health", Port: intstr.FromInt32(8030)}}
	fe.Env = slices.DeleteFunc(fe.Env, func(env corev1.EnvVar) bool { return strings.HasPrefix(env.Name, "DNS_READY_") })
	w.must(w.api.Update(context.Background(), st))
	w.settle()
}

func (w *frontendWorld) claims() (names []string) {
	w.t.Helper()
	var claims corev1.PersistentVolumeClaimList
	w.must(w.api.List(context.Background(), &claims, client.InNamespace("test")))
	for _, claim := range claims.Items {
		if claim.DeletionTimestamp.IsZero() {
			names = append(names, claim.Name)
		}
	}
	return names
}

func (w *frontendWorld) condition() metav1.Condition {
	w.t.Helper()
	w.must(w.api.Get(context.Background(), client.ObjectKeyFromObject(w.cluster), w.cluster))
	var conditions []metav1.Condition
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		conditions = c.Status.Conditions
	case *dv1.DorisDisaggregatedCluster:
		conditions = c.Status.Conditions
	}
	return ptr.Deref(meta.FindStatusCondition(conditions, condition.Reconciled), metav1.Condition{})
}

func (w *frontendWorld) expectReconciled() {
	w.t.Helper()
	if c := w.condition(); c.Status != metav1.ConditionTrue {
		w.t.Errorf("got Reconciled=%s %s: %s", c.Status, c.Reason, c.Message)
	}
}

func (w *frontendWorld) expectBlocked(reason string, texts ...string) {
	w.t.Helper()
	c := w.condition()
	if c.Status != metav1.ConditionFalse || c.Reason != reason {
		w.t.Errorf("got Reconciled=%s %s: %s, want False %s", c.Status, c.Reason, c.Message, reason)
	}
	for _, text := range texts {
		if !strings.Contains(c.Message, text) {
			w.t.Errorf("the message %q does not contain %q", c.Message, text)
		}
	}
}

// expectFE checks the replicas and restarts of FE and the observers that the
// Operator dropped from Doris.
func (w *frontendWorld) expectFE(replicas int32, restarts int, dropped ...string) {
	w.t.Helper()
	if got := *w.statefulSet().Spec.Replicas; got != replicas {
		w.t.Errorf("got %d replicas, want %d", got, replicas)
	}
	if w.restarts != restarts {
		w.t.Errorf("got %d restarts, want %d", w.restarts, restarts)
	}
	w.doris.do(func() {
		if got := slices.Sorted(slices.Values(w.doris.dropped)); !slices.Equal(got, dropped) {
			w.t.Errorf("the Operator dropped the observers %q, want %q", got, dropped)
		}
	})
}
