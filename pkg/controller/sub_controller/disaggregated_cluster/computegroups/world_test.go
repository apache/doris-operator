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

package computegroups_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/controller"
	"github.com/apache/doris-operator/pkg/controller/internal/testclient"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	"github.com/jmoiron/sqlx"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var ctx = context.Background()

// backend is one compute node in Doris.
type backend struct {
	id, tablets int
	group, host string
	// status is the state in the meta service, which decides. FE copies it to
	// listed every 10 seconds. Both are empty when the node is gone.
	status, listed ms.NodeStatus
	// loads that began before the tablets were moved have not ended.
	loads bool
	// reported says that FE has reported the end of the hand-over. The master
	// FE does so once for each backend, and remembers it until it restarts.
	reported bool
	// process is the start of the Pod that FE has seen alive, or 0.
	process int
}

func (b *backend) pod() string { name, _, _ := strings.Cut(b.host, "."); return name }

// fakeDoris is what the Operator uses of Doris and its meta service. The rules
// are those of CloudSystemInfoService and of alter_cluster in Doris 4.1.
type fakeDoris struct {
	t        *testing.T
	backends []*backend
	nextID   int
	// moves is how many tablets a backend hands over in one step.
	moves int
	// statements lists what FE was asked to do, such as "DROPP d-cg1-2".
	statements []string

	down     bool // FE cannot be reached
	denied   bool // FE rejects the login
	nodePriv bool // the account has no more than NODE_PRIV
	feDown   bool // another FE does not run
	stale    bool // FE does not read the meta service
	noStarts bool // FE does not report when a backend has started
	noGroups bool // FE does not report the compute group of a backend
	refuse   int  // FE refuses this many statements
	lose     int  // FE runs this many to decommission, but its answer is lost
}

func (d *fakeDoris) connect(cfg mysql.DBConfig, _ *mysql.TLSConfig, _ *corev1.Secret) (*mysql.DB, error) {
	if cfg.Timeout == 0 {
		d.t.Error("the Operator connects to FE without a time limit")
	}
	if d.down {
		return nil, errors.New("dial tcp 10.0.0.1:9030: i/o timeout")
	}
	if d.denied {
		return nil, condition.Block(condition.ReasonManagementLoginFailed, errors.New("FE rejected the management login (MySQL 1045)"))
	}
	return &mysql.DB{DB: sqlx.NewDb(sql.OpenDB(d), "mysql")}, nil
}

func (d *fakeDoris) Connect(context.Context) (driver.Conn, error) { return connection{d}, nil }
func (d *fakeDoris) Driver() driver.Driver                        { return nil }

type connection struct{ *fakeDoris }

func (connection) Close() error                        { return nil }
func (connection) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (connection) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }

func (c connection) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	result := &rows{}
	switch {
	case strings.EqualFold(query, "show frontends"):
		result.columns = []string{"Host", "QueryPort", "Role", "IsMaster", "Alive", "CurrentConnected"}
		result.add("d-fe-0", int64(9030), "FOLLOWER", true, true, "Yes")
		if c.feDown {
			result.add("d-fe-1", int64(9030), "OBSERVER", false, false, "No")
		}
	case strings.EqualFold(query, "show backends"):
		result.columns = []string{"BackendId", "Host", "HeartbeatPort", "Alive", "LastStartTime", "SystemDecommissioned", "TabletNum", "Status", "Tag"}
		for _, b := range c.backends {
			if b.listed == "" {
				continue
			}
			tag := fmt.Sprintf(`{"compute_group_id":"id-%s","cloud_unique_id":"%s"}`, b.group, b.uniqueID())
			if c.noGroups {
				tag = "{}"
			}
			start := fmt.Sprintf("start %d", b.process)
			if c.noStarts {
				start = "N/A"
			}
			result.add(strconv.Itoa(b.id), b.host, int64(9050), b.process != 0, start, b.listed == ms.Decommissioned,
				int64(b.tablets), fmt.Sprintf(`{"isActive":%t}`, b.loads || b.tablets != 0), tag)
		}
	case c.nodePriv:
		return nil, errors.New("errCode = 2, detailMessage = Access denied; you need (at least one of) the (ADMIN) privilege(s) for this operation")
	default:
		result.columns = []string{"Key", "Value"}
		result.add("cloud_cluster_check_interval_second", "10")
	}
	return result, nil
}

