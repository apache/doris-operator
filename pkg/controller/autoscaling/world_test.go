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

package autoscaling_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	ddcv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dcv1 "github.com/apache/doris-operator/api/doris/v1"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/controller"
	"github.com/apache/doris-operator/pkg/controller/autoscaling"
	"github.com/apache/doris-operator/pkg/controller/internal/testclient"
	"github.com/apache/doris-operator/pkg/controller/internal/testmysql"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	gomysql "github.com/go-sql-driver/mysql"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var ctx = context.Background()

const minute = 6 // steps

// world is the cluster d. The Operator is real. The API server, the StatefulSet
// controller, kubelet, the HPA, the metrics and Doris are simulated.
type world struct {
	t   *testing.T
	api *testclient.Client
	// set is the StatefulSet of the first pool, and label its metric label.
	set, label string
	operator   reconcile.Reconciler
	events     *record.FakeRecorder
	warnings   []string
	doris      *doris
	// load is the metric of each pool. Its HPA wants 8 per node, or the number of
	// nodes in hpa.
	load map[string]int
	hpa  map[string]int32
	// full says that no machine has room for another Pod with much memory.
	full bool
	// away is how many steps a Pod still needs until its container starts. A
	// negative number never ends.
	away    map[string]int
	stopped map[types.UID]bool // the Pods that were told to finish their work and to stop
	created int
	// refuse can refuse to create an object.
	refuse func(client.Object) error
}

// backend is a node in Doris.
type backend struct {
	id, tablets int
	host, group string // The group of a CN is empty.
	// status is the state in the meta service, or empty if the node has left it.
	// FE lists the backend with the state that it has read last.
	status, listed ms.NodeStatus
	alive          bool
	process        string // its container
	idle           bool   // FE gives it no queries and loads.
	beat           int    // the time of its last heartbeat
	leaving        int    // steps since its decommission
}

func (b *backend) pod() string { name, _, _ := strings.Cut(b.host, "."); return name }

// doris is what the Operator uses of Doris 4.1 and its meta service.
type doris struct {
	backends []*backend
	nextID   int
	clock    int
	// statements lists what FE was asked to do, such as "DROPP d-a-2".
	statements []string
	refuse     int  // FE refuses this many statements to decommission a backend
	lose       int  // this many get lost on their way to FE
	feDown     bool // the second FE does not run
	unbalanced bool // the balancer does not run
	nodeOnly   bool // the account has only the NODE privilege
	newTablets int  // per minute
}

func (d *doris) backend(pod string) *backend {
	i := slices.IndexFunc(d.backends, func(b *backend) bool { return b.pod() == pod })
	if i < 0 {
		return nil
	}
	return d.backends[i]
}

// register is what the entrypoint of a node does when its container starts.
func (d *doris) register(host, group string) {
	name, _, _ := strings.Cut(host, ".")
	if d.backend(name) != nil {
		return // It takes itself for registered if FE lists its host.
	}
	d.nextID++
	b := &backend{id: d.nextID, host: host, group: group, status: ms.Running, listed: ms.Running}
	if group != "" && d.clock == 0 {
		b.tablets = 60
	}
	d.backends = append(d.backends, b)
}

