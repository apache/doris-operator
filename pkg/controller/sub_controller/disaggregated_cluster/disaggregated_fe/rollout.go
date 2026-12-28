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

package disaggregated_fe

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const feActionKey = resource.FrontendActionAnnotation

// These guides describe what the Operator leaves to the user.
const (
	guides       = "https://github.com/apache/doris-operator/blob/master/doc/operation/"
	noVolumeHelp = guides + "upgrade_order.md#fes-without-a-persistent-volume"
	roleHelp     = guides + "scale_up_down.md#change-the-role-of-an-fe"
)

// The UID is the durable boundary between selecting and waiting for rejoin.
// A successful delete never needs a second write to record its outcome.
type feAction struct {
	Pod       string    `json:"pod"`
	UID       types.UID `json:"uid"`
	Master    string    `json:"master"`
	ClusterID string    `json:"clusterId"`
	Start     string    `json:"start"`
	Journal   int64     `json:"journal"`
}

func (dfc *DisaggregatedFEController) reader() client.Reader {
	if dfc.APIReader != nil {
		return dfc.APIReader
	}
	return dfc.K8sclient
}

func waitFE(format string, args ...any) error {
	return condition.Wait(condition.ReasonWaitFERollout, fmt.Errorf(format, args...))
}

func blockFE(format string, args ...any) error {
	return condition.Block(condition.ReasonFERolloutBlocked, fmt.Errorf(format, args...))
}

func loadAction(sts *appsv1.StatefulSet) (*feAction, error) {
	raw, ok := sts.Annotations[feActionKey]
	if !ok {
		return nil, nil
	}
	a := &feAction{Journal: -1}
	if err := json.Unmarshal([]byte(raw), a); err != nil ||
		a.UID == "" || a.Pod == "" || a.Start == "" || a.ClusterID == "" ||
		a.Master == "" || a.Journal < 0 {
		return nil, blockFE("invalid %s annotation on %s, restore its last valid value", feActionKey, sts.Name)
	}
	return a, nil
}

func (a *feAction) annotate(sts *appsv1.StatefulSet) error {
	if a == nil {
		delete(sts.Annotations, feActionKey)
		return nil
	}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&sts.ObjectMeta, feActionKey, string(data))
	return nil
}

func (dfc *DisaggregatedFEController) saveAction(ctx context.Context, sts *appsv1.StatefulSet, a *feAction) error {
	next := sts.DeepCopy()
	if err := a.annotate(next); err != nil {
		return err
	}
	if err := dfc.K8sclient.Patch(ctx, next, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	return waitFE("rechecking FE rollout after recording progress")
}

func (dfc *DisaggregatedFEController) readFrontends(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, config map[string]interface{}) ([]*mysql.Frontend, error) {
	if dfc.showFrontends != nil {
		return dfc.showFrontends(ctx, ddc)
	}
	db, err := dfc.masterDB(ctx, ddc, config)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.ShowFrontends()
}

// persistentMetadata reports whether the metadata of an FE outlives its Pod. The
// volume can also hold a parent of metaPath.
func persistentMetadata(sts *appsv1.StatefulSet, metaPath string) bool {
	claims := resource.ClaimNames(sts.Spec.VolumeClaimTemplates)
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, m := range c.VolumeMounts {
			if !m.ReadOnly && slices.Contains(claims, m.Name) && resource.InsideAny(metaPath, []string{m.MountPath}) {
				return true
			}
		}
	}
	return false
}