type rows struct {
	columns []string
	values  [][]driver.Value
}

func (r *rows) add(values ...driver.Value) { r.values = append(r.values, values) }
func (r *rows) Columns() []string          { return r.columns }
func (r *rows) Close() error               { return nil }
func (r *rows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

func (b *backend) uniqueID() string { return fmt.Sprintf("1:instance:%d", b.id) }

// ExecContext runs ALTER SYSTEM DECOMMISSION BACKEND and ALTER SYSTEM DROPP BACKEND.
func (c connection) ExecContext(_ context.Context, statement string, _ []driver.NamedValue) (driver.Result, error) {
	var action, address string
	if _, err := fmt.Sscanf(statement, "ALTER SYSTEM %s BACKEND %q", &action, &address); err != nil {
		return nil, fmt.Errorf("syntax error in %s: %w", statement, err)
	}
	host := strings.TrimSuffix(address, ":9050")
	pod, _, _ := strings.Cut(host, ".")
	c.statements = append(c.statements, action+" "+pod)
	i := slices.IndexFunc(c.backends, func(b *backend) bool { return b.host == host && b.listed != "" })
	switch {
	case c.refuse > 0:
		c.refuse--
		return nil, errors.New("errCode = 2, detailMessage = failed to alter backends,\nrpc error")
	case i < 0:
		return nil, fmt.Errorf("errCode = 2, detailMessage = backend does not exists[%s]", address)
	case action == "DECOMMISSION" && c.backends[i].listed == ms.Decommissioned:
		return driver.ResultNoRows, nil
	case c.backends[i].status == "":
		return nil, errors.New("errCode = 2, detailMessage = failed to alter backends errorCode: CLUSTER_NOT_FOUND msg: not found ,can not find to drop nodes by cloud_unique_id")
	case action == "DROPP":
		c.backends[i].status = ""
	default:
		// The meta service also sets a node back that has finished.
		c.backends[i].status = ms.Decommissioning
		if c.lose > 0 {
			c.lose--
			return nil, errors.New("invalid connection")
		}
	}
	return driver.ResultNoRows, nil
}

// RoundTrip answers as the meta service.
func (d *fakeDoris) RoundTrip(request *http.Request) (*http.Response, error) {
	var result any = map[string]string{"instance_id": "instance"}
	if path.Base(request.URL.Path) == "get_cluster" {
		var query map[string]string
		if err := json.NewDecoder(request.Body).Decode(&query); err != nil {
			return nil, err
		}
		cluster := ms.Cluster{ID: query["cluster_id"], Nodes: []ms.Node{}}
		for _, b := range d.backends {
			if b.status != "" && "id-"+b.group == cluster.ID {
				cluster.Nodes = append(cluster.Nodes, ms.Node{CloudUniqueID: b.uniqueID(), Host: b.host, HeartbeatPort: 9050, Status: b.status})
			}
		}
		result = cluster
	}
	body, err := json.Marshal(map[string]any{"code": "OK", "result": result})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: request}, err
}

// register is what the entrypoint of a backend does when its container starts.
func (d *fakeDoris) register(host, group string) {
	for _, b := range d.backends {
		// It takes itself for registered if FE lists its host, and the meta
		// service refuses a second node with the same host.
		if b.host == host {
			return
		}
	}
	d.nextID++
	d.backends = append(d.backends, &backend{id: d.nextID, host: host, group: group, status: ms.Running, tablets: 10})
}

func (d *fakeDoris) backend(pod string) *backend {
	d.t.Helper()
	for _, b := range d.backends {
		if b.pod() == pod {
			return b
		}
	}
	d.t.Fatalf("Doris has no backend %s", pod)
	return nil
}

// restartMaster makes FE forget which hand-overs it has reported.
func (d *fakeDoris) restartMaster() {
	for _, b := range d.backends {
		b.reported = false
	}
}