func (d *doris) answer(statement string) (rows []map[string]string, err error) {
	switch query := strings.ToLower(statement); {
	case query == "show frontends":
		for i, role := range []string{"FOLLOWER", "OBSERVER"} {
			rows = append(rows, map[string]string{"Host": fmt.Sprintf("d-fe-%d", i), "QueryPort": "9030", "EditLogPort": "9010", "Role": role,
				"IsMaster": strconv.FormatBool(i == 0), "Alive": strconv.FormatBool(i == 0 || !d.feDown), "CurrentConnected": map[int]string{0: "Yes", 1: "No"}[i]})
		}
	case query == "show backends":
		for _, b := range d.backends {
			if b.listed == "" {
				continue
			}
			tag, role, gone := "{}", "computation", b.listed != ms.Running
			if b.group != "" {
				tag = fmt.Sprintf(`{"cloud_unique_id":"%s","compute_group_id":"id-%s","compute_group_name":"%s"}`, b.uniqueID(), b.group, b.group)
				role, gone = "mix", b.listed == ms.Decommissioned
			}
			rows = append(rows, map[string]string{"BackendId": strconv.Itoa(b.id), "Host": b.host, "HeartbeatPort": "9050", "HttpPort": "8040", "BrpcPort": "8060",
				"LastHeartbeat": time.Unix(int64(b.beat), 0).UTC().Format(time.DateTime), "LastStartTime": b.process, "Alive": strconv.FormatBool(b.alive),
				"SystemDecommissioned": strconv.FormatBool(gone), "TabletNum": strconv.Itoa(b.tablets), "Tag": tag, "NodeRole": role,
				"Status": fmt.Sprintf(`{"isQueryDisabled":%t,"isLoadDisabled":%t,"currentFragmentNum":0,"isActive":false}`, b.idle, b.idle)})
		}
	case d.nodeOnly && strings.HasPrefix(query, "admin "):
		return nil, errors.New("errCode = 2, detailMessage = Access denied; you need (at least one of) the (ADMIN) privilege(s) for this operation")
	case strings.HasPrefix(query, "admin show frontend config"):
		for name, value := range map[string]string{"cloud_rebalance_number_threshold": "2", "cloud_rebalance_percent_threshold": "0.05",
			"drop_backend_after_decommission": "true", "cloud_cluster_check_interval_second": "10"} {
			if ok, _ := path.Match(strings.ReplaceAll(strings.Trim(strings.Fields(query)[5], "'"), "%", "*"), name); ok {
				rows = append(rows, map[string]string{"Key": name, "Value": value})
			}
		}
	default:
		return nil, d.alter(statement)
	}
	return rows, nil
}

func (b *backend) uniqueID() string { return fmt.Sprintf("1:instance:%d", b.id) }

func (d *doris) alter(statement string) error {
	var id string
	var noQuery, noLoad bool
	if _, err := fmt.Sscanf(statement, `ALTER SYSTEM MODIFY BACKEND %q SET ("disable_query"="%t","disable_load"="%t")`, &id, &noQuery, &noLoad); err == nil {
		i := slices.IndexFunc(d.backends, func(b *backend) bool { return strconv.Itoa(b.id) == id })
		d.backends[i].idle = noQuery && noLoad
		d.statements = append(d.statements, map[bool]string{true: "DISABLE ", false: "ENABLE "}[noQuery]+d.backends[i].pod())
		return nil
	}
	var action, address string
	if _, err := fmt.Sscanf(statement, "ALTER SYSTEM %s BACKEND %q", &action, &address); err != nil {
		return fmt.Errorf("syntax error in %s: %w", statement, err)
	}
	pod, _, _ := strings.Cut(address, ".")
	b := d.backend(pod)
	switch {
	case action == "DECOMMISSION" && d.refuse > 0:
		d.refuse--
		d.statements = append(d.statements, "refused "+pod)
		return errors.New("errCode = 2, detailMessage = Access denied; you need (at least one of) the (NODE) privilege(s) for this operation")
	case action == "DECOMMISSION" && d.lose > 0:
		d.lose--
		d.statements = append(d.statements, "lost "+pod)
		return testmysql.ErrLost
	case b == nil:
		return fmt.Errorf("errCode = 2, detailMessage = backend does not exists[%s]", address)
	case action == "DECOMMISSION":
		b.status = ms.Decommissioning
	default:
		b.status = ""
	}
	d.statements = append(d.statements, action+" "+pod)
	return nil
}

// run is ten seconds in the life of Doris. It waits for a node that has stopped for at
// most three minutes before it lets the node go.
func (d *doris) run() {
	d.clock += 10
	groups := map[string]bool{}
	for _, b := range d.backends {
		groups[b.group] = true
		if b.alive {
			b.beat = d.clock
		}
		if b.listed = b.status; b.status != ms.Decommissioning {
			continue
		}
		others := d.working(b.group)
		for i := 0; b.tablets > 0 && len(others) != 0; i++ {
			others[i%len(others)].tablets++
			b.tablets--
		}
		b.leaving++
		if b.tablets == 0 && (b.alive && b.leaving > 3 || b.leaving > 3*minute) {
			if b.status = ms.Decommissioned; b.group == "" {
				b.status = ""
			}
		}
	}
	d.backends = slices.DeleteFunc(d.backends, func(b *backend) bool { return b.status == "" && b.listed == "" })
	for group := range groups {
		if d.clock%60 == 0 && group != "" {
			for range d.newTablets {
				d.working(group)[0].tablets++
			}
		}
		for range 20 {
			nodes := d.working(group)
			if d.unbalanced || len(nodes) == 0 || nodes[len(nodes)-1].tablets-nodes[0].tablets < 2 {
				break
			}
			nodes[0].tablets++
			nodes[len(nodes)-1].tablets--
		}
	}
}

