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
	"slices"
	"strings"
	"sync"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// heldLogInterval is how long the Operator keeps quiet about a component
	// that keeps waiting or stays blocked for the same reason. It logs the
	// state again, and records its Warning event again, after this interval.
	heldLogInterval = k8s.EventRepeatWindow
	// heldWaitRequeue rechecks a component that waits for a normal step, such
	// as an image identity probe. A change of the probe Pod also triggers a
	// reconcile.
	heldWaitRequeue = 5 * time.Second
	// A blocked component is rechecked after a delay that doubles from
	// heldBlockRequeueMin to heldBlockRequeueMax while its state does not
	// change. A change of the cluster, its StatefulSets or its Pods triggers
	// a reconcile at once.
	heldBlockRequeueMin = 10 * time.Second
	heldBlockRequeueMax = 5 * time.Minute
	// heldStatesLimit bounds the remembered states before old ones are dropped.
	heldStatesLimit = 4096

	// migrationWaitingEvent is the reason of the Warning event for a PVC
	// permission migration that waits for a Pod that cannot start.
	migrationWaitingEvent = "VolumePermissionMigrationWaiting"
)

// componentResult is the outcome of one component in a reconcile.
type componentResult struct {
	// label names the component by its field in the spec, such as
	// spec.beSpec. It is empty for a step of the whole cluster.
	label string
	err   error
}

var componentLabels = map[string]string{
	"feController":                         "spec.feSpec",
	"beController":                         "spec.beSpec",
	"cnController":                         "spec.cnSpec",
	"brokerController":                     "spec.brokerSpec",
	"metaServiceController":                "spec.metaService",
	"disaggregatedFEController":            "spec.feSpec",
	"disaggregatedComputeGroupsController": "spec.computeGroups",
}

// componentLabel names the component of a sub-controller.
func componentLabel(controller string) string {
	if label, ok := componentLabels[controller]; ok {
		return label
	}
	return controller
}

// componentResults splits the error of a sub-controller that joins the
// errors of its components, such as the compute groups, into one result for
// each of them. Any other error is the result of the sub-controller.
func componentResults(controller string, err error) []componentResult {
	single := []componentResult{{componentLabel(controller), err}}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return single
	}
	var results []componentResult
	for _, inner := range joined.Unwrap() {
		component, ok := inner.(*sub_controller.ComponentError)
		if !ok {
			return single
		}
		results = append(results, componentResult{component.Label, component.Err})
	}
	return results
}

// componentRank orders the components in condition messages, so that the
// message does not depend on the order of the sub-controllers.
func componentRank(label string) int {
	if label == "" {
		return 0
	}
	for i, prefix := range []string{"spec.metaService", "spec.feSpec", "spec.beSpec", "spec.cnSpec", "spec.brokerSpec", "spec.computeGroups"} {
		if strings.HasPrefix(label, prefix) {
			return i + 1
		}
	}
	return 7
}

// heldError reports an error that holds a component without failing the
// reconcile: a normal wait or a blocking state. The reconcile continues with
// the other components and checks this one again later.
func heldError(err error) (*condition.Error, bool) {
	if classified, ok := condition.From(err); ok {
		return classified, true
	}
	if sub_controller.IsBackendUpgradePending(err) {
		return &condition.Error{Reason: condition.ReasonWaitBackendUpgrade, Waiting: true, Err: err}, true
	}
	return nil, false
}

// unfinishedComponents returns the labels of the components that did not
// apply their desired state: they wait, are blocked or failed. Such a
// component neither cleans up nor updates its status in this reconcile. An
// FE that waits for the backends to upgrade applied everything else, as
// before, and so did a component that only keeps its number of Pods, and a
// compute group whose rolling update has stopped at a node.
func unfinishedComponents(results []componentResult) map[string]bool {
	labels := make(map[string]bool)
	for _, r := range results {
		if r.err == nil || sub_controller.IsBackendUpgradePending(r.err) || sub_controller.IsScaleInHeld(r.err) {
			continue
		}
		if held, ok := condition.From(r.err); ok && held.Reason == condition.ReasonComputeGroupRolloutBlocked {
			continue
		}
		labels[r.label] = true
	}
	return labels
}