// world is the cluster d with one FE, a meta service and compute groups. The
// Operator is real. The API server, the StatefulSet controller and Doris are
// simulated.
type world struct {
	t        *testing.T
	api      *testclient.Client
	store    clienttesting.ObjectTracker
	events   *record.FakeRecorder
	operator *controller.DisaggregatedClusterReconciler
	doris    *fakeDoris
	// legacy images start again after a graceful stop in the same Pod.
	legacy bool
	// sick maps a Pod that is never ready to its revision. Another one helps.
	sick map[string]string
	// fails says how the BE of a Pod fails. It can be nil.
	fails func(pod *corev1.Pod) failure
	// ages counts the steps since the start of each Pod, and drains how often the
	// Operator told a Pod to finish its loads.
	ages   map[types.UID]int
	drains map[string]int
	// starts counts the starts of each Pod, and stopped has the Pods that
	// were told to finish their loads.
	starts  map[string]int
	stopped map[string]bool
	created int
	// requeue is when the Operator wants to look at the cluster again.
	requeue time.Duration
	// afterReconcile runs before Kubernetes and Doris react to the Operator.
	afterReconcile func()
	// pending has the Pods whose containers have not started. While hold is set,
	// new Pods are pending.
	pending map[string]bool
	hold    bool
	// least is the least number of usable backends of each group.
	least map[string]int
	// While conflicts is set, every other write of a hand-over is refused, as if
	// the StatefulSet had changed since the Operator read it.
	conflicts, refused bool
}

const oldImage, newImage = "doris:1", "doris:2"

// failure is how the BE of a Pod fails.
type failure string

const (
	refused     failure = "the cluster does not admit its Pod"
	cannotPull  failure = "ImagePullBackOff"
	exitsAtOnce failure = "CrashLoopBackOff"
	exitsSoon   failure = "exits 20 seconds after each start"
	exitsLater  failure = "exits a minute after each start"
	noProcess   failure = "its container waits, and runs no BE"
	unreachable failure = "is ready, but FE cannot reach it"
)

// run returns what kubelet reports about the container of a failing BE.
func (f failure) run(age int) (state corev1.ContainerState, ready bool, restarts int32) {
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	backOff := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: string(exitsAtOnce)}}
	switch f {
	case cannotPull:
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: string(cannotPull)}}, false, 0
	case exitsAtOnce:
		if age == 0 {
			return running, false, 0
		}
		return backOff, false, int32(min(age, 5))
	case noProcess:
		return running, false, 0
	case exitsSoon, exitsLater:
		life := 2
		if f == exitsLater {
			life = 6
		}
		for wait := 0; ; wait = min(max(1, 2*wait), 30) { // Kubelet waits longer and longer.
			if age < life {
				return running, age > 0, restarts
			} else if age < life+wait {
				return backOff, false, restarts
			}
			age -= life + wait
			restarts++
		}
	}
	return running, true, 0
}

func group(id string, replicas int32) dv1.ComputeGroup {
	root := ptr.To(int64(0))
	return dv1.ComputeGroup{UniqueId: id, CommonSpec: dv1.CommonSpec{Replicas: &replicas, Image: oldImage,
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: root, RunAsGroup: root}}}
}