// working returns the nodes of a group that can have tablets. The one with the fewest
// comes first.
func (d *doris) working(group string) (working []*backend) {
	for _, b := range d.backends {
		if b.group == group && b.alive && b.status == ms.Running {
			working = append(working, b)
		}
	}
	slices.SortStableFunc(working, func(a, b *backend) int { return a.tablets - b.tablets })
	return working
}

// RoundTrip answers as the metrics API, as the meta service and as a node without work.
func (w *world) RoundTrip(request *http.Request) (*http.Response, error) {
	body := ""
	reply := func(v any) {
		raw, err := json.Marshal(v)
		w.must(err)
		body = string(raw)
	}
	switch name := path.Base(request.URL.Path); {
	case strings.HasPrefix(request.URL.Path, "/apis/external.metrics.k8s.io/"):
		selector, err := metav1.ParseToLabelSelector(request.URL.Query().Get("labelSelector"))
		w.must(err)
		// The steps are faster than ten seconds. A sample is always new.
		at := time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339)
		reply(map[string]any{"items": []any{map[string]any{"timestamp": at, "value": strconv.Itoa(w.load[selector.MatchLabels["pool"]])}}})
	case name == "get_cluster":
		var query map[string]string
		w.must(json.NewDecoder(request.Body).Decode(&query))
		cluster := ms.Cluster{ID: query["cluster_id"], Nodes: []ms.Node{}}
		for _, b := range w.doris.backends {
			if b.status != "" && "id-"+b.group == cluster.ID {
				cluster.Nodes = append(cluster.Nodes, ms.Node{CloudUniqueID: b.uniqueID(), Host: b.host, HeartbeatPort: 9050, Status: b.status})
			}
		}
		reply(map[string]any{"code": "OK", "result": cluster})
	case name == "metrics":
		body = "doris_be_streaming_load_current_processing 0\ndoris_be_load_channel_count 0\ndoris_be_streaming_load_requests_total 7\n"
	case strings.HasPrefix(request.URL.Path, "/vars/"):
		body = name + " : 0\n"
	default:
		reply(map[string]any{"code": "OK", "result": map[string]string{"instance_id": "instance"}})
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

// manager is what the controllers use of the manager.
type manager struct {
	ctrl.Manager
	w *world
}

func (m manager) GetClient() client.Client                        { return m.w.api }
func (m manager) GetAPIReader() client.Reader                     { return m.w.api }
func (m manager) GetEventRecorderFor(string) record.EventRecorder { return m.w.events }
func (m manager) GetConfig() *rest.Config                         { return &rest.Config{} }

func policy(pool string) *api.Policy {
	perNode := apiresource.MustParse("8")
	return &api.Policy{Mode: api.Auto, MinReplicas: 1, MaxReplicas: 6, ScaleIn: api.ScaleIn{Enabled: true}, Metrics: []autoscalingv2.MetricSpec{{
		Type: autoscalingv2.ExternalMetricSourceType, External: &autoscalingv2.ExternalMetricSource{
			Metric: autoscalingv2.MetricIdentifier{Name: "demand", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"cluster": "d", "pool": pool}}},
			Target: autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType, AverageValue: &perNode}}}}}
}

// memory is the request of a Pod. A machine always has room for the smaller one.
func memory(quantity string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: apiresource.MustParse(quantity)}}
}