// failedCondition returns the Reconciled condition after a failure that
// follows the components, such as a pending cleanup. A transient failure,
// or a condition that already reports a component, keeps reconciled.
func failedCondition(reconciled *metav1.Condition, err error, generation int64) *metav1.Condition {
	if condition.Transient(err) || (reconciled != nil && reconciled.Status == metav1.ConditionFalse) {
		return reconciled
	}
	return &metav1.Condition{Type: condition.Reconciled, Status: metav1.ConditionFalse, Reason: condition.ReasonReconcileFailed,
		Message: condition.Message(err), ObservedGeneration: generation, LastTransitionTime: conditionTime()}
}

// failedResult returns the first result whose error fails the reconcile.
func failedResult(results []componentResult) error {
	for _, r := range results {
		if _, held := heldError(r.err); r.err != nil && !held {
			return r.err
		}
	}
	return nil
}

// runtimeConfigError classifies an error of runtime configuration
// persistence. A rejected configuration blocks the cluster, while an API
// error is retried.
func runtimeConfigError(err error) error {
	var status apierrors.APIStatus
	if _, ok := condition.From(err); ok || errors.As(err, &status) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return condition.Block(condition.ReasonRuntimeConfigPersistenceBlocked, err)
}

// heldStates remembers the state of each waiting or blocked component, so
// that an unchanged state is logged once per heldLogInterval and checked
// again after a growing delay.
type heldStates struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*heldState
}

type heldState struct {
	state   string
	logged  time.Time
	seen    time.Time
	repeats int
}

func heldKey(obj client.Object, label string) string {
	return string(obj.GetUID()) + "/" + obj.GetNamespace() + "/" + obj.GetName() + "/" + label
}

// observe records state for key. It reports whether the state is new or due
// to be logged again, and the delay before checking it again.
func (h *heldStates) observe(key, state string, waiting bool) (bool, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.now != nil {
		now = h.now()
	}
	if h.entries == nil {
		h.entries = make(map[string]*heldState)
	}
	log := false
	e, found := h.entries[key]
	if !found || e.state != state {
		if len(h.entries) >= heldStatesLimit {
			for k, old := range h.entries {
				if now.Sub(old.seen) >= heldLogInterval {
					delete(h.entries, k)
				}
			}
		}
		e = &heldState{state: state, logged: now}
		h.entries[key] = e
		log = true
	} else {
		e.repeats++
		if now.Sub(e.logged) >= heldLogInterval {
			e.logged, log = now, true
		}
	}
	e.seen = now
	if waiting {
		return log, heldWaitRequeue
	}
	return log, min(heldBlockRequeueMin<<min(e.repeats, 6), heldBlockRequeueMax)
}

// forget drops the states of key and of the components whose label starts
// with the label of key, such as the compute groups under spec.computeGroups.
func (h *heldStates) forget(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k := range h.entries {
		if k == key || strings.HasPrefix(k, key+"[") {
			delete(h.entries, k)
		}
	}
}

// forgetAbsent drops the states of the components of obj under the split
// labels, such as spec.computeGroups, that have no result. A sub-controller
// that splits its errors reports only its failed components.
func (h *heldStates) forgetAbsent(obj client.Object, results []componentResult) {
	present := make(map[string]bool)
	split := make(map[string]bool)
	for _, r := range results {
		present[r.label] = true
		if parent, _, ok := strings.Cut(r.label, "["); ok {
			split[parent] = true
		}
	}
	if len(split) == 0 {
		return
	}
	prefix := heldKey(obj, "")
	h.mu.Lock()
	defer h.mu.Unlock()
	for k := range h.entries {
		label, ok := strings.CutPrefix(k, prefix)
		if !ok || present[label] {
			continue
		}
		if parent, _, ok := strings.Cut(label, "["); ok && split[parent] {
			delete(h.entries, k)
		}
	}
}