// newWorld returns a healthy cluster with enableDecommission.
func newWorld(t *testing.T, groups ...dv1.ComputeGroup) *world {
	t.Helper()
	w := &world{t: t, doris: &fakeDoris{t: t, moves: 5}, events: record.NewFakeRecorder(10000),
		sick: map[string]string{}, starts: map[string]int{}, stopped: map[string]bool{}, pending: map[string]bool{}, least: map[string]int{},
		ages: map[types.UID]int{}, drains: map[string]int{}}
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = w.doris
	computegroups.Simulate(t, w.doris.connect, w.exec)

	scheme := runtime.NewScheme()
	w.must(errors.Join(corev1.AddToScheme(scheme), appsv1.AddToScheme(scheme), dv1.AddToScheme(scheme)))
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "test", UID: "cluster", Generation: 1}}
	ddc.Spec.EnableDecommission, ddc.Spec.ComputeGroups = true, groups
	ddc.Status.MetaServiceStatus.Phase, ddc.Status.MetaServiceStatus.AvailableStatus = dv1.Ready, dv1.Available
	ddc.Status.FEStatus.Phase, ddc.Status.FEStatus.AvailableStatus = dv1.Ready, dv1.Available
	fe := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: ddc.GetFEServiceName(), Namespace: "test"},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "10.0.0.1"}}}}}
	w.store = clienttesting.NewObjectTracker(scheme, serializer.NewCodecFactory(scheme).UniversalDecoder())
	w.api = testclient.New(fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(w.store).WithObjects(ddc, fe).WithStatusSubresource(ddc).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return countGenerations(ctx, c, obj, func() error { return c.Update(ctx, obj, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetAnnotations()[computegroups.DecommissionAnnotation] != "" && w.conflicts {
				if w.refused = !w.refused; w.refused {
					return apierrors.NewConflict(appsv1.Resource("statefulsets"), obj.GetName(), errors.New("the object has been modified"))
				}
			}
			return countGenerations(ctx, c, obj, func() error { return c.Patch(ctx, obj, patch, opts...) })
		},
	}).Build())
	w.startOperator()
	w.finish()
	w.watch()
	return w
}

// countGenerations does for the StatefulSets what the API server does. The fake
// client leaves it out.
func countGenerations(ctx context.Context, c client.Client, obj client.Object, write func() error) error {
	st, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return write()
	}
	var before, after appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKeyFromObject(st), &before); err != nil {
		return err
	}
	if err := errors.Join(write(), c.Get(ctx, client.ObjectKeyFromObject(st), &after)); err != nil || equality.Semantic.DeepEqual(before.Spec, after.Spec) {
		return err
	}
	after.Generation = before.Generation + 1
	err := c.Update(ctx, &after)
	st.Generation, st.ResourceVersion = after.Generation, after.ResourceVersion
	return err
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// startOperator starts the Operator, or starts it anew.
func (w *world) startOperator() {
	recorder := k8s.NewDedupRecorder(w.events)
	w.operator = &controller.DisaggregatedClusterReconciler{Client: w.api, Recorder: recorder,
		Scs: map[string]sc.DisaggregatedSubController{"be": computegroups.NewSimulated(w.api, recorder)}}
}

func (w *world) exec(_ context.Context, _ *rest.Config, _, pod, _ string, command []string, _ time.Duration) (string, string, error) {
	script := command[len(command)-1]
	if w.legacy && strings.Contains(script, "grep") {
		return "", "", errors.New("command terminated with exit code 1")
	}
	if p := w.pod(pod); p == nil || p.Status.ContainerStatuses[0].State.Running == nil {
		return "", "", errors.New(`container not found ("compute")`)
	}
	if strings.Contains(script, "stop_be.sh") {
		w.drains[pod]++
		if w.failure(w.pod(pod)) == noProcess {
			return "ERROR: be process with PID 42 does not exist", "", errors.New("command terminated with exit code 1")
		}
		w.stopped[pod] = true
	}
	return "", "", nil
}

func (w *world) cluster() *dv1.DorisDisaggregatedCluster {
	w.t.Helper()
	var ddc dv1.DorisDisaggregatedCluster
	w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: "d"}, &ddc))
	return &ddc
}

// change edits the spec as a user does.
func (w *world) change(edit func(spec *dv1.DorisDisaggregatedClusterSpec)) {
	w.t.Helper()
	ddc := w.cluster()
	edit(&ddc.Spec)
	ddc.Generation++
	w.must(w.api.Update(ctx, ddc))
}

// scale sets the number of backends of the first group.
func (w *world) scale(replicas int32) {
	w.t.Helper()
	w.change(func(spec *dv1.DorisDisaggregatedClusterSpec) { spec.ComputeGroups[0].Replicas = &replicas })
}

func (w *world) statefulSet(name string) *appsv1.StatefulSet {
	w.t.Helper()
	var st appsv1.StatefulSet
	w.must(client.IgnoreNotFound(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &st)))
	return &st
}

func (w *world) pod(name string) *corev1.Pod {
	w.t.Helper()
	var pod corev1.Pod
	err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &pod)
	if apierrors.IsNotFound(err) {
		return nil
	}
	w.must(err)
	return &pod
}

