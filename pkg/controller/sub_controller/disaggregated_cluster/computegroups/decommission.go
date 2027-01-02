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

package computegroups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const decommissionActionAnnotation = "doris.disaggregated.cluster/decommission-action"

const (
	decommissionPrepared   = "Prepared"
	decommissionSubmitted  = "Submitted"
	decommissionWaitFESync = "WaitFESync"
	decommissionDropping   = "Dropping"
)

// handOverLimit is how long the other changes of a compute group wait for the end
// of a scale-in. FE warms up the caches of the other backends for up to 5 minutes.
var handOverLimit = 10 * time.Minute

// The task is persisted before any SQL is sent.
type decommissionAction struct {
	Source         string               `json:"source,omitempty"`
	ActionID       string               `json:"actionId,omitempty"`
	ComputeGroupID string               `json:"computeGroupID"`
	FromReplicas   int32                `json:"fromReplicas"`
	Replicas       int32                `json:"replicas"`
	CloudUniqueID  string               `json:"cloudUniqueID"`
	InstanceID     string               `json:"instanceID"`
	Targets        []decommissionTarget `json:"targets"`
	// Rejoin says that the group keeps the targets, although Doris has retired
	// them. They join again when their Pods start anew.
	Rejoin bool `json:"rejoin,omitempty"`
}