// report describes the results of a reconcile. It logs a waiting or blocked
// component when its state changes, and again once per heldLogInterval while
// it lasts, and records a Warning event for a blocked one at the same times.
// It returns the Reconciled condition and the delay before the held
// components are checked again. The condition is nil when a transient error,
// such as an update conflict, leaves the outcome open.
func (h *heldStates) report(obj client.Object, recorder record.EventRecorder, results []componentResult) (*metav1.Condition, time.Duration) {
	results = slices.Clone(results)
	slices.SortStableFunc(results, func(a, b componentResult) int { return cmp.Compare(componentRank(a.label), componentRank(b.label)) })
	h.forgetAbsent(obj, results)
	cond := &metav1.Condition{Type: condition.Reconciled, Status: metav1.ConditionTrue, Reason: condition.ReasonReconciled,
		Message: "every component reconciled without an error", ObservedGeneration: obj.GetGeneration(), LastTransitionTime: conditionTime()}
	var messages []string
	var requeue time.Duration
	transient := false
	feBlocked := false
	severity := 0
	for _, r := range results {
		key := heldKey(obj, r.label)
		if r.err == nil {
			h.forget(key)
			continue
		}
		held, ok := heldError(r.err)
		if !ok && condition.Transient(r.err) {
			transient = true
			continue
		}
		reason, rank, message := condition.ReasonReconcileFailed, 2, condition.Message(r.err)
		if ok {
			// Describe the whole error: the classification is often wrapped
			// by context, such as the image, and followed by a way out.
			described := r.err
			if _, chained := condition.From(r.err); !chained {
				described = held
			}
			reason, rank, message = held.Reason, 3, condition.Message(described)
			if held.Waiting {
				rank = 1
			}
		}
		if r.label != "" && !strings.HasPrefix(message, r.label+": ") {
			message = r.label + ": " + message
		}
		messages = append(messages, message)
		if rank > severity {
			cond.Reason, severity = reason, rank
		}
		if !ok {
			// The caller logs and returns the errors that fail the reconcile.
			continue
		}
		log, after := h.observe(key, reason+"\n"+r.err.Error(), held.Waiting)
		// FE sorts before its dependents. Waiting for that same blocked FE
		// must not shorten its backoff. Independent work still retries normally.
		if r.label == "spec.feSpec" && !held.Waiting {
			feBlocked = true
		}
		dependsOnBlockedFE := feBlocked && reason == condition.ReasonWaitFEAvailable
		if !dependsOnBlockedFE && (requeue == 0 || after < requeue) {
			requeue = after
		}
		if !log {
			continue
		}
		component := r.label
		if component == "" {
			component = "cluster"
		}
		if held.Waiting {
			klog.Infof("%s/%s %s waits (%s): %s", obj.GetNamespace(), obj.GetName(), component, reason, r.err.Error())
			continue
		}
		klog.Warningf("%s/%s %s is blocked (%s): %s", obj.GetNamespace(), obj.GetName(), component, reason, r.err.Error())
		if recorder != nil {
			recorder.Event(obj, corev1.EventTypeWarning, reason, message)
		}
	}
	if transient {
		return nil, requeue
	}
	if len(messages) != 0 {
		cond.Status = metav1.ConditionFalse
		cond.Message = condition.Truncate(strings.Join(messages, "; "))
	}
	return cond, requeue
}

// migrationTarget is a StatefulSet of a cluster that can run a PVC
// permission migration.
type migrationTarget struct {
	label, statefulSet string
}

func dorisClusterMigrationTargets(dcr *dorisv1.DorisCluster) []migrationTarget {
	var targets []migrationTarget
	for _, c := range []struct {
		label      string
		configured bool
		component  dorisv1.ComponentType
	}{
		{"spec.feSpec", dcr.Spec.FeSpec != nil, dorisv1.Component_FE},
		{"spec.beSpec", dcr.Spec.BeSpec != nil, dorisv1.Component_BE},
		{"spec.cnSpec", dcr.Spec.CnSpec != nil, dorisv1.Component_CN},
		{"spec.brokerSpec", dcr.Spec.BrokerSpec != nil, dorisv1.Component_Broker},
	} {
		if c.configured {
			targets = append(targets, migrationTarget{c.label, dorisv1.GenerateComponentStatefulSetName(dcr, c.component)})
		}
	}
	return targets
}

func disaggregatedMigrationTargets(ddc *dv1.DorisDisaggregatedCluster) []migrationTarget {
	targets := []migrationTarget{{"spec.metaService", ddc.GetMSStatefulsetName()}, {"spec.feSpec", ddc.GetFEStatefulsetName()}}
	for i := range ddc.Spec.ComputeGroups {
		cg := &ddc.Spec.ComputeGroups[i]
		targets = append(targets, migrationTarget{fmt.Sprintf("spec.computeGroups[%s]", cg.UniqueId), ddc.GetCGStatefulsetName(cg)})
	}
	return targets
}