// step is ten seconds in the life of the cluster. The Operator is faster than
// Kubernetes and Doris.
func (w *world) step() {
	w.t.Helper()
	w.pass(11 * time.Second)
	for range 2 {
		w.reconcile()
		if w.afterReconcile != nil {
			w.afterReconcile()
		}
	}
	w.runStatefulSets()
	w.count()
	w.runDoris()
	w.count()
}

func (w *world) reconcile() {
	w.t.Helper()
	result, err := w.operator.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "d"}})
	if err != nil {
		w.t.Logf("reconcile: %v", err)
	}
	w.requeue = result.RequeueAfter
}

// pass makes the times that Kubernetes and the Operator have stored older.
func (w *world) pass(d time.Duration) {
	w.t.Helper()
	var sets appsv1.StatefulSetList
	var pods corev1.PodList
	w.must(errors.Join(w.api.List(ctx, &sets), w.api.List(ctx, &pods)))
	for i := range pods.Items {
		pod := &pods.Items[i]
		pod.CreationTimestamp.Time = pod.CreationTimestamp.Add(-d)
		for i := range pod.Status.Conditions {
			at := &pod.Status.Conditions[i].LastTransitionTime
			at.Time = at.Add(-d)
		}
		w.must(w.api.Write(pod, func() error {
			return w.store.Update(corev1.SchemeGroupVersion.WithResource("pods"), pod, pod.Namespace)
		}))
	}
	for _, st := range sets.Items {
		var rollout dv1.GracefulAction
		if json.Unmarshal([]byte(st.Annotations[resource.ComputeGroupActionAnnotation]), &rollout) == nil && !rollout.DeadlineAt.IsZero() {
			rollout.StartedAt.Time, rollout.DeadlineAt.Time = rollout.StartedAt.Add(-d), rollout.DeadlineAt.Add(-d)
			raw, err := json.Marshal(rollout)
			w.must(err)
			st.Annotations[resource.ComputeGroupActionAnnotation] = string(raw)
			w.must(w.api.Update(ctx, &st))
		}
		var action map[string]any
		if json.Unmarshal([]byte(st.Annotations[computegroups.DecommissionAnnotation]), &action) != nil {
			continue
		}
		targets, _ := action["targets"].([]any)
		for _, target := range targets {
			target := target.(map[string]any)
			for _, key := range []string{"submittedAt", "completedAt", "absentSince"} {
				if at, err := time.Parse(time.RFC3339, fmt.Sprint(target[key])); err == nil {
					target[key] = at.Add(-d).Format(time.RFC3339)
				}
			}
		}
		raw, err := json.Marshal(action)
		w.must(err)
		st.Annotations[computegroups.DecommissionAnnotation] = string(raw)
		w.must(w.api.Update(ctx, &st))
	}
}

// runStatefulSets does the work of the StatefulSet controller and of kubelet. A
// deleted Pod still runs until the next step.
func (w *world) runStatefulSets() {
	w.t.Helper()
	var sets appsv1.StatefulSetList
	var pods corev1.PodList
	w.must(errors.Join(w.api.List(ctx, &sets), w.api.List(ctx, &pods)))
	owners := map[types.UID]bool{}
	for i := range sets.Items {
		st := &sets.Items[i]
		if st.UID == "" {
			w.created++
			st.UID = types.UID(fmt.Sprintf("statefulset-%d", w.created))
			w.must(w.api.Update(ctx, st))
		}
		owners[st.UID] = true
	}
	for i := range pods.Items {
		if pod := &pods.Items[i]; pod.DeletionTimestamp != nil {
			pod.Finalizers = nil
			w.must(w.api.Update(ctx, pod))
		} else if !owners[pod.OwnerReferences[0].UID] {
			w.must(w.api.Delete(ctx, pod))
		}
	}
	for i := range sets.Items {
		w.runStatefulSet(&sets.Items[i])
	}
}

