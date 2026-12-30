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

// Package condition classifies the errors that stop the reconcile of a
// component, and describes them for the status conditions and events of
// DorisCluster and DorisDisaggregatedCluster.
package condition

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Condition types in the status of DorisCluster and DorisDisaggregatedCluster.
const (
	// Reconciled is True when the last reconcile applied the desired state of
	// every component. When it is False, the reason and message name what
	// stopped it.
	Reconciled = "Reconciled"
	// RolloutComplete reports whether the DDC workloads have finished
	// applying the requested templates and replica counts.
	RolloutComplete = "RolloutComplete"
	// VolumePermissionMigration is True while a PVC permission migration is
	// in progress, and False once every claim at the current ordinals is
	// verified or after the last migration ends. It is also False, with the
	// reason PodWaiting, when a Pod cannot use its claims without a migration.
	VolumePermissionMigration = "VolumePermissionMigration"
	// VolumeExpansion reports whether the claims of the current members
	// reached their configured size.
	VolumeExpansion = "VolumeExpansion"
)

// ReasonExpansionBlocked is the VolumeExpansion reason, and the Reconciled
// reason during a scale-out, of a storage change that the cluster controller
// refuses. While it lasts, the controller does not create members of the
// StatefulSet that the message names.
const ReasonExpansionBlocked = "ExpansionBlocked"

var statefulSetName = regexp.MustCompile(`[a-z0-9]([-a-z0-9]*[a-z0-9])?`)

// NamesStatefulSet reports whether a storage message names the StatefulSet
// itself or one of its claims, <template>-<statefulset>-<ordinal>.
func NamesStatefulSet(message, sts string) bool {
	if sts == "" || statefulSetName.FindString(sts) != sts {
		return false
	}
	name := regexp.QuoteMeta(sts)
	return regexp.MustCompile(`(StatefulSet ` + name + `|-` + name + `-[0-9]+)($|[^-a-z0-9])`).MatchString(message)
}

// Concerns reports whether a condition message that lists components as "label:
// text", in the order of the spec, matters to the component with this label. MS,
// FE and the cluster as a whole matter to every component. A BE, CN, Broker or
// compute group matters only to itself.
func Concerns(message, label string) bool {
	for _, other := range []string{"spec.beSpec", "spec.cnSpec", "spec.brokerSpec", "spec.computeGroups["} {
		if strings.HasPrefix(message, other) {
			// The end of a long message is missing.
			return strings.Contains(message, label+":") || strings.HasSuffix(message, "...")
		}
	}
	return true
}

// Reasons of the Reconciled condition. A blocking reason is also the reason
// of the Warning event recorded for it.
const (
	ReasonReconciled = "Reconciled"
	// ReasonImageIdentityPending is a normal wait for the Pod that reads the
	// UID and GID of an image.
	ReasonImageIdentityPending = "ImageIdentityPending"
	// ReasonImageIdentityBlocked means that the image identity probe cannot
	// finish, or that the identity of the previous image cannot be established.
	ReasonImageIdentityBlocked = "ImageIdentityBlocked"
	// ReasonVolumePermissionMigrationBlocked means that the PVC permission
	// migration rejects the requested change.
	ReasonVolumePermissionMigrationBlocked = "VolumePermissionMigrationBlocked"
	// ReasonWorkloadGroupHelperBlocked means that the Workload Group CPU helper
	// cannot be added or would not pass admission.
	ReasonWorkloadGroupHelperBlocked = "WorkloadGroupHelperBlocked"
	// ReasonInvalidConfiguration means that the Operator rejects the spec or
	// an annotation of the cluster.
	ReasonInvalidConfiguration = "InvalidConfiguration"
	// ReasonRuntimeConfigPersistenceBlocked means that runtime configuration
	// persistence cannot be prepared as requested.
	ReasonRuntimeConfigPersistenceBlocked = "RuntimeConfigPersistenceBlocked"
	ReasonManagementLoginFailed           = "ManagementLoginFailed"
	// ReasonWaitFEAvailable means the FE access Service has no ready address yet.
	ReasonWaitFEAvailable = "WaitFEAvailable"
	// ReasonWaitBackendUpgrade is a normal wait of an FE image update for the
	// backends to finish their update.
	ReasonWaitBackendUpgrade = "WaitBackendUpgrade"
	// ReasonWaitFERollout covers a disaggregated FE replacement or rejoin.
	ReasonWaitFERollout = "WaitFERollout"
	// ReasonFERolloutBlocked requires operator intervention before replacing another FE.
	ReasonFERolloutBlocked = "FERolloutBlocked"
	// ReasonComputeGroupRolloutBlocked means that a node that the rolling update of
	// a compute group has replaced does not stay up, so that the other nodes wait.
	ReasonComputeGroupRolloutBlocked = "ComputeGroupRolloutBlocked"
	// ReasonFQDNModeRequired means that the configuration of a component
	// would make its nodes identify themselves by Pod IP (IP mode) in a
	// cluster that must run in FQDN mode.
	ReasonFQDNModeRequired = "FQDNModeRequired"
	// ReasonAddressModeMismatch means that the fe.conf starts FE in FQDN mode
	// while the frontends are registered by IP.
	ReasonAddressModeMismatch = "AddressModeMismatch"
	// ReasonScaleInBlocked means that a smaller replica count would stop voting
	// FEs, or that the Operator cannot remove the nodes that leave from Doris.
	ReasonScaleInBlocked = "ScaleInBlocked"
	// ReasonWaitReplicas is a normal wait of a new replica count for the end of
	// an earlier change, such as a rolling update, or of a restart for a changed
	// configuration for a Pod that is not Ready.
	ReasonWaitReplicas = "WaitReplicas"
	// ReasonPVCDeleted means that a PVC was deleted while its Pod runs. The Pod
	// keeps the volume, and the data on it are lost when the Pod stops.
	ReasonPVCDeleted = "PVCDeleted"
	// ReasonReconcileFailed covers the other errors. Its message gives only
	// the error category; the Operator log has the error.
	ReasonReconcileFailed = "ReconcileFailed"
)