// newWorld returns a cluster with three nodes in each compute group, or with three CNs.
// Their pools are under control.
func newWorld(t *testing.T, groups ...string) *world {
	t.Helper()
	w := &world{t: t, events: record.NewFakeRecorder(10000), doris: &doris{}, load: map[string]int{}, hpa: map[string]int32{}, away: map[string]int{}, stopped: map[types.UID]bool{}}
	transport, run := http.DefaultTransport, sc.ExecInPod
	t.Cleanup(func() {
		http.DefaultTransport, sc.ExecInPod = transport, run
		gomysql.DeregisterDialContext("tcp")
	})
	http.DefaultTransport = w
	sc.ExecInPod = func(_ context.Context, _ *rest.Config, _, pod, _ string, command []string, _ time.Duration) (string, string, error) {
		if strings.Contains(command[len(command)-1], "stop_be.sh") {
			w.stopped[w.pod(pod).UID] = true
		}
		return "", "", nil
	}
	gomysql.RegisterDialContext("tcp", func(context.Context, string) (net.Conn, error) {
		operator, fe := net.Pipe()
		go testmysql.Serve(fe, false, w.doris.answer)
		return operator, nil
	})

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, autoscalingv2.AddToScheme, api.AddToScheme, dcv1.AddToScheme, ddcv1.AddToScheme} {
		w.must(add(scheme))
	}
	meta, root := metav1.ObjectMeta{Name: "d", Namespace: "test"}, ptr.To(int64(0))
	var cluster client.Object
	service := "d-fe"
	if len(groups) == 0 {
		dcr := &dcv1.DorisCluster{ObjectMeta: meta}
		dcr.Spec.FeSpec = &dcv1.FeSpec{BaseSpec: dcv1.BaseSpec{Image: "doris:fe", Replicas: ptr.To(int32(1))}}
		dcr.Spec.CnSpec = &dcv1.CnSpec{Elasticity: policy("cn"), BaseSpec: dcv1.BaseSpec{Image: "doris:be", Replicas: ptr.To(int32(3)), ResourceRequirements: memory("64Gi"),
			ConfigMapInfo: dcv1.ConfigMapInfo{ConfigMapName: "cn-conf", ResolveKey: "be.conf"}, ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: root, RunAsGroup: root}}}
		cluster, service, groups = dcr, "d-fe-service", []string{"cn"}
	} else {
		ddc := &ddcv1.DorisDisaggregatedCluster{ObjectMeta: meta}
		ddc.Status.MetaServiceStatus.Phase, ddc.Status.MetaServiceStatus.AvailableStatus = ddcv1.Ready, ddcv1.Available
		ddc.Status.FEStatus.Phase, ddc.Status.FEStatus.AvailableStatus = ddcv1.Ready, ddcv1.Available
		for _, id := range groups {
			ddc.Spec.ComputeGroups = append(ddc.Spec.ComputeGroups, ddcv1.ComputeGroup{UniqueId: id, Elasticity: policy(id), CommonSpec: ddcv1.CommonSpec{Image: "doris:be",
				Replicas: ptr.To(int32(3)), ResourceRequirements: memory("64Gi"), SecurityContext: &corev1.PodSecurityContext{RunAsUser: root, RunAsGroup: root}}})
		}
		cluster = ddc
	}
	for _, label := range groups {
		w.load[label] = 24
	}
	w.set, w.label = "d-"+groups[0], groups[0]
	w.api = testclient.New(fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&dcv1.DorisCluster{}, &ddcv1.DorisDisaggregatedCluster{}, &appsv1.StatefulSet{}, &corev1.Pod{}, &api.DorisScaleTarget{}, &autoscalingv2.HorizontalPodAutoscaler{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: w.create, Update: w.update, Patch: w.patch}).Build())
	w.must(w.api.Create(ctx, cluster))
	w.must(w.api.Status().Update(ctx, cluster))
	w.must(w.api.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cn-conf", Namespace: "test"}, Data: map[string]string{"be.conf": "be_node_role = computation\n"}}))
	w.must(w.api.Create(ctx, &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: service, Namespace: "test"},
		Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "10.0.0.1"}}}}}))

	if _, ok := cluster.(*dcv1.DorisCluster); ok {
		nodes := cn.New(w.api, w.events)
		w.operator = &controller.DorisClusterReconciler{Client: w.api, Recorder: w.events, Scs: map[string]sc.SubController{"cn": nodes},
			Elasticity: autoscaling.NewSimulated(w.api, nodes, w.events, w)}
	} else {
		nodes := computegroups.New(manager{w: w})
		w.operator = &controller.DisaggregatedClusterReconciler{Client: w.api, Recorder: w.events, Scs: map[string]sc.DisaggregatedSubController{"be": nodes},
			Elasticity: autoscaling.NewSimulated(w.api, nodes, w.events, w)}
	}
	w.until("every pool is under control", func() bool {
		pools := w.pools()
		return len(pools) == len(groups) && !slices.ContainsFunc(pools, func(p api.PoolStatus) bool {
			return p.CommittedReplicas != 3 || p.Phase != "Stable" || p.Reason != ""
		})
	})
	w.warnings, w.doris.statements = nil, nil
	return w
}