func (w *world) runStatefulSet(st *appsv1.StatefulSet) {
	w.t.Helper()
	hash := fnv.New32a()
	fmt.Fprint(hash, st.Spec.Template.String())
	revision := fmt.Sprintf("r%x", hash.Sum32())
	status := appsv1.StatefulSetStatus{ObservedGeneration: st.Generation, Replicas: *st.Spec.Replicas, CurrentRevision: st.Status.CurrentRevision, UpdateRevision: revision}
	complete, outdated := true, ""
	for n := range *st.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", st.Name, n)
		pod := w.pod(name)
		if pod == nil && w.failure(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: st.Spec.Template.Spec}) == refused {
			status.Replicas, complete = status.Replicas-1, false
			continue
		} else if pod == nil {
			pod, complete = w.startPod(st, name, revision), false
		} else {
			w.ages[pod.UID]++
		}
		current := pod.Labels[appsv1.StatefulSetRevisionLabel]
		if current == revision {
			status.UpdatedReplicas++
		} else {
			outdated = name
		}
		_, works, _ := w.failure(pod).run(w.ages[pod.UID])
		ready := works && !w.stopped[name] && !w.pending[name] && w.sick[name] != current
		if complete = complete && ready && pod.DeletionTimestamp == nil; ready {
			status.ReadyReplicas, status.AvailableReplicas = status.ReadyReplicas+1, status.AvailableReplicas+1
		}
		w.setReady(pod, ready)
	}
	native := st.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType
	if native && complete && outdated != "" {
		w.must(w.api.Delete(ctx, w.pod(outdated)))
	}
	for n := *st.Spec.Replicas; n < 9; n++ {
		if pod := w.pod(fmt.Sprintf("%s-%d", st.Name, n)); pod != nil {
			w.must(w.api.Delete(ctx, pod))
		}
	}
	// Kubernetes never moves the current revision with the strategy OnDelete.
	if status.CurrentRevision == "" || native && status.UpdatedReplicas == status.Replicas {
		status.CurrentRevision = revision
	}
	if !equality.Semantic.DeepEqual(st.Status, status) {
		st.Status = status
		w.must(w.api.Status().Update(ctx, st))
	}
}

func (w *world) setReady(pod *corev1.Pod, ready bool) {
	w.t.Helper()
	state, _, restarts := w.failure(pod).run(w.ages[pod.UID])
	condition := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now()}
	container := corev1.ContainerStatus{Name: resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME, Ready: ready, State: state, RestartCount: restarts,
		Image: pod.Spec.Containers[0].Image, ImageID: "doris@sha256:" + strings.Repeat("a", 64)}
	if ready {
		condition.Status = corev1.ConditionTrue
	}
	if len(pod.Status.Conditions) != 0 && pod.Status.Conditions[0].Status == condition.Status {
		condition.LastTransitionTime = pod.Status.Conditions[0].LastTransitionTime
	}
	if w.pending[pod.Name] {
		container.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	} else if w.stopped[pod.Name] {
		container.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	}
	status := pod.Status.DeepCopy()
	pod.Status.Conditions, pod.Status.ContainerStatuses = []corev1.PodCondition{condition}, []corev1.ContainerStatus{container}
	if !equality.Semantic.DeepEqual(status, &pod.Status) {
		w.must(w.api.Status().Update(ctx, pod))
	}
}

func (w *world) failure(pod *corev1.Pod) failure {
	if w.fails == nil {
		return ""
	}
	return w.fails(pod)
}

func (w *world) startPod(st *appsv1.StatefulSet, name, revision string) *corev1.Pod {
	w.t.Helper()
	w.starts[name]++
	delete(w.stopped, name)
	labels := maps.Clone(st.Spec.Template.Labels)
	labels[appsv1.StatefulSetRevisionLabel] = revision
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(fmt.Sprintf("%s-%d", name, w.starts[name])), Labels: labels,
		CreationTimestamp: metav1.Now(),
		Finalizers:        []string{"test/runs"},
		OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: *st.Spec.Template.Spec.DeepCopy(), Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	w.must(w.api.Create(ctx, pod))
	if w.pending[name] = w.hold; !w.hold {
		w.startContainer(pod, st.Spec.ServiceName)
	}
	return pod
}