// Re-read the real Pods for every decision. A matching label alone does
// not confer ownership, and a missing ordinal is never safe to skip.
func (dfc *DisaggregatedFEController) rolloutPods(ctx context.Context, sts *appsv1.StatefulSet) ([]*corev1.Pod, error) {
	var list corev1.PodList
	if err := dfc.reader().List(ctx, &list, client.InNamespace(sts.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	byName := map[string]*corev1.Pod{}
	for i := range list.Items {
		p := &list.Items[i]
		if metav1.IsControlledBy(p, sts) {
			byName[p.Name] = p
		}
	}
	if len(byName) != int(*sts.Spec.Replicas) {
		return nil, waitFE("waiting for exactly %d FE Pods", *sts.Spec.Replicas)
	}
	pods := make([]*corev1.Pod, 0, len(byName))
	for i := range *sts.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", sts.Name, i)
		pod := byName[name]
		if pod == nil || pod.UID == "" || !pod.DeletionTimestamp.IsZero() || pod.Labels[appsv1.ControllerRevisionHashLabelKey] == "" {
			return nil, waitFE("waiting for FE Pod %s and its revision", name)
		}
		pods = append(pods, pod)
	}
	return pods, nil
}

// keepCount returns desired with the FE count of live, for as long as a change of
// the count has to wait. Kubernetes must not pick the next FE of a group.
func keepCount(desired, live *appsv1.StatefulSet) *appsv1.StatefulSet {
	kept := desired.DeepCopy()
	kept.Spec.Replicas = live.Spec.Replicas
	if ptr.Deref(live.Spec.Replicas, 1) > 1 {
		kept.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	}
	return kept
}

// Return nil only when the ordinary StatefulSet and scale paths may run.
// A classified wait keeps the parent from pruning claims for queued scale-downs.
func (dfc *DisaggregatedFEController) reconcileRollout(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, desired, sts *appsv1.StatefulSet) error {
	_, active := sts.Annotations[feActionKey]
	if sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		if active {
			next := sts.DeepCopy()
			next.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			if err := dfc.K8sclient.Patch(ctx, next, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
			return waitFE("restoring FE OnDelete strategy")
		}
		return nil
	}
	if sts.Spec.Replicas == nil || sts.Spec.Selector == nil {
		return blockFE("missing FE StatefulSet replicas or selector")
	}
	if !active && sts.Status.UpdateRevision == "" && sts.Status.Replicas == 0 {
		// Initial creation has no old revision to drain.
		return nil
	}
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return waitFE("waiting for the FE StatefulSet controller to observe its template")
	}
	// A rollout that an administrator halted waits for the next change.
	if !active && (sts.Status.UpdatedReplicas == *sts.Spec.Replicas || resource.RolloutPaused(sts)) {
		return nil
	}
	// The rollout goes on with the newest template, which can be the correction of
	// the one that it began with. Only the number of FEs waits for its end.
	dfc.RestrictConditionsEqual(desired, sts)
	if kept := keepCount(desired, sts); !resource.StatefulsetDeepEqualWithKey(kept, sts, v1.DisaggregatedSpecHashValueAnnotation, false) {
		if !active {
			return nil // the ordinary path applies it, even if a scale-in has to wait
		}
		if _, err := dfc.applyStatefulSet(ctx, kept, ddc); err != nil {
			return err
		}
		return waitFE("waiting for the FE StatefulSet controller to observe its template")
	}
	action, err := loadAction(sts)
	if err != nil {
		return err
	}
	pods, err := dfc.rolloutPods(ctx, sts)
	if err != nil {
		return err
	}
	rev := sts.Status.UpdateRevision
	outdated := false
	var current *corev1.Pod
	for _, p := range pods {
		if p.Labels[appsv1.ControllerRevisionHashLabelKey] != rev {
			outdated = true
		}
		if active && p.Name == action.Pod {
			current = p
		}
	}
	if !active && !outdated {
		return nil
	}
	if active && current == nil {
		return dfc.saveAction(ctx, sts, nil) // scaled in
	}
	config, err := dfc.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return err
	}
	metaPath := dfc.GetFEMetaPath(config)
	persistent := persistentMetadata(sts, metaPath)
	// An FE that a scale-in removes does not have to start again.
	staying := pods[:min(len(pods), int(*desired.Spec.Replicas))]
	if p := brokenFE(staying, rev, persistent); p != nil {
		return dfc.removePod(ctx, ddc, sts, p)
	}
	if err := failedFE(staying, rev); err != nil {
		return err
	}
	waiting := unreadyFEs(staying)
	if *desired.Spec.Replicas != *sts.Spec.Replicas && len(waiting) == 0 && (!persistent || len(unreadyFEs(pods)) != 0) {
		return nil // the rollout cannot go on before the number of FEs changes
	}
	if !persistent {
		return blockFE("the FE metadata (meta_dir = %s) is not on a persistent volume. An FE loses it with its Pod, and can then start a new, empty cluster. "+
			"The Operator therefore does not replace the FEs. Do not delete their Pods. For the steps of this change, see %s", metaPath, noVolumeHelp)
	}
	if len(waiting) != 0 {
		return waitFE("waiting for %s to be Ready", strings.Join(waiting, ", "))
	}
	rows, err := dfc.readFrontends(ctx, ddc, config)
	if err != nil {
		if held, ok := condition.From(err); ok && held.Reason == condition.ReasonManagementLoginFailed {
			return err
		}
		klog.Warningf("Cannot read FE membership for %s/%s: %v", ddc.Namespace, ddc.Name, err)
		return waitFE("cannot read SHOW FRONTENDS from the current master, check FE connectivity and credentials")
	}
	g, err := frontendGroup(pods, rows, sts.Spec.ServiceName, ddc.GetElectionNumber())
	if err != nil {
		if _, held := condition.From(err); held {
			if *desired.Spec.Replicas > *sts.Spec.Replicas {
				return nil // the new FEs can be the ones that have to vote
			}
			return err
		}
		return condition.Wait(condition.ReasonWaitFERollout, err)
	}
	return dfc.advanceRollout(ctx, ddc, sts, g, action, current)
}