// create, update and patch do what the API server does and the fake client leaves out.
func (w *world) create(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if w.refuse != nil {
		if err := w.refuse(obj); err != nil {
			return err
		}
	}
	w.created++
	obj.SetUID(types.UID(fmt.Sprintf("%s-%d", obj.GetName(), w.created)))
	obj.SetGeneration(1)
	return c.Create(ctx, obj, opts...)
}

func (w *world) update(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
	return countGenerations(c, obj, func() error { return c.Update(ctx, obj, opts...) })
}

func (w *world) patch(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return countGenerations(c, obj, func() error { return c.Patch(ctx, obj, patch, opts...) })
}

func countGenerations(c client.Client, obj client.Object, write func() error) error {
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

// step is ten seconds in the life of the cluster.
func (w *world) step() {
	w.t.Helper()
	w.older(11 * time.Second)
	for range 2 {
		result, err := w.operator.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "d"}})
		if err != nil {
			w.t.Logf("reconcile: %v", err)
		} else if len(w.pools()) != 0 && (result.RequeueAfter <= 0 || result.RequeueAfter > autoscaling.Poll) {
			w.t.Errorf("the Operator looks again after %s", result.RequeueAfter)
		}
	}
	w.runStatefulSets()
	w.doris.run()
	w.runHPAs()
	for len(w.events.Events) != 0 {
		if event := <-w.events.Events; strings.HasPrefix(event, corev1.EventTypeWarning+" Elasticity") {
			w.warnings = append(w.warnings, strings.TrimPrefix(event, corev1.EventTypeWarning+" "))
		}
	}
}

func (w *world) steps(n int) {
	w.t.Helper()
	for range n {
		w.step()
	}
}

var stored = regexp.MustCompile(`"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ"`)

// older makes the times older that the Operator and Kubernetes have stored.
func (w *world) older(d time.Duration) {
	w.t.Helper()
	back := func(text string) string {
		return stored.ReplaceAllStringFunc(text, func(quoted string) string {
			at, err := time.Parse(`"`+time.RFC3339+`"`, quoted)
			w.must(err)
			return at.Add(-d).Format(`"` + time.RFC3339 + `"`)
		})
	}
	cluster := w.cluster()
	if status := elasticity(cluster); *status != nil {
		raw, err := json.Marshal(*status)
		w.must(err)
		*status = nil
		w.must(json.Unmarshal([]byte(back(string(raw))), status))
		w.must(w.api.Status().Update(ctx, cluster))
	}
	var sets appsv1.StatefulSetList
	var pods corev1.PodList
	w.must(errors.Join(w.api.List(ctx, &sets), w.api.List(ctx, &pods)))
	for i := range sets.Items {
		st := &sets.Items[i]
		before := maps.Clone(st.Annotations)
		for key, value := range st.Annotations {
			st.Annotations[key] = back(value)
		}
		if !maps.Equal(before, st.Annotations) {
			w.must(w.api.Update(ctx, st))
		}
	}
	for i := range pods.Items {
		for n := range pods.Items[i].Status.Conditions {
			at := &pods.Items[i].Status.Conditions[n].LastTransitionTime
			at.Time = at.Add(-d)
		}
		w.must(w.api.Status().Update(ctx, &pods.Items[i]))
	}
}

// runStatefulSets does the work of the StatefulSet controller and of kubelet.
func (w *world) runStatefulSets() {
	w.t.Helper()
	var sets appsv1.StatefulSetList
	var pods corev1.PodList
	w.must(errors.Join(w.api.List(ctx, &sets), w.api.List(ctx, &pods)))
	owners := map[types.UID]*appsv1.StatefulSet{}
	for i := range sets.Items {
		owners[sets.Items[i].UID] = &sets.Items[i]
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		ordinal, err := strconv.Atoi(pod.Name[strings.LastIndex(pod.Name, "-")+1:])
		w.must(err)
		switch st := owners[pod.OwnerReferences[0].UID]; {
		case st == nil && pod.DeletionTimestamp.IsZero():
			// Somebody has deleted the StatefulSet. The Pod ends a step later.
			pod.Finalizers = []string{"test/ends"}
			w.must(w.api.Update(ctx, pod))
			w.must(w.api.Delete(ctx, pod))
		case st == nil:
			pod.Finalizers = nil
			w.must(w.api.Update(ctx, pod))
		case int32(ordinal) >= *st.Spec.Replicas:
			w.must(w.api.Delete(ctx, pod))
		}
	}
	for i := range sets.Items {
		w.runStatefulSet(&sets.Items[i])
	}
	for _, b := range w.doris.backends {
		pod := w.pod(b.pod())
		if b.alive = pod != nil && sc.PodReadyForService(pod); b.alive {
			b.process = string(pod.UID)
		}
	}
}