// migrationCondition returns the VolumePermissionMigration condition of a
// cluster, and records a Warning event for a migration that waits for a Pod
// that cannot start, or for a Pod that cannot use its claims without a
// migration. It returns nil when the condition stays as it is: neither was ever
// reported, or the progress could not be read.
func (h *heldStates) migrationCondition(ctx context.Context, c client.Client, recorder record.EventRecorder, obj client.Object,
	conditions []metav1.Condition, targets []migrationTarget) *metav1.Condition {
	var messages []string
	// migrating stays false while every reported migration has verified each
	// claim at the current ordinals and no Pod of its revision waits. The
	// attempt keeps its token and repair initializer in the template until the
	// next image change, but nothing is left to migrate, so the condition is
	// False and elastic steps may resume. A Pod that waits without a migration
	// does not hold back the other components either.
	waiting, migrating := false, false
	for _, t := range targets {
		key := heldKey(obj, "migration "+t.label)
		status, err := runtimeuser.ReadMigrationStatus(ctx, c, obj, t.statefulSet)
		if err != nil {
			klog.Infof("%s/%s read the PVC permission migration of %s: %s", obj.GetNamespace(), obj.GetName(), t.statefulSet, err.Error())
			return nil
		}
		if status == nil {
			h.forget(key)
			continue
		}
		message := t.label + ": PVC permission migration in progress"
		if !status.Migrating {
			message = t.label + ": Doris cannot use a PVC"
		} else if status.Claims != 0 {
			message = fmt.Sprintf("%s: %d of %d PVCs verified", t.label, status.Verified, status.Claims)
		}
		if status.Migrating && (status.Claims == 0 || status.Verified < status.Claims || len(status.Waiting) != 0) {
			migrating = true
		}
		if len(status.Waiting) == 0 {
			h.forget(key)
		} else {
			waiting = true
			message += "; " + strings.Join(status.Waiting, "; ")
			if log, _ := h.observe(key, message, false); log {
				klog.Warningf("%s/%s %s", obj.GetNamespace(), obj.GetName(), message)
				if recorder != nil {
					recorder.Event(obj, corev1.EventTypeWarning, migrationWaitingEvent, message)
				}
			}
		}
		messages = append(messages, message)
	}
	if len(messages) == 0 {
		if meta.FindStatusCondition(conditions, condition.VolumePermissionMigration) == nil {
			return nil
		}
		return &metav1.Condition{Type: condition.VolumePermissionMigration, Status: metav1.ConditionFalse, Reason: condition.ReasonMigrationIdle,
			Message: "no PVC permission migration is in progress", ObservedGeneration: obj.GetGeneration(), LastTransitionTime: conditionTime()}
	}
	state, reason := metav1.ConditionFalse, condition.ReasonMigrationVerified
	if migrating {
		state, reason = metav1.ConditionTrue, condition.ReasonMigrationInProgress
	}
	if waiting {
		reason = condition.ReasonMigrationPodWaiting
	}
	return &metav1.Condition{Type: condition.VolumePermissionMigration, Status: state, Reason: reason,
		Message: condition.Truncate(strings.Join(messages, "; ")), ObservedGeneration: obj.GetGeneration(), LastTransitionTime: conditionTime()}
}

// conditionTime is the transition time of a changed condition. The API keeps
// whole seconds, so the status that a reconcile writes compares equal to the
// one that it reads back.
func conditionTime() metav1.Time {
	return metav1.NewTime(time.Now().Truncate(time.Second))
}

// setConditions sets the conditions that are not nil.
func setConditions(conditions *[]metav1.Condition, updates ...*metav1.Condition) {
	for _, update := range updates {
		if update != nil {
			meta.SetStatusCondition(conditions, *update)
		}
	}
}

// requeueSoonest makes result requeue no later than after, when after is set.
func requeueSoonest(result ctrl.Result, after time.Duration) ctrl.Result {
	if after > 0 && (result.RequeueAfter == 0 || after < result.RequeueAfter) {
		result.RequeueAfter = after
	}
	return result
}