type decommissionTarget struct {
	Ordinal       int32  `json:"ordinal"`
	Host          string `json:"host,omitempty"`
	HeartbeatPort int    `json:"heartbeatPort,omitempty"`
	BackendID     string `json:"backendID,omitempty"`
	CloudUniqueID string `json:"cloudUniqueID,omitempty"`
	Phase         string `json:"phase"`
	// SubmittedAt is when the statement was last sent, or when its effect was
	// first seen. SubmitError is the answer of Doris if it was not a success.
	SubmittedAt *metav1.Time `json:"submittedAt,omitempty"`
	SubmitError string       `json:"submitError,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	AbsentSince *metav1.Time `json:"absentSince,omitempty"`
	// StoppedPod is the Pod that is deleted so that its backend joins again.
	StoppedPod types.UID `json:"stoppedPod,omitempty"`
}

type decommissionSnapshot struct {
	Nodes    map[int32]ms.Node
	Backends map[int32]*mysql.Backend
	// The FEs that must have forgotten a target before its pod is removed. The
	// master answers SHOW BACKENDS for every FE, so a manual scale-in needs no
	// other one. Autoscaling reads each registered FE, including observers.
	FEViews  []map[int32]*mysql.Backend
	SyncWait time.Duration
	Ready    map[int32]bool // by the ordinal of the pod
}

type decommissionSQL interface {
	DecommissionBE([]*mysql.Backend) error
	DropBE([]*mysql.Backend) error
}

// handsOver reports whether the backends that leave a compute group first hand
// over their work. When the whole group stops, no backend can take it over, and
// Doris never ends the decommission.
func handsOver(ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) bool {
	return ddc.Spec.EnableDecommission && ptr.Deref(cg.Replicas, 1) != 0
}

// cannotAskDoris is why a scale-in stops, whether or not backends hand over.
const cannotAskDoris = "the Operator cannot ask Doris about its backends"

// reconcileDecommissionScaleDown owns replica changes while decommission is
// enabled. Metadata-only patches leave the running pod template untouched. It
// returns true while a scale-in goes on. Then the other changes wait for its end.
// With a ChangeHeld error the scale-in cannot go on now. Then only the count
// stays, because another change may be what helps.
func (dcgs *DisaggregatedComputeGroupsController) reconcileDecommissionScaleDown(ctx context.Context, st, est *appv1.StatefulSet, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) (bool, error) {
	raw := est.Annotations[decommissionActionAnnotation]
	want, current := *st.Spec.Replicas, *est.Spec.Replicas
	// Without a scale-in, only look for backends that Doris has retired.
	look := raw == "" && want == current
	if raw == "" && (!handsOver(cluster, cg) || want > current) || look && !dcgs.mayHaveRetired(est) {
		return false, nil
	}
	var cgStatus *dv1.ComputeGroupStatus
	for i := range cluster.Status.ComputeGroupStatuses {
		if cluster.Status.ComputeGroupStatuses[i].UniqueId == cg.UniqueId {
			cgStatus = &cluster.Status.ComputeGroupStatuses[i]
			break
		}
	}
	if cgStatus == nil {
		return true, errors.New("compute group status is missing during decommission")
	}
	var action decommissionAction
	if raw == "" {
		action = decommissionAction{Source: "Manual", FromReplicas: current, Replicas: want}
	} else if err := json.Unmarshal([]byte(raw), &action); err != nil {
		return true, errors.New("invalid decommission action annotation")
	} else if pool := scaling.Find(cluster.Status.Elasticity, "cg/"+cg.UniqueId); action.Source == "Auto" && pool != nil && pool.Action != nil && pool.Action.ID == action.ActionID {
		return false, nil // The autoscaling step goes on with it.
	}
	hold := func(problem string, err error) (bool, error) {
		if look {
			klog.Warningf("compute group %s: cannot look for retired backends, because %s: %v", est.Name, problem, err)
			dcgs.nextLook.Store(est.UID, time.Now().Add(time.Minute))
			return false, nil
		}
		if action.Rejoin {
			st.Spec.Replicas = ptr.To(action.FromReplicas)
			return true, sc.NewChangeHeld(fmt.Sprintf("Doris has retired backends that %s needs, and they cannot join again now, because %s", est.Name, problem), err)
		}
		return true, sc.HoldScaleIn(est, st, problem, err)
	}

	if cgStatus.ComputeGroupId == "" {
		cgStatus.ComputeGroupId = action.ComputeGroupID
	}
	if cgStatus.ComputeGroupId == "" {
		if err := dcgs.findComputeGroupId(ctx, cluster, est, cgStatus); err != nil {
			return hold(cannotAskDoris, err)
		}
		if cgStatus.ComputeGroupId == "" {
			// No backend of this group has joined Doris, so none has work to hand over.
			return true, dcgs.finishDecommissionAction(ctx, est, want)
		}
	}
	if raw != "" {
		if err := action.validate(action.Replicas, action.FromReplicas, cgStatus.ComputeGroupId); err != nil {
			return true, err
		}
		cgStatus.Phase = dv1.Decommissioning
		if action.Rejoin && want != action.Replicas && !slices.ContainsFunc(action.Targets, func(t decommissionTarget) bool { return t.Phase == decommissionDropping }) {
			// The user wants another count now, and no target has left Doris yet.
			return true, dcgs.finishDecommissionAction(ctx, est, action.FromReplicas)
		}
		if current != action.FromReplicas {
			// Somebody scaled the StatefulSet by hand.
			before := est.DeepCopy()
			est.Spec.Replicas = ptr.To(action.FromReplicas)
			if err := dcgs.K8sclient.Patch(ctx, est, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return true, err
			}
		}
	}

	sqlClient, err := dcgs.getMasterSqlClient(ctx, cluster)
	if err != nil {
		return hold(cannotAskDoris, err)
	}
	defer sqlClient.Close()
	backends, err := sqlClient.GetBackendsByComputeGroupId(cgStatus.ComputeGroupId)
	if err != nil {
		return hold(cannotAskDoris, err)
	}
	const cannotRead = "the Operator cannot read the state of its backends"
	if raw == "" {
		action.ComputeGroupID = cgStatus.ComputeGroupId
		if action.CloudUniqueID, err = dcgs.cloudUniqueID(cluster, backends); err != nil {
			return hold(cannotRead, err)
		}
	}
	snapshot, err := dcgs.decommissionSnapshot(ctx, cluster, cg, &action, sqlClient, backends)
	if err != nil {
		return hold(cannotRead, err)
	}
	save := func() error { return dcgs.saveDecommissionAction(ctx, est, &action) }
	if raw == "" {
		if look || !snapshot.running(want) {
			// In a scale-in, one that stays must take over the work.
			action.rejoin(snapshot)
		}
		if action.Rejoin {
			dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.RetiredBackendRejoins),
				"Doris has retired backends that compute group %s needs: %s. The Operator removes them from Doris and restarts their Pods, so that they join again", cg.UniqueId, action.pods(est.Name))
		} else if look {
			dcgs.nextLook.Store(est.UID, time.Now().Add(math.MaxInt64)) // From now on, only an administrator retires a backend.
			return false, nil
		}
		for ordinal := current - 1; ordinal >= want && !action.Rejoin; ordinal-- {
			action.Targets = append(action.Targets, decommissionTarget{Ordinal: ordinal, Phase: decommissionPrepared})
		}
		// Observe and persist the identities of this CR's targets before SQL.
		for i := range action.Targets {
			if err := bindDecommissionTarget(&action.Targets[i], snapshot); err != nil {
				return hold("the Operator cannot identify its backends", err)
			}
		}
		cgStatus.Phase = dv1.Decommissioning
		return true, save()
	}

	now := time.Now()
	if !action.Rejoin {
		dcgs.warnOfRetiringRetained(cluster, cg, &action, snapshot)
		allowed := want
		if !handsOver(cluster, cg) {
			allowed = action.FromReplicas // Finish what Doris has begun, and leave the rest to the other way.
		}
		replicas := action.reachable(allowed, snapshot, now)
		if replicas == action.FromReplicas {
			cgStatus.Phase = dv1.Reconciling
			return false, dcgs.finishDecommissionAction(ctx, est, replicas)
		}
		if want > replicas && snapshot.Nodes[replicas].Status != ms.Running {
			dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.ScaleInFinishesFirst),
				"Doris cannot take back the decommission of a backend. Compute group %s first finishes its scale-in to %d replicas, and then gets %d", cg.UniqueId, replicas, want)
		}
		if replicas != action.Replicas {
			action.Replicas, action.Targets = replicas, action.Targets[:action.FromReplicas-replicas]
			if err := save(); err != nil {
				return true, err
			}
		}
	}
	if err := action.waitsForPod(est.Name, snapshot); err != nil {
		return hold("Doris needs a running backend to take over the work", err)
	}
	done, err := advanceDecommission(&action, snapshot, now, sqlClient, save)
	if condition.Transient(err) {
		return true, err // Not a problem of Doris: the StatefulSet has changed since it was read.
	}
	if err != nil {
		return hold("Doris has not decommissioned a backend", err)
	}
	if !done {
		if problem, err := action.waitsForDoris(est.Name, snapshot, now); err != nil {
			return hold(problem, err)
		}
		return true, nil
	}
	if action.Rejoin {
		if done, err := dcgs.restartRetired(ctx, est, &action, snapshot, save); err != nil || !done {
			return true, err
		}
		return true, dcgs.finishDecommissionAction(ctx, est, action.FromReplicas)
	}
	if err := dcgs.finishDecommissionAction(ctx, est, action.Replicas); err != nil {
		return true, err
	}
	cgStatus.Phase = dv1.Scaling
	return true, nil
}

// cloudUniqueID returns an id that the meta service accepts for this cluster.
func (dcgs *DisaggregatedComputeGroupsController) cloudUniqueID(cluster *dv1.DorisDisaggregatedCluster, backends []*mysql.Backend) (string, error) {
	for _, backend := range backends {
		var tag struct {
			CloudUniqueID string `json:"cloud_unique_id"`
		}
		if err := json.Unmarshal([]byte(backend.Tag), &tag); err != nil {
			return "", err
		}
		if tag.CloudUniqueID != "" {
			return tag.CloudUniqueID, nil
		}
	}
	feConf, err := dcgs.GetConfigValuesFromConfigMaps(cluster.Namespace, resource.FE_RESOLVEKEY, cluster.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return "", err
	}
	if configured, ok := feConf["cloud_unique_id"]; ok {
		return fmt.Sprint(configured), nil
	}
	// A group can already be empty before a scale-down is requested. DDC
	// images use this degraded ID format for the operator's CLUSTER_ID.
	return fmt.Sprintf("1:%d:operator", cluster.GetInstanceHashId()), nil
}

// Manual SQL on retained nodes does not expand the operator's deletion range.
// Surface the discrepancy without cancelling or dropping those nodes.
func (dcgs *DisaggregatedComputeGroupsController) warnOfRetiringRetained(cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup, action *decommissionAction, snapshot *decommissionSnapshot) {
	retiringRetained := map[int32]bool{}
	for ordinal, node := range snapshot.Nodes {
		if ordinal < action.Replicas && (node.Status == ms.Decommissioning || node.Status == ms.Decommissioned) {
			retiringRetained[ordinal] = true
		}
	}
	for _, view := range snapshot.FEViews {
		for ordinal, backend := range view {
			if ordinal < action.Replicas && backend.SystemDecommissioned {
				retiringRetained[ordinal] = true
			}
		}
	}
	for ordinal := range retiringRetained {
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventWarning), "RetainedBackendDecommissioning", "Compute group %s backend ordinal %d is under decommission outside the requested scale-down range", cg.UniqueId, ordinal)
	}
}

// reachable returns the count that a scale-in ends with if the user allows more
// than it was started with. Doris cannot take back a decommission: a backend for
// which it has begun leaves, and with it all above it. The others can stay.
func (a *decommissionAction) reachable(allowed int32, snapshot *decommissionSnapshot, now time.Time) int32 {
	n := min(max(allowed, a.Replicas), a.FromReplicas)
	for _, target := range a.Targets {
		if target.Ordinal < n && target.begun(snapshot, now) {
			n = target.Ordinal
		}
	}
	return n
}

func (t *decommissionTarget) begun(snapshot *decommissionSnapshot, now time.Time) bool {
	node, inMS := snapshot.Nodes[t.Ordinal]
	backend := snapshot.Backends[t.Ordinal]
	if !inMS && backend == nil {
		return t.Phase != decommissionPrepared // Otherwise it has never joined.
	}
	return node.Status != ms.Running || backend != nil && backend.SystemDecommissioned || t.unclear(snapshot, now)
}

// unclear reports whether a statement was sent so recently that it can still
// take effect.
func (t *decommissionTarget) unclear(snapshot *decommissionSnapshot, now time.Time) bool {
	return t.Phase == decommissionSubmitted && t.SubmittedAt != nil && now.Before(t.SubmittedAt.Add(snapshot.SyncWait))
}

func (t *decommissionTarget) refusal(snapshot *decommissionSnapshot) error {
	return fmt.Errorf("the statement for %s failed, and is sent again after %s: %s", t.Host, snapshot.SyncWait, t.SubmitError)
}

func (t *decommissionTarget) overdue(now time.Time) bool {
	return t.SubmittedAt != nil && !now.Before(t.SubmittedAt.Add(handOverLimit))
}

// running reports whether a backend below an ordinal works in Doris.
func (s *decommissionSnapshot) running(end int32) bool {
	for ordinal, node := range s.Nodes {
		if ordinal < end && node.Status == ms.Running {
			return true
		}
	}
	return false
}

// waitsForPod returns the reason why no backend can take over the work of the
// targets, or nil.
func (a *decommissionAction) waitsForPod(sts string, snapshot *decommissionSnapshot) error {
	var reason error
	work := false
	for ordinal := range a.FromReplicas {
		status := snapshot.Nodes[ordinal].Status
		if slices.ContainsFunc(a.Targets, func(t decommissionTarget) bool { return t.Ordinal == ordinal }) && (!a.Rejoin || status != ms.Running) {
			work = work || status == ms.Running || status == ms.Decommissioning
			continue
		}
		if snapshot.Ready[ordinal] && status == ms.Running {
			return nil
		}
		if reason == nil {
			if reason = fmt.Errorf("Pod %s-%d is not ready", sts, ordinal); snapshot.Ready[ordinal] {
				reason = fmt.Errorf("Pod %s-%d is ready, but Doris does not use its backend", sts, ordinal)
			}
		}
	}
	if !work || a.alone(snapshot) {
		return nil
	}
	return reason
}

// waitsForDoris says why Doris has not finished a decommission after the time
// limit, or returns nil.
func (a *decommissionAction) waitsForDoris(sts string, snapshot *decommissionSnapshot, now time.Time) (string, error) {
	const moving = "Doris still moves the work of a backend"
	for _, target := range a.Targets {
		backend := snapshot.Backends[target.Ordinal]
		if backend == nil || target.CompletedAt != nil || !target.overdue(now) {
			continue
		}
		pod := fmt.Sprintf("Pod %s-%d", sts, target.Ordinal)
		if backend.TabletNum != 0 {
			return moving, condition.Wait(condition.ReasonWaitReplicas, fmt.Errorf("%s still has %d tablets after more than %s", pod, backend.TabletNum, handOverLimit))
		}
		if !idle(backend) {
			return moving, condition.Wait(condition.ReasonWaitReplicas, fmt.Errorf("%s has no tablets left, but loads that began before have not ended", pod))
		}
		// FE reports the end only once. Operator 26.0.1 could undo that by sending
		// the statement again.
		return "Doris does not report the end of a decommission", fmt.Errorf(`%s has no tablets left. If no load writes to it any more, remove it: ALTER SYSTEM DROPP BACKEND "%s:%d"`, pod, backend.Host, backend.HeartbeatPort)
	}
	return "", nil
}

// idle reports whether a backend has no tablets, and no loads that began before
// they were moved.
func idle(backend *mysql.Backend) bool {
	var status struct {
		IsActive bool `json:"isActive"`
	}
	return backend != nil && backend.TabletNum == 0 && (json.Unmarshal([]byte(backend.Status), &status) != nil || !status.IsActive)
}

// Remove the task and lower replicas atomically, after every MS and FE view
// confirms absence. A restart cannot lose progress before replicas are changed.
func (dcgs *DisaggregatedComputeGroupsController) finishDecommissionAction(ctx context.Context, est *appv1.StatefulSet, replicas int32) error {
	before := est.DeepCopy()
	delete(est.Annotations, decommissionActionAnnotation)
	est.Spec.Replicas = &replicas
	return dcgs.K8sclient.Patch(ctx, est, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (a *decommissionAction) validate(replicas, current int32, cgid string) error {
	if a.ComputeGroupID == "" || a.ComputeGroupID != cgid || a.CloudUniqueID == "" || a.InstanceID == "" || a.Replicas < 0 || !a.Rejoin && (a.FromReplicas <= a.Replicas || len(a.Targets) != int(a.FromReplicas-a.Replicas)) {
		return errors.New("invalid decommission task identity or replica range")
	}
	if replicas != a.Replicas || current != a.FromReplicas {
		return errors.New("replica target changed during decommission; restore the original target to finish the active task")
	}
	for i, target := range a.Targets {
		if !a.Rejoin && target.Ordinal != a.FromReplicas-1-int32(i) {
			return errors.New("invalid decommission target ordinal")
		}
		switch target.Phase {
		case decommissionPrepared, decommissionSubmitted, decommissionWaitFESync, decommissionDropping:
		default:
			return errors.New("invalid decommission target phase")
		}
	}
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) saveDecommissionAction(ctx context.Context, est *appv1.StatefulSet, action *decommissionAction) error {
	value, err := json.Marshal(action)
	if err != nil {
		return err
	}
	before := est.DeepCopy()
	if est.Annotations == nil {
		est.Annotations = map[string]string{}
	}
	est.Annotations[decommissionActionAnnotation] = string(value)
	return dcgs.K8sclient.Patch(ctx, est, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (dcgs *DisaggregatedComputeGroupsController) decommissionSnapshot(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup, action *decommissionAction, sqlClient *mysql.DB, backends []*mysql.Backend) (*decommissionSnapshot, error) {
	conf, err := dcgs.GetConfigValuesFromConfigMaps(cluster.Namespace, resource.MS_RESOLVEKEY, cluster.Spec.MetaService.ConfigMaps)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s.%s:%d", cluster.GetMSServiceName(), cluster.Namespace, resource.GetPort(conf, resource.BRPC_LISTEN_PORT))
	token := resource.DefaultMsToken
	if value, ok := conf[resource.DefaultMsTokenKey]; ok {
		token = fmt.Sprint(value)
	}
	msClient := ms.NewClient(endpoint, token)
	if action.InstanceID == "" {
		instanceID, err := msClient.GetInstanceID(ctx, action.CloudUniqueID)
		if err != nil {
			return nil, err
		}
		action.InstanceID = instanceID
		action.CloudUniqueID = "1:" + instanceID + ":operator"
	}
	remote, err := msClient.GetCluster(ctx, action.InstanceID, action.CloudUniqueID, action.ComputeGroupID)
	if err != nil {
		return nil, err
	}
	podOrdinals, ready := map[string]int32{}, map[int32]bool{}
	var pods corev1.PodList
	if err := dcgs.K8sclient.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(dcgs.newCGPodsSelector(cluster.Name, cg.UniqueId))); err != nil {
		return nil, err
	}
	stsName := cluster.GetCGStatefulsetName(cg)
	for _, pod := range pods.Items {
		ordinal, err := decommissionOrdinal(stsName, pod.Name, nil)
		if err != nil {
			return nil, err
		}
		if pod.Status.PodIP != "" {
			podOrdinals[pod.Status.PodIP] = ordinal
		}
		ready[ordinal] = sc.PodReadyForService(&pod)
	}
	snapshot := &decommissionSnapshot{Nodes: map[int32]ms.Node{}, Backends: map[int32]*mysql.Backend{}, Ready: ready}
	for _, node := range remote.Nodes {
		host := node.Host
		if host == "" {
			host = node.IP
		}
		ordinal, err := decommissionOrdinal(stsName, host, podOrdinals)
		if err != nil {
			return nil, err
		}
		if node.CloudUniqueID == "" || node.HeartbeatPort <= 0 {
			return nil, errors.New("MS node identity or heartbeat port is missing")
		}
		if _, exists := snapshot.Nodes[ordinal]; exists {
			return nil, errors.New("multiple MS nodes map to the same pod ordinal")
		}
		snapshot.Nodes[ordinal] = node
	}
	snapshot.Backends, err = indexDecommissionBackends(stsName, podOrdinals, backends)
	if err != nil {
		return nil, err
	}
	feConf, err := dcgs.GetConfigValuesFromConfigMaps(cluster.Namespace, resource.FE_RESOLVEKEY, cluster.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return nil, err
	}
	interval := 10 * time.Second
	if value, ok := feConf["cloud_cluster_check_interval_second"]; ok {
		seconds, err := strconv.Atoi(fmt.Sprint(value))
		if err != nil || seconds <= 0 || seconds > 86400 {
			return nil, errors.New("invalid cloud_cluster_check_interval_second")
		}
		if time.Duration(seconds)*time.Second > interval {
			interval = time.Duration(seconds) * time.Second
		}
	}
	// Allow two configured synchronization periods, and still verify FE state.
	snapshot.SyncWait = 2 * interval
	if action.Source != "Auto" {
		snapshot.FEViews = append(snapshot.FEViews, snapshot.Backends)
		return snapshot, nil
	}
	// Read every registered FE directly: a query through the Service or master
	// alone cannot prove that followers and observers have synchronized removal.
	frontends, err := sqlClient.ShowFrontends()
	if err != nil {
		return nil, err
	}
	masters := 0
	for _, fe := range frontends {
		if fe.IsMaster {
			masters++
		}
	}
	if masters != 1 {
		return nil, errors.New("missing or ambiguous FE master")
	}
	user, password, err := dcgs.GetManagementAdminUserAndPWD(ctx, cluster)
	if err != nil {
		return nil, err
	}
	tlsConfig, secretName := dcgs.DisaggregatedSubDefaultController.FindSecretTLSConfig(feConf, cluster)
	secret, err := k8s.GetSecret(ctx, dcgs.K8sclient, cluster.Namespace, secretName)
	if tlsConfig != nil && err != nil {
		return nil, err
	}
	for _, fe := range frontends {
		if !fe.Alive {
			return nil, scaling.Wait("WaitingForFESync", fmt.Errorf("waiting for FE %s to become alive and synchronize", fe.Host))
		}
		view := snapshot.Backends
		feDB := sqlClient
		if !fe.IsMaster {
			db, err := mysql.NewDorisSqlDB(mysql.DBConfig{User: user, Password: password, Host: fe.Host, Port: strconv.Itoa(fe.QueryPort), Database: "mysql", Timeout: 10 * time.Second}, tlsConfig, secret)
			if err != nil {
				return nil, fmt.Errorf("cannot observe FE %s: %w", fe.Host, err)
			}
			feDB = db
			nodes, queryErr := db.GetBackendsByComputeGroupId(action.ComputeGroupID)
			if queryErr != nil {
				db.Close()
				return nil, queryErr
			}
			view, err = indexDecommissionBackends(stsName, podOrdinals, nodes)
			if err != nil {
				db.Close()
				return nil, err
			}
		}
		actualInterval, configErr := frontendSyncInterval(feDB)
		if !fe.IsMaster {
			feDB.Close()
		}
		if configErr != nil {
			return nil, configErr
		}
		if 2*actualInterval > snapshot.SyncWait {
			snapshot.SyncWait = 2 * actualInterval
		}
		snapshot.FEViews = append(snapshot.FEViews, view)
	}
	return snapshot, nil
}

// Early 3.x keeps the interval in FeConstants and returns no matching row.
// Later versions expose it through FE config, including changes made via SQL.
func frontendSyncInterval(db *mysql.DB) (time.Duration, error) {
	var rows []struct {
		Value string `db:"Value"`
	}
	if err := db.USelect(&rows, "ADMIN SHOW FRONTEND CONFIG LIKE 'cloud_cluster_check_interval_second'"); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 10 * time.Second, nil
	}
	seconds, err := strconv.Atoi(rows[0].Value)
	if err != nil || seconds <= 0 || seconds > 86400 {
		return 0, errors.New("invalid FE synchronization interval")
	}
	return time.Duration(seconds) * time.Second, nil
}

func decommissionOrdinal(stsName, host string, podIPs map[string]int32) (int32, error) {
	if ordinal, ok := podIPs[host]; ok {
		return ordinal, nil
	}
	name := strings.Split(host, ".")[0]
	prefix := stsName + "-"
	if !strings.HasPrefix(name, prefix) {
		return 0, fmt.Errorf("cannot map backend host %q to StatefulSet %s", host, stsName)
	}
	ordinal, err := strconv.ParseInt(strings.TrimPrefix(name, prefix), 10, 32)
	if err != nil || ordinal < 0 {
		return 0, fmt.Errorf("invalid backend ordinal in host %q", host)
	}
	return int32(ordinal), nil
}

func indexDecommissionBackends(stsName string, podIPs map[string]int32, backends []*mysql.Backend) (map[int32]*mysql.Backend, error) {
	indexed := map[int32]*mysql.Backend{}
	for _, backend := range backends {
		ordinal, err := decommissionOrdinal(stsName, backend.Host, podIPs)
		if err != nil {
			return nil, err
		}
		if _, exists := indexed[ordinal]; exists {
			return nil, errors.New("multiple FE backends map to the same pod ordinal")
		}
		indexed[ordinal] = backend
	}
	return indexed, nil
}

func bindDecommissionTarget(target *decommissionTarget, snapshot *decommissionSnapshot) error {
	if node, ok := snapshot.Nodes[target.Ordinal]; ok {
		if target.CloudUniqueID != "" && target.CloudUniqueID != node.CloudUniqueID {
			return errors.New("MS target identity changed during decommission")
		}
		target.CloudUniqueID = node.CloudUniqueID
	}
	if backend := snapshot.Backends[target.Ordinal]; backend != nil {
		if backend.BackendID == "" || backend.HeartbeatPort <= 0 {
			return errors.New("FE target identity or heartbeat port is missing")
		}
		var tag struct {
			CloudUniqueID string `json:"cloud_unique_id"`
		}
		if backend.Tag != "" {
			if err := json.Unmarshal([]byte(backend.Tag), &tag); err != nil {
				return errors.New("invalid target backend tag")
			}
			if tag.CloudUniqueID != "" && target.CloudUniqueID != "" && tag.CloudUniqueID != target.CloudUniqueID {
				return errors.New("MS and FE target identities disagree")
			}
		}
		// Before 4.2.0, MS changes the state of a node by removing it and adding it again. An FE
		// that reads the nodes in between lists the same node under another ID afterwards.
		sameNode := tag.CloudUniqueID != "" && tag.CloudUniqueID == target.CloudUniqueID
		if target.BackendID != "" && target.BackendID != backend.BackendID && !sameNode {
			return errors.New("FE target identity changed during decommission")
		}
		if target.Host != "" && (target.Host != backend.Host || target.HeartbeatPort != backend.HeartbeatPort) {
			return errors.New("target endpoint changed during decommission")
		}
		target.BackendID, target.Host, target.HeartbeatPort = backend.BackendID, backend.Host, backend.HeartbeatPort
	}
	for _, view := range snapshot.FEViews {
		if backend := view[target.Ordinal]; backend != nil && target.BackendID != "" && backend.BackendID != target.BackendID {
			return errors.New("FE views disagree about the target backend identity")
		}
	}
	return nil
}

func advanceDecommission(action *decommissionAction, snapshot *decommissionSnapshot, now time.Time, sqlClient decommissionSQL, save func() error) (bool, error) {
	if len(snapshot.FEViews) == 0 || snapshot.SyncWait < 10*time.Second {
		return false, errors.New("FE observations and a synchronization interval are required before decommission")
	}
	allAbsent := true
	var refused error
	for i := range action.Targets {
		target := &action.Targets[i]
		node, inMS := snapshot.Nodes[target.Ordinal]
		if inMS && node.Status == ms.Running {
			if action.Rejoin {
				continue // It has joined again.
			}
			if target.Phase != decommissionPrepared && (target.CompletedAt != nil || target.CloudUniqueID != "" && target.CloudUniqueID != node.CloudUniqueID) {
				// The container started again after the backend had left Doris.
				*target = decommissionTarget{Ordinal: target.Ordinal, Phase: decommissionPrepared}
			}
		}
		if err := bindDecommissionTarget(target, snapshot); err != nil {
			return false, err
		}
		backend := snapshot.Backends[target.Ordinal]
		inFE, feSynchronized := false, true
		for _, view := range snapshot.FEViews {
			if be := view[target.Ordinal]; be != nil {
				inFE = true
				if !be.SystemDecommissioned {
					feSynchronized = false
				}
			}
		}
		if !inMS && !inFE && backend == nil {
			// Some MS versions implement state changes using a remove/add pair.
			// A single missing observation must not be mistaken for a durable DROP.
			if target.AbsentSince == nil {
				observedAt := metav1.NewTime(now.Truncate(time.Second).Add(time.Second))
				target.AbsentSince = &observedAt
				if err := save(); err != nil {
					return false, err
				}
				allAbsent = false
			} else if now.Before(target.AbsentSince.Add(snapshot.SyncWait)) {
				allAbsent = false
			}
			continue
		}
		allAbsent = false
		if target.AbsentSince != nil {
			target.AbsentSince = nil
			if err := save(); err != nil {
				return false, err
			}
		}
		if !inMS {
			// MS may already have removed this node while FE still exposes it.
			// Wait for every FE; do not issue SQL against a stale FE-only entry.
			continue
		}
		status := node.Status
		if status == ms.Decommissioning && action.Rejoin && (action.alone(snapshot) || target.overdue(now) && idle(backend)) {
			// Doris never ends this decommission: no other backend can take over
			// the work, or FE has reported the end before, which it does only once.
			// The Pod keeps its disk, so nothing is lost if the backend leaves.
			status, feSynchronized = ms.Decommissioned, true
		}
		switch status {
		case ms.Running:
			if target.CompletedAt != nil || target.Phase == decommissionDropping {
				return false, errors.New("MS target returned to RUNNING after completion; refusing to drop it")
			}
			// In 3.x and early 4.0, manual SQL marks FE first and may leave MS RUNNING.
			manuallyStarted := backend != nil && backend.SystemDecommissioned
			for _, view := range snapshot.FEViews {
				if be := view[target.Ordinal]; be != nil && be.SystemDecommissioned {
					manuallyStarted = true
				}
			}
			// The statement had no effect if MS shows none after a while.
			lost := !manuallyStarted && target.Phase == decommissionSubmitted && target.SubmittedAt != nil && !target.unclear(snapshot, now)
			if !lost && (manuallyStarted || target.Phase == decommissionSubmitted) {
				if target.SubmitError != "" && !manuallyStarted {
					refused = target.refusal(snapshot)
				}
				if target.Phase != decommissionSubmitted || target.SubmittedAt == nil {
					target.Phase, target.SubmittedAt = decommissionSubmitted, ptr.To(metav1.NewTime(now))
					if err := save(); err != nil {
						return false, err
					}
				}
				continue
			}
			if backend == nil {
				continue
			} // Wait for registration to reach the master.
			target.Phase, target.SubmittedAt, target.SubmitError = decommissionSubmitted, ptr.To(metav1.NewTime(now)), ""
			if err := save(); err != nil {
				return false, err
			}
			if err := sqlClient.DecommissionBE([]*mysql.Backend{backend}); err != nil {
				target.SubmitError = strings.Join(strings.Fields(err.Error()), " ") // It can have several lines.
				refused = target.refusal(snapshot)
				if err := save(); err != nil {
					return false, err
				}
			}
		case ms.Decommissioning:
			if target.Phase == decommissionDropping {
				return false, errors.New("MS target regressed after DROP was requested")
			}
			if target.Phase != decommissionSubmitted || target.CompletedAt != nil || target.SubmittedAt == nil {
				target.Phase, target.CompletedAt = decommissionSubmitted, nil
				if target.SubmittedAt == nil {
					target.SubmittedAt = ptr.To(metav1.NewTime(now))
				}
				if err := save(); err != nil {
					return false, err
				}
			}
		case ms.Decommissioned:
			if target.CompletedAt == nil {
				completedAt := metav1.NewTime(now.Truncate(time.Second).Add(time.Second))
				target.CompletedAt = &completedAt
				target.Phase = decommissionWaitFESync
				if err := save(); err != nil {
					return false, err
				}
				continue
			}
			if now.Before(target.CompletedAt.Add(snapshot.SyncWait)) || !feSynchronized {
				continue
			}
			if backend == nil {
				continue
			} // MS still contains the node; no safe SQL endpoint yet.
			if target.Phase != decommissionDropping {
				target.Phase = decommissionDropping
				if err := save(); err != nil {
					return false, err
				}
			}
			// Retrying DROP is safe: the snapshot above still proves this exact node is
			// completed. Failures block replica changes and are verified on the next poll.
			if err := sqlClient.DropBE([]*mysql.Backend{backend}); err != nil {
				return false, fmt.Errorf("drop decommissioned backend %s failed: %w", backend.Host, err)
			}
		default:
			return false, fmt.Errorf("unknown MS state %q for ordinal %d", node.Status, target.Ordinal)
		}
	}
	return allAbsent, refused
}