func (w *world) runStatefulSet(st *appsv1.StatefulSet) {
	w.t.Helper()
	hash := fnv.New32a()
	fmt.Fprint(hash, st.Spec.Template.String())
	status := appsv1.StatefulSetStatus{ObservedGeneration: st.Generation, CurrentRevision: st.Status.CurrentRevision, UpdateRevision: fmt.Sprintf("r%x", hash.Sum32())}
	native := st.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType
	waits := !native
	for n := *st.Spec.Replicas - 1; n >= 0; n-- {
		pod := w.pod(fmt.Sprintf("%s-%d", st.Name, n))
		if pod != nil && !metav1.IsControlledBy(pod, st) {
			waits = true
			continue
		}
		if pod != nil && pod.Labels[appsv1.StatefulSetRevisionLabel] != status.UpdateRevision && !waits {
			// It replaces one Pod after another, and begins with the last one.
			w.must(w.api.Delete(ctx, pod))
			pod = nil
		}
		if pod == nil {
			labels := maps.Clone(st.Spec.Template.Labels)
			labels[appsv1.StatefulSetRevisionLabel] = status.UpdateRevision
			pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", st.Name, n), Namespace: "test", Labels: labels, CreationTimestamp: metav1.Now(),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: *st.Spec.Template.Spec.DeepCopy()}
			pod.Spec.Subdomain = st.Spec.ServiceName
			w.must(w.api.Create(ctx, pod))
		}
		ready := w.runPod(pod, n)
		if status.Replicas++; ready {
			status.ReadyReplicas, status.AvailableReplicas = status.ReadyReplicas+1, status.AvailableReplicas+1
		}
		updated := pod.Labels[appsv1.StatefulSetRevisionLabel] == status.UpdateRevision
		if updated {
			status.UpdatedReplicas++
		}
		waits = waits || !ready || !updated
	}
	if status.CurrentRevision == "" || status.UpdatedReplicas == status.Replicas {
		status.CurrentRevision = status.UpdateRevision
	}
	if !equality.Semantic.DeepEqual(st.Status, status) {
		st.Status = status
		w.must(w.api.Status().Update(ctx, st))
	}
}

// runPod does the work of the scheduler and of kubelet, and reports whether the Pod is ready.
func (w *world) runPod(pod *corev1.Pod, ordinal int32) bool {
	w.t.Helper()
	main := &pod.Spec.Containers[0]
	container := corev1.ContainerStatus{Name: main.Name, Image: main.Image, ImageID: "doris@sha256:" + strings.Repeat("a", 64)}
	runs := len(pod.Status.ContainerStatuses) != 0 && pod.Status.ContainerStatuses[0].State.Running != nil
	status := corev1.PodStatus{Phase: corev1.PodPending, PodIP: fmt.Sprintf("10.0.1.%d", ordinal+1), StartTime: pod.Status.StartTime}
	scheduled := corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}
	ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse}
	switch {
	case !runs && w.full && main.Resources.Requests.Memory().Cmp(apiresource.MustParse("16Gi")) > 0:
		status.PodIP, scheduled.Status, scheduled.Reason, scheduled.Message = "", corev1.ConditionFalse, "Unschedulable", "0/3 nodes are available: 3 Insufficient memory."
	case !runs && w.away[pod.Name] != 0:
		w.away[pod.Name]--
		container.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		status.ContainerStatuses = []corev1.ContainerStatus{container}
	case w.stopped[pod.UID]:
		container.State.Terminated = &corev1.ContainerStateTerminated{}
		status.ContainerStatuses = []corev1.ContainerStatus{container}
	default:
		if !runs {
			group := ""
			for _, env := range main.Env {
				if env.Name == resource.COMPUTE_GROUP_NAME {
					group = env.Value
				}
			}
			w.doris.register(fmt.Sprintf("%s.%s.test.svc.cluster.local", pod.Name, pod.Spec.Subdomain), group)
		}
		container.Ready, container.ContainerID, container.State.Running = true, "containerd://"+string(pod.UID), &corev1.ContainerStateRunning{}
		status.Phase, ready.Status, status.ContainerStatuses = corev1.PodRunning, corev1.ConditionTrue, []corev1.ContainerStatus{container}
	}
	for _, condition := range []corev1.PodCondition{scheduled, ready} {
		condition.LastTransitionTime = metav1.Now()
		for _, old := range pod.Status.Conditions {
			if old.Type == condition.Type && old.Status == condition.Status {
				condition.LastTransitionTime = old.LastTransitionTime
			}
		}
		status.Conditions = append(status.Conditions, condition)
	}
	if !equality.Semantic.DeepEqual(pod.Status, status) {
		pod.Status = status
		w.must(w.api.Status().Update(ctx, pod))
	}
	return ready.Status == corev1.ConditionTrue
}

