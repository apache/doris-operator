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
	"strconv"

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

// The UID is the durable boundary between selecting and waiting for rejoin.
// A successful delete never needs a second write to record its outcome.
type feAction struct {
	Pod       string    `json:"pod"`
	UID       types.UID `json:"uid"`
	Revision  string    `json:"revision"`
	Master    string    `json:"master"`
	ClusterID string    `json:"clusterId"`
	Start     string    `json:"start"`
	Journal   int64     `json:"journal"`
	// The failed replacement UID, or the removed UID if admission prevented creation.
	RetryUID types.UID `json:"retryUID,omitempty"`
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
		a.Master == "" || a.Journal < 0 || a.Revision == "" {
		return nil, blockFE("invalid %s annotation on %s, restore its last valid value", feActionKey, sts.Name)
	}
	if a.Revision != sts.Status.UpdateRevision && a.RetryUID == "" {
		return nil, blockFE("FE target revision changed unexpectedly during replacement of %s", a.Pod)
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

// Use the live topology, even when the user has queued a scale or election
// change. The metadata path may use a generated persistentVolumes claim name.
func rolloutTopology(sts *appsv1.StatefulSet, metaPath string) (int32, error) {
	var voters int64
	persistent := false
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, env := range c.Env {
			if env.Name == resource.ENV_FE_ELECT_NUMBER {
				voters, _ = strconv.ParseInt(env.Value, 10, 32)
			}
		}
		for _, m := range c.VolumeMounts {
			if m.MountPath != metaPath || m.ReadOnly {
				continue
			}
			for _, claim := range sts.Spec.VolumeClaimTemplates {
				if claim.Name == m.Name {
					persistent = true
				}
			}
		}
	}
	if !persistent {
		return 0, blockFE("automatic FE replacement requires a PVC mounted at meta_dir (%s)", metaPath)
	}
	if voters < 1 || voters == 2 || int32(voters) > *sts.Spec.Replicas {
		return 0, blockFE("cannot safely roll %d FEs with electionNumber=%d", *sts.Spec.Replicas, voters)
	}
	return int32(voters), nil
}

// Re-read the real Pods for every decision. A matching label alone does
// not confer ownership, and a missing ordinal is never safe to skip.
func (dfc *DisaggregatedFEController) rolloutPods(ctx context.Context, sts *appsv1.StatefulSet) ([]*corev1.Pod, error) {
	return dfc.rolloutPodsExcept(ctx, sts, "")
}

// The only allowed absence is the selected ordinal during a template repair.
// All deletion decisions still require the complete set.
func (dfc *DisaggregatedFEController) rolloutPodsExcept(ctx context.Context, sts *appsv1.StatefulSet, missing string) ([]*corev1.Pod, error) {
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
	expected := int(*sts.Spec.Replicas)
	if missing != "" {
		expected--
	}
	if len(byName) != expected {
		return nil, waitFE("waiting for exactly %d FE Pods", expected)
	}
	pods := make([]*corev1.Pod, 0, len(byName))
	for i := range *sts.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", sts.Name, i)
		if name == missing {
			continue
		}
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
	if !active {
		// A rollout that an administrator halted waits for the next change.
		if sts.Status.UpdatedReplicas == *sts.Spec.Replicas || resource.RolloutPaused(sts) {
			return nil
		}
		// No delete has been authorized yet. A template correction or
		// revert can resolve a blocked preflight without touching a Pod.
		// Only a change of the FE count alone waits for the rollout.
		dfc.RestrictConditionsEqual(desired, sts)
		if !resource.StatefulsetDeepEqualWithKey(keepCount(desired, sts), sts, v1.DisaggregatedSpecHashValueAnnotation, false) {
			return nil
		}
	}
	action, err := loadAction(sts)
	if err != nil {
		return err
	}
	pods, err := dfc.rolloutPods(ctx, sts)
	if err != nil {
		if action != nil && sts.Spec.Template.Spec.PriorityClassName != "" && desired.Spec.Template.Spec.PriorityClassName != sts.Spec.Template.Spec.PriorityClassName {
			return dfc.correctMissingPriority(ctx, ddc, sts, action, desired.Spec.Template.Spec.PriorityClassName)
		}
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
		return blockFE("selected FE is outside the StatefulSet")
	}
	// A class can disappear after selection. When the original Pod is
	// still present, discard only that selection before applying a correction.
	if active && current.UID == action.UID && desired.Spec.Template.Spec.PriorityClassName != sts.Spec.Template.Spec.PriorityClassName {
		return dfc.saveAction(ctx, sts, nil)
	}
	config, err := dfc.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return err
	}
	voters, err := rolloutTopology(sts, dfc.GetFEMetaPath(config))
	if err != nil {
		return err
	}
	for _, p := range pods {
		if !sc.PodReadyForService(p) && p != current {
			return waitFE("waiting for %s to be Ready", p.Name)
		}
	}
	if active && !sc.PodReadyForService(current) {
		return dfc.recoverReplacement(ctx, ddc, desired, sts, current, action, voters)
	}
	rows, err := dfc.readFrontends(ctx, ddc, config)
	if err != nil {
		if held, ok := condition.From(err); ok && held.Reason == condition.ReasonManagementLoginFailed {
			return err
		}
		klog.Warningf("Cannot read FE membership for %s/%s: %v", ddc.Namespace, ddc.Name, err)
		return waitFE("cannot read SHOW FRONTENDS from the current master, check FE connectivity and credentials")
	}
	g, err := frontendGroup(pods, rows, sts.Spec.ServiceName, voters)
	if err != nil {
		if _, held := condition.From(err); held {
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
			if current.Labels[appsv1.ControllerRevisionHashLabelKey] != rev && current.UID != a.RetryUID {
				return waitFE("waiting for %s on revision %s", a.Pod, rev)
			}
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
		Pod: next.pod.Name, UID: next.pod.UID, Revision: rev, Master: g.master.pod.Name,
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
		if p.Name != pod.Name && (!sc.PodReadyForService(p) || (g != nil && p.UID != g.members[i].pod.UID)) {
			return waitFE("FE Pod %s changed, rechecking before deletion", p.Name)
		}
	}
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

// A rejected replacement has no Pod UID to pass to recoverReplacement.
// Change only the priority on the live template. Preserve the selected
// ordinal's SQL and journal baseline and require a full rejoin before deletion.
func (dfc *DisaggregatedFEController) correctMissingPriority(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, sts *appsv1.StatefulSet, a *feAction, name string) error {
	others, err := dfc.rolloutPodsExcept(ctx, sts, a.Pod)
	if err != nil {
		return err
	}
	for _, other := range others {
		if !sc.PodReadyForService(other) {
			return waitFE("waiting for %s to be Ready", other.Name)
		}
	}
	next := sts.DeepCopy()
	next.Spec.Template.Spec.PriorityClassName = name
	if err := runtimeuser.AdmitPriorityClass(ctx, dfc.K8sclient, ddc, sts, next); err != nil {
		return err
	}
	// The removed UID identifies this retry until the new revision is observed.
	a.RetryUID = a.UID
	if err := a.annotate(next); err != nil {
		return err
	}
	if err := dfc.K8sclient.Patch(ctx, next, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	return waitFE("waiting for %s with the corrected priority class", a.Pod)
}

// A bad image cannot become Ready to complete the pinned rollout. Accept
// a correction for this ordinal only when its FE container is not running.
// Keep the original SQL baseline and record the failed UID before retrying.
func (dfc *DisaggregatedFEController) recoverReplacement(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, desired, sts *appsv1.StatefulSet, pod *corev1.Pod, a *feAction, voters int32) error {
	if pod.UID == a.UID || !failedReplacement(pod) {
		return waitFE("waiting for %s to be Ready", pod.Name)
	}
	if a.RetryUID == pod.UID && pod.Labels[appsv1.ControllerRevisionHashLabelKey] != sts.Status.UpdateRevision {
		return dfc.deleteFE(ctx, ddc, sts, pod, nil)
	}
	if ddc.GetElectionNumber() != voters {
		return blockFE("restore electionNumber=%d before correcting the failed FE template", voters)
	}
	desired.Spec.Replicas = sts.Spec.Replicas
	desired.Spec.UpdateStrategy = sts.Spec.UpdateStrategy
	dfc.RestrictConditionsEqual(desired, sts)
	if resource.StatefulsetDeepEqualWithKey(desired, sts, v1.DisaggregatedSpecHashValueAnnotation, false) {
		return blockFE("%s failed to start, correct or roll back the FE template", pod.Name)
	}
	a.RetryUID = pod.UID
	if err := a.annotate(desired); err != nil {
		return err
	}
	if _, err := dfc.applyStatefulSet(ctx, desired, ddc); err != nil {
		return err
	}
	return waitFE("waiting for corrected FE template for %s", pod.Name)
}

// Init containers such as check-volume-permissions also use the FE image.
// A failed sidecar alone must never trigger a restart of a running FE.
func failedReplacement(pod *corev1.Pod) bool {
	failed := func(cs corev1.ContainerStatus) bool {
		if cs.State.Waiting == nil {
			return false
		}
		switch cs.State.Waiting.Reason {
		case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError":
			return true
		}
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			if cs.State.Running != nil {
				return false
			}
			if failed(cs) {
				return true
			}
		}
	}
	if pod.Status.Phase == corev1.PodPending {
		for _, cs := range pod.Status.InitContainerStatuses {
			if failed(cs) {
				return true
			}
		}
	}
	return false
}