func (dfc *DisaggregatedFEController) advanceRollout(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, sts *appsv1.StatefulSet, g *feGroup, a *feAction, current *corev1.Pod) error {
	rev := sts.Status.UpdateRevision
	next := g.next(rev)
	if a != nil {
		if a.ClusterID != g.master.row.ClusterId {
			return blockFE("FE cluster ID changed during rollout")
		}
		if current.UID != a.UID {
			// The original may have been replaced by an administrator, or
			// the controller may have restarted immediately after Delete.
			// If the template changed since, this Pod is selected again below.
			for _, m := range g.members {
				if m.pod.Name == a.Pod && (feStart(m.row) == a.Start || m.journal < a.Journal) {
					return waitFE("waiting for a new %s process to replay journal %d", a.Pod, a.Journal)
				}
			}
			if err := g.votersCaughtUp(a.Journal); err != nil {
				return condition.Wait(condition.ReasonWaitFERollout, err)
			}
		} else if next != nil && next.pod.UID == a.UID && g.master.pod.Name == a.Master && feStart(next.row) == a.Start {
			// This is a second, fresh master snapshot. Never delete on the
			// same reconcile that first picked this Pod or saw a new master.
			if next.row.Role == mysql.FE_FOLLOWER_ROLE {
				if err := g.votersCaughtUp(a.Journal); err != nil {
					return condition.Wait(condition.ReasonWaitFERollout, err)
				}
			}
			return dfc.deleteFE(ctx, ddc, sts, current, g)
		}
	}
	if next == nil {
		return dfc.saveAction(ctx, sts, nil)
	}
	return dfc.saveAction(ctx, sts, &feAction{
		Pod: next.pod.Name, UID: next.pod.UID, Master: g.master.pod.Name,
		Start: feStart(next.row), ClusterID: g.master.row.ClusterId, Journal: g.master.journal,
	})
}

func (dfc *DisaggregatedFEController) deleteFE(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, sts *appsv1.StatefulSet, pod *corev1.Pod, g *feGroup) error {
	// SQL may have taken several seconds. Abort if either resource has
	// changed, and let kubelet use the Pod's full termination grace.
	var live appsv1.StatefulSet
	if err := dfc.reader().Get(ctx, client.ObjectKeyFromObject(sts), &live); err != nil {
		return err
	}
	if live.ResourceVersion != sts.ResourceVersion || live.UID != sts.UID {
		return waitFE("FE StatefulSet changed, rechecking before deletion")
	}
	// A second disruption while the SQL request was in flight invalidates
	// the membership snapshot. A replacement can already be Ready.
	pods, err := dfc.rolloutPods(ctx, sts)
	if err != nil {
		return err
	}
	for i, p := range pods {
		if p.Name != pod.Name && (!sc.PodReadyForService(p) || p.UID != g.members[i].pod.UID) {
			return waitFE("FE Pod %s changed, rechecking before deletion", p.Name)
		}
	}
	return dfc.removePod(ctx, ddc, sts, pod)
}