func (w *world) startContainer(pod *corev1.Pod, service string) {
	delete(w.pending, pod.Name)
	for _, env := range pod.Spec.Containers[0].Env {
		if env.Name == resource.COMPUTE_GROUP_NAME {
			w.doris.register(fmt.Sprintf("%s.%s.test.svc.cluster.local", pod.Name, service), env.Value)
		}
	}
}

func (w *world) ready(pod string) bool {
	p := w.pod(pod)
	return p != nil && sc.PodReadyForService(p)
}

// process tells the starts of the BE of a Pod apart.
func (w *world) process(pod string) int {
	restarts := 0
	if p := w.pod(pod); p != nil && len(p.Status.ContainerStatuses) != 0 {
		restarts = int(p.Status.ContainerStatuses[0].RestartCount)
	}
	return 1000*w.starts[pod] + restarts
}

func (w *world) usable(b *backend) bool {
	return b.status == ms.Running && b.listed != "" && b.process == w.process(b.pod()) && w.ready(b.pod())
}

// runDoris does what FE does every 10 seconds.
func (w *world) runDoris() {
	d := w.doris
	for _, b := range d.backends {
		if b.process = 0; w.ready(b.pod()) && w.failure(w.pod(b.pod())) != unreachable {
			b.process = w.process(b.pod())
		}
		if !d.stale {
			b.listed = b.status
		}
	}
	d.backends = slices.DeleteFunc(d.backends, func(b *backend) bool { return b.status == "" && b.listed == "" })
	for _, b := range d.backends {
		if b.listed != ms.Decommissioning || !slices.ContainsFunc(d.backends, func(other *backend) bool { return other.group == b.group && w.usable(other) }) {
			continue // Nobody can take over its tablets.
		}
		if b.tablets = max(0, b.tablets-d.moves); b.tablets == 0 && !b.loads && !b.reported && b.status == ms.Decommissioning {
			b.status, b.reported = ms.Decommissioned, true
		}
	}
}

// watch starts to look for the least number of usable backends.
func (w *world) watch() {
	clear(w.least)
	w.count()
}

func (w *world) count() {
	now := map[string]int{}
	for _, b := range w.doris.backends {
		if now[b.group] += 0; w.usable(b) {
			now[b.group]++
		}
	}
	for name, n := range now {
		if least, known := w.least[name]; !known || n < least {
			w.least[name] = n
		}
	}
}

func (w *world) reconciled() metav1.Condition {
	w.t.Helper()
	return ptr.Deref(meta.FindStatusCondition(w.cluster().Status.Conditions, condition.Reconciled), metav1.Condition{})
}

// unfinished says what differs between the cluster and its spec, or "". Pods
// that are ready are not enough: Doris must know exactly these backends.
func (w *world) unfinished() string {
	w.t.Helper()
	ddc, pods := w.cluster(), map[string]bool{}
	for i := range ddc.Spec.ComputeGroups {
		cg := &ddc.Spec.ComputeGroups[i]
		name := ddc.GetCGStatefulsetName(cg)
		st := w.statefulSet(name)
		if ptr.Deref(st.Spec.Replicas, -1) != *cg.Replicas {
			return fmt.Sprintf("%s has %d replicas, not %d", name, ptr.Deref(st.Spec.Replicas, -1), *cg.Replicas)
		}
		for key := range st.Annotations {
			if strings.HasSuffix(key, "-action") {
				return fmt.Sprintf("%s has the annotation %s", name, key)
			}
		}
		for n := range *cg.Replicas {
			pod := fmt.Sprintf("%s-%d", name, n)
			if pods[pod] = true; !w.ready(pod) || w.pod(pod).Spec.Containers[0].Image != cg.Image {
				return fmt.Sprintf("Pod %s is not ready with image %s", pod, cg.Image)
			}
		}
		for _, name := range []string{ddc.GetCGServiceName(cg), ddc.GetCGExternalServiceName(cg)} {
			var service corev1.Service
			w.must(client.IgnoreNotFound(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &service)))
			if service.Spec.Selector[dv1.DorisDisaggregatedComputeGroupUniqueId] != cg.UniqueId {
				return fmt.Sprintf("Service %s selects %v", name, service.Spec.Selector)
			}
		}
	}
	for _, b := range w.doris.backends {
		if !pods[b.pod()] || !w.usable(b) {
			return fmt.Sprintf("Doris lists %s, which is %s", b.pod(), b.status)
		}
		delete(pods, b.pod())
	}
	if len(pods) != 0 {
		return fmt.Sprintf("Doris does not know %v", slices.Sorted(maps.Keys(pods)))
	}
	if c := w.reconciled(); c.Status != metav1.ConditionTrue || c.ObservedGeneration != ddc.Generation {
		return "Reconciled is " + string(c.Status)
	}
	if len(ddc.Status.ComputeGroupStatuses) != len(ddc.Spec.ComputeGroups) {
		return fmt.Sprintf("the status has %d compute groups", len(ddc.Status.ComputeGroupStatuses))
	}
	for _, status := range ddc.Status.ComputeGroupStatuses {
		if status.Phase != dv1.Ready {
			return fmt.Sprintf("compute group %s is %s", status.UniqueId, status.Phase)
		}
	}
	return ""
}