// Reasons of the VolumePermissionMigration condition.
const (
	ReasonMigrationInProgress = "InProgress"
	// ReasonMigrationPodWaiting means that a Pod of the migration revision
	// waits for something that does not resolve by itself, such as an image
	// pull failure, or that Doris cannot use the files on the claims of a Pod.
	ReasonMigrationPodWaiting = "PodWaiting"
	// ReasonMigrationVerified means that each claim at the current ordinals of
	// every migrating component is verified and no Pod waits. The attempt
	// keeps its repair initializer in the template until the next image
	// change, but the migration no longer holds back replica changes.
	ReasonMigrationVerified = "Verified"
	ReasonMigrationIdle     = "Idle"
)

// MaxMessageLength bounds a condition message.
const MaxMessageLength = 4096

// Error classifies an error that stops a component. A waiting error describes
// a normal step that finishes without a change, such as an image identity probe
// that has not completed yet. Any other Error needs a change to the cluster or
// its configuration.
type Error struct {
	Reason  string
	Waiting bool
	Err     error
}

func (e *Error) Error() string { return e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// Block marks err as a state that needs a change before the component can
// be reconciled.
func Block(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Reason: reason, Err: err}
}

// Wait marks err as a normal wait.
func Wait(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Reason: reason, Waiting: true, Err: err}
}

// From returns the outermost classification in the chain of err.
func From(err error) (*Error, bool) {
	var classified *Error
	if errors.As(err, &classified) {
		return classified, true
	}
	return nil, false
}

// Transient reports an error that a retry resolves without a change, such as
// an update conflict. It is not worth a status update.
func Transient(err error) bool {
	return apierrors.IsConflict(err) || errors.Is(err, context.Canceled)
}

// Message describes err for a condition or an event. The message of a
// classified error is the Operator's own text, except that an API error inside
// it is reduced to its reason and field names: the API can echo manifest
// values in its message. Rejections by admission or authorization are kept as
// they are, because they name the policy and the fields and are what users
// need to act on. An unclassified error is reduced to its category.
func Message(err error) string {
	if err == nil {
		return ""
	}
	if _, classified := From(err); !classified {
		reason := "see the Operator log"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			reason = "timed out; see the Operator log"
		default:
			var status apierrors.APIStatus
			if errors.As(err, &status) {
				reason = "API error " + apiReason(status) + "; see the Operator log"
			}
		}
		return "reconcile failed (" + reason + ")"
	}
	message := err.Error()
	visit(err, func(err error) {
		status, ok := err.(apierrors.APIStatus)
		if !ok || Rejected(err) {
			return
		}
		if text := err.Error(); text != "" {
			message = strings.ReplaceAll(message, text, "API error "+apiReason(status))
		}
	})
	return Truncate(message)
}

// Truncate bounds message to MaxMessageLength bytes on a character boundary.
func Truncate(message string) string {
	if len(message) <= MaxMessageLength {
		return message
	}
	const suffix = "..."
	end := MaxMessageLength - len(suffix)
	for end > 0 && !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end] + suffix
}

// Rejected reports an API error from admission or authorization, including
// a webhook or a ValidatingAdmissionPolicy that denies a request with another
// status code.
func Rejected(err error) bool {
	var status apierrors.APIStatus
	if apierrors.IsForbidden(err) {
		return true
	}
	if !errors.As(err, &status) {
		return false
	}
	message := status.Status().Message
	return strings.HasPrefix(message, "admission webhook ") || strings.Contains(message, ": ValidatingAdmissionPolicy '")
}

func apiReason(status apierrors.APIStatus) string {
	s := status.Status()
	result := string(s.Reason)
	if result == "" {
		result = "Unknown"
	}
	if s.Details != nil {
		var fields []string
		for _, cause := range s.Details.Causes {
			if cause.Field != "" {
				fields = append(fields, cause.Field)
			}
		}
		slices.Sort(fields)
		if fields = slices.Compact(fields); len(fields) != 0 {
			result += ": " + strings.Join(fields, ", ")
		}
	}
	return result
}

// visit calls fn for err and every error that it wraps.
func visit(err error, fn func(error)) {
	if err == nil {
		return
	}
	fn(err)
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		visit(wrapped.Unwrap(), fn)
	case interface{ Unwrap() []error }:
		for _, inner := range wrapped.Unwrap() {
			visit(inner, fn)
		}
	}
}
