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

package sub_controller

import (
	"fmt"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const volumeExpansion = condition.VolumeExpansion

type expansionState int

const (
	expanded expansionState = iota + 1
	expanding
	filesystemPending
	// expansionRetried is an attempt that failed and that Kubernetes repeats.
	expansionRetried
	expansionFailed
	expansionBlocked
)

// ExpansionReport belongs to one reconcile. Components are visited serially.
// A pending filesystem resize must not prevent the Pod that mounts it from starting.
type ExpansionReport struct {
	state   expansionState
	message string
	// deferred names retained claims of absent members that are smaller than
	// the configured size. They grow when their member returns.
	deferred []string
}

// Collect combines explicit workload results without storing mutable state in
// a context or a long-lived controller. A nil collector discards observations.
func (r *ExpansionReport) Collect(result ExpansionReport, err error) error {
	r.record(result.state, result.message)
	if r != nil {
		r.deferred = append(r.deferred, result.deferred...)
	}
	return err
}

func (r *ExpansionReport) record(state expansionState, message string) {
	if r != nil && state > r.state {
		r.state, r.message = state, message
	}
}

func (r *ExpansionReport) blocked(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	r.record(expansionBlocked, err.Error())
	return condition.Block(condition.ReasonExpansionBlocked, err)
}

// invalid reports a volume configuration that the cluster controller cannot
// apply, such as a changed claim template. VolumeExpansion still reports
// ExpansionBlocked; Reconciled names the configuration problem.
func (r *ExpansionReport) invalid(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	r.record(expansionBlocked, err.Error())
	return condition.Block(condition.ReasonInvalidConfiguration, err)
}

// retainedNote names retained claims that are smaller than the configured
// size because their member is absent.
func (r *ExpansionReport) retainedNote() string {
	if len(r.deferred) == 0 {
		return ""
	}
	return ". Retained claims of absent members keep their size until the member returns: " + firstNames(r.deferred)
}

// firstNames lists at most three names, so that a message stays short.
func firstNames(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
}

func (r *ExpansionReport) observe(pvc *core.PersistentVolumeClaim, target resource.Quantity) {
	actual := pvc.Status.Capacity[core.ResourceStorage]
	msg := fmt.Sprintf("PVC %s requests %s, reported capacity %s", pvc.Name, target.String(), actual.String())
	state, nodeStep := expanded, false
	if actual.Cmp(target) < 0 || pvc.Status.Phase != core.ClaimBound {
		state = expanding
	}
	switch pvc.Status.AllocatedResourceStatuses[core.ResourceStorage] {
	case core.PersistentVolumeClaimControllerResizeInfeasible:
		state = expansionFailed
	case core.PersistentVolumeClaimNodeResizeInfeasible:
		state, nodeStep = expansionFailed, true
	case core.PersistentVolumeClaimNodeResizePending:
		state, nodeStep = filesystemPending, true
	case core.PersistentVolumeClaimControllerResizeInProgress:
		state = expanding
	case core.PersistentVolumeClaimNodeResizeInProgress:
		state, nodeStep = expanding, true
	}
	// An error condition alone does not mean that the expansion has failed. Kubernetes
	// repeats the attempt, and marks a size that the driver refuses as infeasible. For
	// example, a cloud disk cannot grow again for some minutes after an expansion.
	var problem string
	for _, c := range pvc.Status.Conditions {
		if c.Status != core.ConditionTrue {
			continue
		}
		switch c.Type {
		case core.PersistentVolumeClaimControllerResizeError:
			// The error of the storage system stays until the node has finished too.
			if !nodeStep {
				state, problem = max(state, expansionRetried), c.Message
			}
		case core.PersistentVolumeClaimNodeResizeError:
			state, problem = max(state, expansionRetried), c.Message
		case core.PersistentVolumeClaimFileSystemResizePending:
			state = max(state, filesystemPending)
		case core.PersistentVolumeClaimResizing:
			state = max(state, expanding)
		}
	}
	if problem != "" {
		problem = ": " + condition.Truncate(problem)
	}
	switch state {
	case filesystemPending:
		msg += ". Waiting for filesystem expansion. Check whether the driver requires a remount"
	case expansionRetried:
		msg += ". The last attempt failed, and Kubernetes will try again" + problem
	case expansionFailed:
		msg += ". Check PVC events and the CSI driver, which refuses the expansion" + problem
	}
	r.record(state, msg)
}

// Update reports the most actionable claim and polls only during an unfinished
// expansion. A reconcile that skipped a component cannot certify completion.
func (r *ExpansionReport) Update(conditions *[]metav1.Condition, generation int64, reconciled *metav1.Condition) time.Duration {
	if r.state <= expanded && (reconciled == nil || reconciled.Status != metav1.ConditionTrue) {
		if r.state != 0 || meta.FindStatusCondition(*conditions, volumeExpansion) != nil {
			meta.SetStatusCondition(conditions, metav1.Condition{Type: volumeExpansion, ObservedGeneration: generation, Status: metav1.ConditionUnknown, Reason: "ObservationIncomplete", Message: "Some workloads have not been checked. See Reconciled for details."})
		}
		return 0
	}
	if r.state == 0 {
		meta.RemoveStatusCondition(conditions, volumeExpansion)
		return 0
	}
	c := metav1.Condition{Type: volumeExpansion, ObservedGeneration: generation, Status: metav1.ConditionFalse, Message: r.message}
	poll := 10 * time.Second
	switch r.state {
	case expanded:
		// Only a completed expansion names retained claims. Other messages
		// name the one claim that needs attention.
		c.Status, c.Reason, poll = metav1.ConditionTrue, "Expanded", 0
		c.Message += r.retainedNote()
	case expanding:
		c.Reason = "Expanding"
	case filesystemPending:
		c.Reason = "FileSystemResizePending"
	case expansionRetried:
		// Kubernetes waits longer and longer between its attempts.
		c.Reason, poll = "Expanding", time.Minute
	case expansionFailed:
		c.Reason, poll = "ExpansionFailed", time.Minute
	case expansionBlocked:
		c.Reason, poll = condition.ReasonExpansionBlocked, time.Minute
	}
	meta.SetStatusCondition(conditions, c)
	return poll
}