// runHPAs does the work of the HPA controller.
func (w *world) runHPAs() {
	w.t.Helper()
	var hpas autoscalingv2.HorizontalPodAutoscalerList
	w.must(w.api.List(ctx, &hpas))
	for i := range hpas.Items {
		hpa := &hpas.Items[i]
		if hpa.Spec.ScaleTargetRef.Kind != "DorisScaleTarget" {
			continue
		}
		var target api.DorisScaleTarget
		w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: hpa.Spec.ScaleTargetRef.Name}, &target))
		pool := hpa.Spec.Metrics[0].External.Metric.Selector.MatchLabels["pool"]
		want, ok := w.hpa[pool]
		if !ok {
			want = int32((w.load[pool] + 7) / 8)
		}
		want = max(min(want, hpa.Spec.MaxReplicas), *hpa.Spec.MinReplicas)
		if target.Spec.Replicas != want {
			target.Spec.Replicas = want
			w.must(w.api.Update(ctx, &target))
		}
		hpa.Status.DesiredReplicas = want
		hpa.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.AbleToScale, Status: corev1.ConditionTrue}, {Type: autoscalingv2.ScalingActive, Status: corev1.ConditionTrue}}
		w.must(w.api.Status().Update(ctx, hpa))
	}
}

// cluster reads the custom resource.
func (w *world) cluster() client.Object {
	w.t.Helper()
	cluster := client.Object(&dcv1.DorisCluster{})
	if _, ok := w.operator.(*controller.DisaggregatedClusterReconciler); ok {
		cluster = &ddcv1.DorisDisaggregatedCluster{}
	}
	w.must(w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: "d"}, cluster))
	return cluster
}

func elasticity(cluster client.Object) **api.Status {
	if dcr, ok := cluster.(*dcv1.DorisCluster); ok {
		return &dcr.Status.Elasticity
	}
	return &cluster.(*ddcv1.DorisDisaggregatedCluster).Status.Elasticity
}

func (w *world) pools() []api.PoolStatus {
	w.t.Helper()
	if status := *elasticity(w.cluster()); status != nil {
		return status.Pools
	}
	return nil
}

// pool returns the state of the first pool. It is empty if the Operator has none.
func (w *world) pool() api.PoolStatus {
	w.t.Helper()
	if pools := w.pools(); len(pools) != 0 {
		return pools[0]
	}
	return api.PoolStatus{}
}

func (w *world) pod(name string) *corev1.Pod {
	w.t.Helper()
	var pod corev1.Pod
	if err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: name}, &pod); err != nil {
		w.must(client.IgnoreNotFound(err))
		return nil
	}
	return &pod
}

// demand makes the HPA of the first pool want this number of nodes.
func (w *world) demand(nodes int) { w.load[w.label] = 8 * nodes }

// part is what a CN and a compute group have in common in the custom resource.
type part struct {
	replicas  **int32
	policy    **api.Policy
	resources *corev1.ResourceRequirements
}

// change edits the first pool in the custom resource as a user does.
func (w *world) change(edit func(p part)) {
	w.t.Helper()
	w.edit(func(cluster client.Object) {
		if dcr, ok := cluster.(*dcv1.DorisCluster); ok {
			edit(part{&dcr.Spec.CnSpec.Replicas, &dcr.Spec.CnSpec.Elasticity, &dcr.Spec.CnSpec.ResourceRequirements})
			return
		}
		group := &cluster.(*ddcv1.DorisDisaggregatedCluster).Spec.ComputeGroups[0]
		edit(part{&group.Replicas, &group.Elasticity, &group.ResourceRequirements})
	})
}