// until lets time pass until a condition is met.
func (w *world) until(what string, met func() bool) {
	w.t.Helper()
	for range 80 {
		if met() {
			return
		}
		w.step()
	}
	c := w.reconciled()
	w.t.Fatalf("%s: not after 80 steps: %s\nReconciled=%s %s\nstatements: %q", what, w.unfinished(), c.Status, c.Message, w.doris.statements)
}

// once acts right after the reconcile that meets a condition, before Kubernetes and
// Doris react to it.
func (w *world) once(met func() bool, act func()) {
	w.t.Helper()
	acted := false
	w.afterReconcile = func() {
		if !acted && met() {
			acted = true
			act()
		}
	}
	w.until("the right moment", func() bool { return acted })
}

// finish lets time pass until the cluster is as its spec says, and stays so.
func (w *world) finish() {
	w.t.Helper()
	steps := 0
	w.until("finish", func() bool {
		if steps++; w.unfinished() != "" {
			steps = 0
		}
		return steps == 5
	})
}

// sent counts a statement.
func (w *world) sent(statement string) (n int) {
	for _, s := range w.doris.statements {
		if s == statement {
			n++
		}
	}
	return n
}

// expectHeld lets time pass, and checks that the count of the first group stays
// and that the state says why.
func (w *world) expectHeld(replicas int32, texts ...string) {
	w.t.Helper()
	for range 4 {
		w.step()
	}
	ddc := w.cluster()
	if got := *w.statefulSet(ddc.GetCGStatefulsetName(&ddc.Spec.ComputeGroups[0])).Spec.Replicas; got != replicas {
		w.t.Errorf("got %d replicas, want %d", got, replicas)
	}
	w.expectState(texts...)
}

// expectState checks that the state of the cluster says why it is not finished.
func (w *world) expectState(texts ...string) {
	w.t.Helper()
	c := w.reconciled()
	if c.Status != metav1.ConditionFalse {
		w.t.Errorf("got Reconciled=%s %s", c.Status, c.Message)
	}
	for _, text := range texts {
		if !strings.Contains(c.Message, text) {
			w.t.Errorf("the state does not contain %q:\n%s", text, c.Message)
		}
	}
}

// expectStatements checks all statements since the last call.
func (w *world) expectStatements(want ...string) {
	w.t.Helper()
	if !slices.Equal(w.doris.statements, want) {
		w.t.Errorf("got the statements %q, want %q", w.doris.statements, want)
	}
	w.doris.statements = nil
}

// expectEvents counts the events with a reason since the last call, and drops
// the others.
func (w *world) expectEvents(reason string, want int) {
	w.t.Helper()
	got := 0
	for len(w.events.Events) != 0 {
		if event := strings.Fields(<-w.events.Events); event[1] == reason {
			got++
		}
	}
	if got != want {
		w.t.Errorf("got %d events %s, want %d", got, reason, want)
	}
}

// expectLeast checks how many backends of a group were usable all the time.
func (w *world) expectLeast(group string, want int) {
	w.t.Helper()
	if w.least[group] < want {
		w.t.Errorf("only %d backends of %s were usable for a while, want %d", w.least[group], group, want)
	}
}