func (dfc *DisaggregatedFEController) removePod(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, sts *appsv1.StatefulSet, pod *corev1.Pod) error {
	// The class may have been deleted since the template was published.
	if err := runtimeuser.AdmitPriorityClass(ctx, dfc.K8sclient, ddc, sts, sts); err != nil {
		return err
	}
	if err := dfc.K8sclient.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
		return err
	}
	dfc.K8srecorder.Eventf(ddc, corev1.EventTypeNormal, string(sc.GracefulPodDeleted), "Replacing FE %s on revision %s", pod.Name, sts.Status.UpdateRevision)
	return waitFE("waiting for replacement of %s", pod.Name)
}

type feProcess int

const (
	feNew      feProcess = iota // it has not run in this Pod, so there is no metadata yet without a volume
	feDown                      // it does not run
	feStarting                  // it runs, but its port has never opened
	feUp                        // it can vote, even if it is not Ready
)

// backoffReset is how long a container has to run until kubelet starts it again
// without a delay.
const backoffReset = 10 * time.Minute

// processOf tells the state of the FE process of a Pod. One that exits for the first
// time or after a long run is starting, because kubelet starts it again at once. A
// master exits like this when it loses the majority.
func processOf(pod *corev1.Pod) feProcess {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		exit := c.State.Terminated
		switch {
		case c.State.Running != nil && ptr.Deref(c.Started, true):
			return feUp
		case c.State.Running != nil,
			exit != nil && (c.RestartCount == 0 || exit.StartedAt.Unix() > 0 && exit.FinishedAt.Sub(exit.StartedAt.Time) > backoffReset):
			return feStarting
		case exit != nil, c.RestartCount != 0, c.LastTerminationState.Terminated != nil:
			return feDown
		}
	}
	if pod.Status.Phase == corev1.PodPending {
		return feNew
	}
	return feDown
}

func outdatedFE(pod *corev1.Pod, revision string) bool {
	return pod.Labels[appsv1.ControllerRevisionHashLabelKey] != revision
}

func unreadyFEs(pods []*corev1.Pod) []string {
	var names []string
	for _, p := range pods {
		if !sc.PodReadyForService(p) {
			names = append(names, p.Name)
		}
	}
	return names
}

// brokenFE returns the outdated FE to replace although not every FE is Ready, as
// after the correction of a template with which FEs failed. An FE that is down does
// not vote. All of these go first, without waiting for each other, because they can
// need each other for a majority. An FE that runs can vote without being Ready, so
// it goes only when no other FE is on its way up. Without a persistent volume, only
// an FE that has never run can go.
func brokenFE(pods []*corev1.Pod, revision string, persistent bool) *corev1.Pod {
	var running *corev1.Pod
	starting := false
	for _, p := range slices.Backward(pods) {
		if sc.PodReadyForService(p) {
			continue
		}
		process := processOf(p)
		switch {
		case process == feStarting || !outdatedFE(p, revision):
			starting = true
		case process == feNew || process == feDown && persistent:
			return p
		case running == nil:
			running = p
		}
	}
	if starting || !persistent {
		return nil
	}
	return running
}

// failedFE returns an error for an FE that cannot start with the newest template.
func failedFE(pods []*corev1.Pod, revision string) error {
	for _, p := range pods {
		if reason := runtimeuser.StuckPodReason(p); reason != "" && !outdatedFE(p, revision) {
			return blockFE("%s does not start: %s. The rollout goes on when it starts, or when you correct feSpec or its ConfigMaps. The other FEs keep running until then",
				p.Name, strings.TrimSuffix(strings.TrimPrefix(reason, "is "), "."))
		}
	}
	return nil
}