func (w *world) edit(edit func(cluster client.Object)) {
	w.t.Helper()
	cluster := w.cluster()
	edit(cluster)
	cluster.SetGeneration(cluster.GetGeneration() + 1)
	w.must(w.api.Update(ctx, cluster))
}

func (w *world) pause() {
	w.t.Helper()
	w.change(func(p part) { (*p.policy).Mode = api.Paused })
}

// restart starts a Pod of the first pool anew, which takes some steps.
func (w *world) restart(ordinal, steps int) {
	w.t.Helper()
	pod := w.pod(fmt.Sprintf("%s-%d", w.set, ordinal))
	w.away[pod.Name] = steps
	w.must(w.api.Delete(ctx, pod))
	w.runStatefulSets()
}

// statefulSet returns the workload of the first pool, or nil.
func (w *world) statefulSet() *appsv1.StatefulSet {
	w.t.Helper()
	var st appsv1.StatefulSet
	if err := w.api.Get(ctx, types.NamespacedName{Namespace: "test", Name: w.set}, &st); err != nil {
		w.must(client.IgnoreNotFound(err))
		return nil
	}
	return &st
}

// nodes returns the number of nodes that the first pool should have.
func (w *world) nodes() int32 {
	w.t.Helper()
	if st := w.statefulSet(); st != nil {
		return *st.Spec.Replicas
	}
	return 0
}

func (w *world) idle() bool { w.t.Helper(); return w.pool().Action == nil }

// sent reports whether FE has got a statement to decommission a backend.
func (w *world) sent() bool { return slices.Contains(w.doris.statements, "DECOMMISSION "+w.set+"-2") }

// expect checks that the first pool has this number of nodes, that Doris knows exactly
// them, that all of them work, and what FE was asked to do since the last call. %s is the
// StatefulSet.
func (w *world) expect(nodes int32, statements ...string) {
	w.t.Helper()
	if got := w.statefulSet(); *got.Spec.Replicas != nodes || got.Status.ReadyReplicas != nodes {
		w.t.Errorf("got %d nodes, of which %d are ready, want %d", *got.Spec.Replicas, got.Status.ReadyReplicas, nodes)
	}
	var want, got []string
	for n := range nodes {
		want = append(want, fmt.Sprintf("%s-%d", w.set, n))
	}
	for _, b := range w.doris.backends {
		if strings.HasPrefix(b.pod(), w.set+"-") && b.status == ms.Running && b.alive && !b.idle {
			got = append(got, b.pod())
		}
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		w.t.Errorf("the nodes %q work in Doris, want %q", got, want)
	}
	for i := range statements {
		statements[i] = strings.ReplaceAll(statements[i], "%s", w.set)
	}
	if !slices.Equal(w.doris.statements, statements) {
		w.t.Errorf("got the statements %q, want %q", w.doris.statements, statements)
	}
	w.doris.statements = nil
}

// expectWarnings checks the reasons and texts of the warnings since the last call.
func (w *world) expectWarnings(texts ...string) {
	w.t.Helper()
	ok := len(w.warnings) == len(texts)
	for i := range texts {
		ok = ok && strings.Contains(w.warnings[i], texts[i])
	}
	if !ok {
		w.t.Errorf("got the warnings %q, want %q", w.warnings, texts)
	}
	w.warnings = nil
}

// expectState checks what the first pool says about itself.
func (w *world) expectState(phase, reason string, texts ...string) {
	w.t.Helper()
	p := w.pool()
	if p.Phase != phase || p.Reason != reason {
		w.t.Errorf("got the state %s/%s, want %s/%s", p.Phase, p.Reason, phase, reason)
	}
	for _, text := range texts {
		if !strings.Contains(p.Message, text) {
			w.t.Errorf("the state does not contain %q: %s", text, p.Message)
		}
	}
}

// until lets time pass until a condition is met, and returns the number of steps.
func (w *world) until(what string, met func() bool) int {
	w.t.Helper()
	const most = 30 * minute
	for n := range most {
		if met() {
			return n
		}
		w.step()
	}
	raw, err := json.MarshalIndent(w.pools(), "", "  ")
	w.must(err)
	w.t.Fatalf("not after 30 minutes: %s\nstatements: %q\nwarnings: %q\n%s", what, w.doris.statements, w.warnings, raw)
	return most
}
