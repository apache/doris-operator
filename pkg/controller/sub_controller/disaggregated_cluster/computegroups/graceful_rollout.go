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
	"sort"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// stopBEGraceCommand is the command to trigger graceful BE shutdown.
	// $DORIS_HOME for disaggregated BE is /opt/apache-doris/be
	stopBEGraceCommand = "/opt/apache-doris/be/bin/stop_be.sh"
	stopBEGraceArg     = "--grace"

	// stopBEGraceOutputPath keeps the output of the background stop_be.sh --grace.
	stopBEGraceOutputPath = gracefulRuntimeMountPath + "/stop_be.out"

	// stopBEGraceEarlyExitSeconds is how long the drain trigger waits for
	// stop_be.sh --grace to fail early, for example because the BE is not running.
	stopBEGraceEarlyExitSeconds = 2

	// execTimeout is the timeout for the exec call itself (not the drain).
	execTimeout = 30 * time.Second

	// drainPollInterval is how often we check if the container has exited during drain.
	drainPollInterval = 5 * time.Second

	// beMainContainerName is the name of the disaggregated BE main container.
	beMainContainerName = "compute"

	// gracefulActionAnnotation stores the rollout state on the StatefulSet.
	// CR status alone is not safe here because old CRDs prune unknown status fields.
	gracefulActionAnnotation = resource.ComputeGroupActionAnnotation

	// waitPodReadyTimeoutFactor bounds how long we wait for the replacement pod
	// to show up as Ready before surfacing a timeout warning and extending the wait.
	waitPodReadyTimeoutFactor = 2

	// waitBEAliveTimeoutFactor bounds how long we wait for FE to observe a replacement BE
	// after the replacement pod is already Ready.
	waitBEAliveTimeoutFactor = 2

	// beTerminatingSentinelPath is written into the current pod before graceful drain so
	// a kubelet-triggered container restart inside the same terminating pod exits immediately.
	beTerminatingSentinelPath = gracefulRuntimeMountPath + "/terminating"

	// requiredStableBackendObservations is the minimum number of consecutive WaitBEAlive
	// polls that must observe the same new backend generation before rollout advances.
	requiredStableBackendObservations int32 = 2
)

var execInPod = k8s.ExecInPod

var errBackendNotFound = errors.New("backend not found")

// startBEGraceScript starts stop_be.sh --grace in the background and returns
// without waiting for the drain, which usually takes longer than any exec
// timeout; handleWaitDrain watches the container instead. The background
// process appends to a file, so the exec stream closes when the script exits,
// and it ignores SIGHUP like nohup. If stop_be.sh exits within
// earlyExitSeconds, the script returns its exit code and output, so a drain
// that could not start is still reported.
func startBEGraceScript(command, outputPath string, earlyExitSeconds int) string {
	return fmt.Sprintf(`out=%[2]s
if ! (: >"$out") 2>/dev/null; then out=/dev/null; fi
trap '' HUP
%[1]s %[3]s >>"$out" 2>&1 </dev/null &
pid=$!
sleep %[4]d
if kill -0 "$pid" 2>/dev/null; then
  cat "$out"
  exit 0
fi
wait "$pid"
rc=$?
cat "$out"
exit "$rc"
`, command, outputPath, stopBEGraceArg, earlyExitSeconds)
}

// execOutputSummary returns the end of an exec's output for an event message.
func execOutputSummary(stdout, stderr string) string {
	const maxRunes = 256
	out := []rune(strings.TrimSpace(strings.TrimSpace(stdout) + "\n" + strings.TrimSpace(stderr)))
	if len(out) > maxRunes {
		return "..." + string(out[len(out)-maxRunes:])
	}
	return string(out)
}

// gracefulRolloutReconcile is the entry point for graceful two-phase restart/shutdown.
// It returns true if the caller should skip normal StatefulSet apply (because graceful action is in progress).
func (dcgs *DisaggregatedComputeGroupsController) gracefulRolloutReconcile(
	ctx context.Context,
	restConfig *rest.Config,
	st *appv1.StatefulSet,
	est *appv1.StatefulSet,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
) (skipApply bool, err error) {
	cgStatus.GracefulAction = nil

	// Determine what graceful action is needed.
	action := dcgs.detectGracefulAction(st, est, cgStatus)
	storedAction, err := getGracefulAction(est)
	if err != nil {
		return true, err
	}
	if action == nil && storedAction == nil {
		// No graceful action needed or in progress.
		return false, nil
	}

	if storedAction != nil && storedAction.Type == dv1.GracefulActionScaleDown {
		requestedReplicas := *st.Spec.Replicas
		currentReplicas := *est.Spec.Replicas
		if storedAction.DesiredReplicas == nil || *storedAction.DesiredReplicas != requestedReplicas {
			klog.Infof("gracefulRolloutReconcile: updating scale-down target for cg=%s to %d", cg.UniqueId, requestedReplicas)
			storedAction.DesiredReplicas = &requestedReplicas
		}
		if requestedReplicas >= currentReplicas && !gracefulScaleDownPodStarted(storedAction) {
			klog.Infof("gracefulRolloutReconcile: cancelling scale-down for cg=%s because requested replicas=%d current replicas=%d",
				cg.UniqueId, requestedReplicas, currentReplicas)
			cgStatus.Phase = dv1.Reconciling
			if err := dcgs.finalizeGracefulAction(ctx, st); err != nil {
				return true, err
			}
			return false, nil
		}
	}

	// If we have a new action and no existing action, store the action first.
	// For rolling updates this lets the new StatefulSet template be applied with
	// OnDelete before any pod is deleted.
	if action != nil && storedAction == nil {
		supported, reason := dcgs.supportsTerminatingSentinel(ctx, restConfig, cluster, cg, cgStatus, est, action)
		if !supported {
			klog.Warningf("gracefulRolloutReconcile: graceful action disabled for cg=%s type=%s: %s", cg.UniqueId, action.Type, reason)
			dcgs.K8srecorder.Eventf(cluster, string(sc.EventWarning), string(sc.GracefulActionDisabled),
				"Graceful %s disabled for compute group %s: %s", action.Type, cg.UniqueId, reason)
			return false, nil
		}
		switch action.Type {
		case dv1.GracefulActionRollingUpdate:
			cgStatus.Phase = dv1.GracefulRolling
		case dv1.GracefulActionScaleDown:
			cgStatus.Phase = dv1.GracefulScaling
		case dv1.GracefulActionDelete:
			cgStatus.Phase = dv1.GracefulDeleting
		}
		klog.Infof("gracefulRolloutReconcile: starting graceful action type=%s for cg=%s", action.Type, cg.UniqueId)
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulDrainStarted),
			"Starting graceful %s for compute group %s", action.Type, cg.UniqueId)
		prepareGracefulStatefulSet(st, est, action)
		setGracefulAction(st, action)
		return true, nil
	}

	// If there's a higher-priority action pending, abort current.
	if action != nil && storedAction != nil && action.Type != storedAction.Type {
		if gracefulActionPriority(action.Type) > gracefulActionPriority(storedAction.Type) {
			klog.Infof("gracefulRolloutReconcile: aborting %s in favor of higher-priority %s for cg=%s",
				storedAction.Type, action.Type, cg.UniqueId)
			storedAction = action
		}
	}

	ga := storedAction
	if ga == nil {
		return false, nil
	}

	switch ga.Type {
	case dv1.GracefulActionRollingUpdate:
		cgStatus.Phase = dv1.GracefulRolling
	case dv1.GracefulActionScaleDown:
		cgStatus.Phase = dv1.GracefulScaling
	case dv1.GracefulActionDelete:
		cgStatus.Phase = dv1.GracefulDeleting
	}

	if ga.Type == dv1.GracefulActionRollingUpdate {
		if est.Status.ObservedGeneration < est.Generation {
			// The status still describes the previous template, for which no pod is
			// outdated.
			prepareGracefulStatefulSet(st, est, ga)
			setGracefulAction(st, ga)
			return true, nil
		}
		dcgs.refreshRollingUpdateTargetRevision(est, ga)
	}

	// Run the state machine.
	err = dcgs.runGracefulStateMachine(ctx, restConfig, cluster, cg, cgStatus, st, est, ga)
	if err != nil {
		ga.LastMessage = err.Error()
		klog.Errorf("gracefulRolloutReconcile: state machine error for cg=%s pod=%s phase=%s: %v",
			cg.UniqueId, ga.CurrentPod, ga.Phase, err)
		prepareGracefulStatefulSet(st, est, ga)
		setGracefulAction(st, ga)
		return true, err
	}

	// Check if done.
	if ga.Phase == dv1.GracefulPhaseDone {
		finished, finalizeErr := dcgs.shouldFinalizeGracefulAction(ctx, est, ga)
		if finalizeErr != nil {
			return true, finalizeErr
		}
		if !finished {
			ga.LastMessage = fmt.Sprintf(
				"Waiting for StatefulSet %s/%s outdated pods to be fully drained before finalizing graceful action (currentRevision=%s updateRevision=%s)",
				est.Namespace, est.Name, est.Status.CurrentRevision, est.Status.UpdateRevision)
			prepareGracefulStatefulSet(st, est, ga)
			setGracefulAction(st, ga)
			return true, nil
		}
		klog.Infof("gracefulRolloutReconcile: graceful action completed for cg=%s", cg.UniqueId)
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulActionCompleted),
			"Graceful %s completed for compute group %s", ga.Type, cg.UniqueId)
		cgStatus.Phase = dv1.Reconciling
		if err := dcgs.finalizeGracefulAction(ctx, st); err != nil {
			return true, err
		}
		return false, nil
	}

	// Still in progress, skip normal apply.
	prepareGracefulStatefulSet(st, est, ga)
	setGracefulAction(st, ga)
	return true, nil
}

// detectGracefulAction determines if a new graceful action is needed.
func (dcgs *DisaggregatedComputeGroupsController) detectGracefulAction(
	st *appv1.StatefulSet,
	est *appv1.StatefulSet,
	cgStatus *dv1.ComputeGroupStatus,
) *dv1.GracefulAction {
	// Check for scale down: desired replicas < existing replicas.
	if *st.Spec.Replicas < *est.Spec.Replicas {
		desiredReplicas := *st.Spec.Replicas
		return &dv1.GracefulAction{
			Type:            dv1.GracefulActionScaleDown,
			Phase:           dv1.GracefulPhaseTriggerDrain,
			DesiredReplicas: &desiredReplicas,
		}
	}

	// Check for rolling update before applying the new template. Waiting for
	// UpdateRevision != CurrentRevision is too late because native RollingUpdate
	// may have already started deleting pods.
	if dcgs.statefulSetSpecChanged(st, est) {
		return &dv1.GracefulAction{
			Type:  dv1.GracefulActionRollingUpdate,
			Phase: dv1.GracefulPhaseTriggerDrain,
		}
	}

	// Recover an already-applied OnDelete update.
	if est.Status.UpdateRevision != "" && est.Status.UpdateRevision != est.Status.CurrentRevision {
		recoverAction := &dv1.GracefulAction{
			Type:           dv1.GracefulActionRollingUpdate,
			Phase:          dv1.GracefulPhaseTriggerDrain,
			TargetRevision: est.Status.UpdateRevision,
		}
		if _, _, found := dcgs.selectNextRollingUpdatePod(context.Background(), cgStatus.StatefulsetName, est, recoverAction); found {
			return recoverAction
		}
		klog.Infof("detectGracefulAction: skip recovering rolling update for statefulset %s because no outdated pods remain", est.Name)
	}

	return nil
}

// runGracefulStateMachine executes the graceful action state machine.
func (dcgs *DisaggregatedComputeGroupsController) runGracefulStateMachine(
	ctx context.Context,
	restConfig *rest.Config,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	st, est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) error {
	switch ga.Phase {
	case dv1.GracefulPhaseTriggerDrain:
		return dcgs.handleTriggerDrain(ctx, restConfig, cluster, cg, cgStatus, st, est, ga)
	case dv1.GracefulPhaseWaitDrain:
		return dcgs.handleWaitDrain(ctx, cluster, cg, cgStatus, ga)
	case dv1.GracefulPhaseDeletePod:
		return dcgs.handleDeletePod(ctx, cluster, cg, cgStatus, est, ga)
	case dv1.GracefulPhaseWaitPodReady:
		return dcgs.handleWaitPodReady(ctx, cluster, cg, cgStatus, est, ga)
	case dv1.GracefulPhaseWaitBEAlive:
		return dcgs.handleWaitBEAlive(ctx, cluster, cg, cgStatus, ga)
	case dv1.GracefulPhaseDone, dv1.GracefulPhaseFailed:
		return nil
	default:
		return fmt.Errorf("unknown graceful action phase: %s", ga.Phase)
	}
}

// handleTriggerDrain selects the next pod and triggers stop_be.sh --grace.
func (dcgs *DisaggregatedComputeGroupsController) handleTriggerDrain(
	ctx context.Context,
	restConfig *rest.Config,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	st, est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) error {
	if ga.Type == dv1.GracefulActionRollingUpdate {
		dcgs.refreshRollingUpdateTargetRevision(est, ga)
	}

	// If no current pod selected, pick the next one.
	if ga.CurrentPod == "" {
		if ga.Type == dv1.GracefulActionRollingUpdate && ga.TargetRevision == "" {
			if est.Status.UpdateRevision == "" || est.Status.UpdateRevision == est.Status.CurrentRevision {
				ga.LastMessage = fmt.Sprintf("Waiting for StatefulSet %s/%s update revision to be ready", est.Namespace, est.Name)
				return nil
			}
			ga.TargetRevision = est.Status.UpdateRevision
		}

		podName, ordinal, found := dcgs.selectNextPod(ctx, cluster, cg, cgStatus, est, ga)
		if !found {
			// No more pods to process.
			ga.Phase = dv1.GracefulPhaseDone
			return nil
		}
		ga.CurrentPod = podName
		ga.CurrentOrdinal = ordinal
		ga.DrainTriggered = false
	}

	// Verify the pod exists and is running.
	pod, err := dcgs.getPod(ctx, cluster.Namespace, ga.CurrentPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Pod already deleted, move to next phase.
			klog.Infof("handleTriggerDrain: pod %s already deleted, moving to next phase", ga.CurrentPod)
			if ga.Type == dv1.GracefulActionRollingUpdate {
				ga.Phase = dv1.GracefulPhaseWaitPodReady
			} else {
				dcgs.advanceToNextPod(ga)
			}
			return nil
		}
		return fmt.Errorf("failed to get pod %s: %w", ga.CurrentPod, err)
	}

	// Record the initial restart count of the BE container.
	ga.InitialRestartCount = getContainerRestartCount(pod, beMainContainerName)
	ga.InitialPodUID = string(pod.UID)
	ga.InitialContainerID = getContainerID(pod, beMainContainerName)
	ga.RestartAnomalyDetected = false
	ga.SentinelWritten = false
	ga.ReplacementPodUID = ""
	ga.ReplacementContainerID = ""
	ga.ReplacementBackendStartTime = ""
	ga.ReplacementBackendEpoch = ""
	ga.StableBackendObservations = 0

	if backend, backendErr := dcgs.getBackendByPodName(ctx, cluster, cgStatus, ga.CurrentPod); backendErr == nil {
		ga.InitialBackendStartTime = backendLastStartTime(backend)
		if epoch, ok := backendProcessEpoch(backend); ok {
			ga.InitialBackendEpoch = epoch
		}
	} else if ga.Type == dv1.GracefulActionScaleDown && errors.Is(backendErr, errBackendNotFound) {
		klog.Infof("handleTriggerDrain: backend for scale-down pod %s is already absent, skipping drain", ga.CurrentPod)
		ga.LastMessage = fmt.Sprintf("Backend for pod %s is already absent", ga.CurrentPod)
		ga.Phase = dv1.GracefulPhaseDeletePod
		return nil
	} else {
		klog.Warningf("handleTriggerDrain: failed to capture initial backend generation for pod %s uid=%s containerID=%s: %v",
			ga.CurrentPod, ga.InitialPodUID, ga.InitialContainerID, backendErr)
		ga.InitialBackendStartTime = ""
		ga.InitialBackendEpoch = ""
	}

	// Set drain timeout based on terminationGracePeriodSeconds. A Pod of an
	// earlier Operator can have a shorter limit than its configuration needs.
	drainTimeout := max(ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, resource.DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS),
		ptr.Deref(st.Spec.Template.Spec.TerminationGracePeriodSeconds, 0))
	now := metav1.Now()
	ga.StartedAt = now
	ga.DeadlineAt = metav1.NewTime(now.Add(time.Duration(drainTimeout) * time.Second))

	if !ga.DrainTriggered {
		dcgs.triggerDrain(ctx, restConfig, cluster, ga)
	}

	ga.Phase = dv1.GracefulPhaseWaitDrain
	return nil
}

// triggerDrain writes the terminating sentinel and starts stop_be.sh --grace on
// the current pod without waiting for the drain.
func (dcgs *DisaggregatedComputeGroupsController) triggerDrain(
	ctx context.Context,
	restConfig *rest.Config,
	cluster *dv1.DorisDisaggregatedCluster,
	ga *dv1.GracefulAction,
) {
	// Write the terminating sentinel first, so a kubelet-triggered restart inside the same
	// terminating pod exits before starting a new BE generation.
	sentinelStdout, sentinelStderr, sentinelErr := execInPod(ctx, restConfig,
		cluster.Namespace, ga.CurrentPod, beMainContainerName,
		[]string{"sh", "-c", fmt.Sprintf("mkdir -p %s && touch %s", gracefulRuntimeMountPath, beTerminatingSentinelPath)},
		execTimeout)
	if sentinelErr != nil {
		klog.Warningf("handleTriggerDrain: failed to write terminating sentinel on pod %s uid=%s containerID=%s: %v, stdout=%s, stderr=%s",
			ga.CurrentPod, ga.InitialPodUID, ga.InitialContainerID, sentinelErr, sentinelStdout, sentinelStderr)
	} else {
		ga.SentinelWritten = true
		klog.Infof("handleTriggerDrain: wrote terminating sentinel on pod %s uid=%s containerID=%s path=%s",
			ga.CurrentPod, ga.InitialPodUID, ga.InitialContainerID, beTerminatingSentinelPath)
	}

	klog.Infof("handleTriggerDrain: starting stop_be.sh --grace in the background on pod %s uid=%s containerID=%s oldStartTime=%s oldEpoch=%s sentinelWritten=%t",
		ga.CurrentPod, ga.InitialPodUID, ga.InitialContainerID, ga.InitialBackendStartTime, ga.InitialBackendEpoch, ga.SentinelWritten)
	// Do not wait for the drain inside the exec: the drain outlasts execTimeout,
	// and a blocked reconcile cannot delete other drained pods in time.
	stdout, stderr, execErr := execInPod(ctx, restConfig,
		cluster.Namespace, ga.CurrentPod, beMainContainerName,
		[]string{"sh", "-c", startBEGraceScript(stopBEGraceCommand, stopBEGraceOutputPath, stopBEGraceEarlyExitSeconds)},
		execTimeout)
	if execErr != nil {
		klog.Warningf("handleTriggerDrain: failed to start stop_be.sh --grace on pod %s uid=%s containerID=%s: %v, stdout=%s, stderr=%s",
			ga.CurrentPod, ga.InitialPodUID, ga.InitialContainerID, execErr, stdout, stderr)
		msg := fmt.Sprintf("Failed to start stop_be.sh --grace on pod %s: %v", ga.CurrentPod, execErr)
		if out := execOutputSummary(stdout, stderr); out != "" {
			msg += ": " + out
		}
		dcgs.K8srecorder.Event(cluster, string(sc.EventWarning), string(sc.GracefulDrainExecFailed), msg)
		// Even if exec fails, proceed to WaitDrain to handle timeout or already-exiting BE.
	} else {
		klog.Infof("handleTriggerDrain: stop_be.sh --grace started on pod %s uid=%s: %s",
			ga.CurrentPod, ga.InitialPodUID, strings.TrimSpace(stdout))
	}
	ga.DrainTriggered = true
	ga.LastMessage = fmt.Sprintf("Drain triggered on pod %s", ga.CurrentPod)
	dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulDrainStarted),
		"Triggered graceful drain on pod %s", ga.CurrentPod)
}

// handleWaitDrain waits for the BE container to exit or the drain timeout.
func (dcgs *DisaggregatedComputeGroupsController) handleWaitDrain(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	ga *dv1.GracefulAction,
) error {
	pod, err := dcgs.getPod(ctx, cluster.Namespace, ga.CurrentPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Infof("handleWaitDrain: pod %s already gone", ga.CurrentPod)
			if ga.Type == dv1.GracefulActionRollingUpdate {
				resetGracefulPhaseTimer(ga)
				ga.Phase = dv1.GracefulPhaseWaitPodReady
			} else {
				dcgs.advanceToNextPod(ga)
			}
			return nil
		}
		return err
	}

	// Check if main container has terminated.
	if isContainerTerminated(pod, beMainContainerName) {
		klog.Infof("handleWaitDrain: BE container terminated on pod %s uid=%s restartCount=%d lastState=%s",
			ga.CurrentPod, string(pod.UID), getContainerRestartCount(pod, beMainContainerName), describeLastTerminatedState(pod, beMainContainerName))
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulDrainCompleted),
			"Graceful drain completed on pod %s (container exited)", ga.CurrentPod)
		ga.Phase = dv1.GracefulPhaseDeletePod
		return nil
	}

	// Check if restartCount increased (kubelet restarted the container after BE exited).
	currentRestartCount := getContainerRestartCount(pod, beMainContainerName)
	if currentRestartCount > ga.InitialRestartCount {
		ga.RestartAnomalyDetected = true
		klog.Infof("handleWaitDrain: restart anomaly on pod %s uid=%s (%d -> %d), oldContainerID=%s currentContainerID=%s lastState=%s",
			ga.CurrentPod, string(pod.UID), ga.InitialRestartCount, currentRestartCount, ga.InitialContainerID, getContainerID(pod, beMainContainerName), describeLastTerminatedState(pod, beMainContainerName))
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulDrainCompleted),
			"Graceful drain completed on pod %s (container restarted by kubelet, restartCount %d -> %d)",
			ga.CurrentPod, ga.InitialRestartCount, currentRestartCount)
		ga.Phase = dv1.GracefulPhaseDeletePod
		return nil
	}

	// Check timeout.
	if time.Now().After(ga.DeadlineAt.Time) {
		klog.Warningf("handleWaitDrain: drain timeout reached for pod %s uid=%s containerID=%s restartCount=%d stateTerminated=%t lastState=%s deadline=%s now=%s sentinelWritten=%t",
			ga.CurrentPod, string(pod.UID), getContainerID(pod, beMainContainerName), getContainerRestartCount(pod, beMainContainerName),
			isContainerTerminated(pod, beMainContainerName), describeTerminationState(pod, beMainContainerName), ga.DeadlineAt.Format(time.RFC3339), time.Now().Format(time.RFC3339), ga.SentinelWritten)
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventWarning), string(sc.GracefulDrainTimeout),
			"Graceful drain timeout on pod %s, continuing with deletion", ga.CurrentPod)
		ga.Phase = dv1.GracefulPhaseDeletePod
		ga.LastMessage = fmt.Sprintf("Drain timeout reached for pod %s", ga.CurrentPod)
		return nil
	}

	// Still waiting.
	ga.LastMessage = fmt.Sprintf("Waiting for BE container to exit on pod %s (deadline: %s)",
		ga.CurrentPod, ga.DeadlineAt.Format(time.RFC3339))
	return nil
}

// handleDeletePod deletes the current pod.
func (dcgs *DisaggregatedComputeGroupsController) handleDeletePod(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) error {
	if ga.Type == dv1.GracefulActionScaleDown {
		if err := dcgs.dropBackendByPodName(ctx, cluster, cgStatus, ga.CurrentPod); err != nil {
			return fmt.Errorf("failed to drop backend for scale-down pod %s: %w", ga.CurrentPod, err)
		}
	}

	if ga.Type == dv1.GracefulActionScaleDown || ga.Type == dv1.GracefulActionDelete {
		// Lower replicas before deleting the pod so the StatefulSet cannot recreate this ordinal.
		if err := dcgs.updateStatefulSetReplicas(ctx, est, ga.CurrentOrdinal); err != nil {
			return fmt.Errorf("failed to lower StatefulSet replicas to %d before deleting pod %s: %w", ga.CurrentOrdinal, ga.CurrentPod, err)
		}
	}

	pod, err := dcgs.getPod(ctx, cluster.Namespace, ga.CurrentPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Infof("handleDeletePod: pod %s already deleted", ga.CurrentPod)
			return dcgs.afterPodDeleted(ga, cluster, cg, cgStatus, est)
		}
		return err
	}

	// Delete the pod.
	klog.Infof("handleDeletePod: deleting pod %s uid=%s containerID=%s restartCount=%d deletionTimestamp=%v",
		ga.CurrentPod, string(pod.UID), getContainerID(pod, beMainContainerName), getContainerRestartCount(pod, beMainContainerName), pod.DeletionTimestamp)
	if err := dcgs.K8sclient.Delete(ctx, pod); err != nil {
		if apierrors.IsNotFound(err) {
			klog.Infof("handleDeletePod: pod %s uid=%s already deleted before delete call completed", ga.CurrentPod, string(pod.UID))
			return dcgs.afterPodDeleted(ga, cluster, cg, cgStatus, est)
		}
		return fmt.Errorf("failed to delete pod %s: %w", ga.CurrentPod, err)
	}
	klog.Infof("handleDeletePod: delete accepted for pod %s uid=%s resourceVersion=%s", ga.CurrentPod, string(pod.UID), pod.ResourceVersion)

	dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulPodDeleted),
		"Deleted pod %s during graceful %s", ga.CurrentPod, ga.Type)
	return dcgs.afterPodDeleted(ga, cluster, cg, cgStatus, est)
}

// afterPodDeleted determines the next phase after a pod is deleted.
func (dcgs *DisaggregatedComputeGroupsController) afterPodDeleted(
	ga *dv1.GracefulAction,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	est *appv1.StatefulSet,
) error {
	switch ga.Type {
	case dv1.GracefulActionRollingUpdate:
		// Wait for replacement pod to become ready.
		resetGracefulPhaseTimer(ga)
		ga.Phase = dv1.GracefulPhaseWaitPodReady
	case dv1.GracefulActionScaleDown, dv1.GracefulActionDelete:
		dcgs.advanceToNextPod(ga)
	}
	return nil
}

// updateStatefulSetReplicas patches the StatefulSet replicas to the given value.
func (dcgs *DisaggregatedComputeGroupsController) updateStatefulSetReplicas(ctx context.Context, est *appv1.StatefulSet, replicas int32) error {
	var current appv1.StatefulSet
	if err := dcgs.K8sclient.Get(ctx, types.NamespacedName{Namespace: est.Namespace, Name: est.Name}, &current); err != nil {
		return fmt.Errorf("failed to get StatefulSet %s/%s: %w", est.Namespace, est.Name, err)
	}
	if *current.Spec.Replicas == replicas {
		est.Spec.Replicas = &replicas
		return nil
	}
	current.Spec.Replicas = &replicas
	if err := dcgs.K8sclient.Update(ctx, &current); err != nil {
		return fmt.Errorf("failed to update StatefulSet %s/%s replicas to %d: %w", est.Namespace, est.Name, replicas, err)
	}
	est.Spec.Replicas = &replicas
	klog.Infof("updateStatefulSetReplicas: updated StatefulSet %s/%s replicas to %d", est.Namespace, est.Name, replicas)
	return nil
}

// handleWaitPodReady waits for the replacement pod (same ordinal) to become Ready.
func (dcgs *DisaggregatedComputeGroupsController) handleWaitPodReady(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) error {
	if ga.DeadlineAt.IsZero() {
		now := metav1.Now()
		ga.StartedAt = now
		ga.DeadlineAt = metav1.NewTime(now.Add(time.Duration(waitPodReadyTimeoutFactor*resource.DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS) * time.Second))
	}

	pod, err := dcgs.getPod(ctx, cluster.Namespace, ga.CurrentPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Pod hasn't been recreated yet, wait.
			if time.Now().After(ga.DeadlineAt.Time) {
				klog.Warningf("handleWaitPodReady: timeout waiting for replacement pod %s to be created, extending deadline", ga.CurrentPod)
				dcgs.K8srecorder.Eventf(cluster, string(sc.EventWarning), string(sc.GracefulReplacementReady),
					"Timed out waiting for replacement pod %s to be created, continuing to wait", ga.CurrentPod)
				now := metav1.Now()
				ga.StartedAt = now
				ga.DeadlineAt = metav1.NewTime(now.Add(time.Duration(waitPodReadyTimeoutFactor*resource.DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS) * time.Second))
				ga.LastMessage = fmt.Sprintf("Timed out waiting for replacement pod %s to be created, continuing to wait", ga.CurrentPod)
				return nil
			}
			ga.LastMessage = fmt.Sprintf("Waiting for replacement pod %s to be created", ga.CurrentPod)
			return nil
		}
		return err
	}

	if k8s.PodIsReady(&pod.Status) {
		ga.ReplacementPodUID = string(pod.UID)
		ga.ReplacementContainerID = getContainerID(pod, beMainContainerName)
		klog.Infof("handleWaitPodReady: replacement pod %s is ready uid=%s containerID=%s podIP=%s restartCount=%d creationTimestamp=%s nodeName=%s revisionHash=%s",
			ga.CurrentPod, ga.ReplacementPodUID, ga.ReplacementContainerID, pod.Status.PodIP, getContainerRestartCount(pod, beMainContainerName),
			pod.CreationTimestamp.Format(time.RFC3339), pod.Spec.NodeName, pod.Labels[resource.POD_CONTROLLER_REVISION_HASH_KEY])
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulReplacementReady),
			"Replacement pod %s is ready", ga.CurrentPod)

		resetGracefulPhaseTimer(ga)
		ga.Phase = dv1.GracefulPhaseWaitBEAlive
		return nil
	}

	if time.Now().After(ga.DeadlineAt.Time) {
		klog.Warningf("handleWaitPodReady: timeout waiting for replacement pod %s to become ready, extending deadline", ga.CurrentPod)
		dcgs.K8srecorder.Eventf(cluster, string(sc.EventWarning), string(sc.GracefulReplacementReady),
			"Timed out waiting for replacement pod %s to become ready, continuing to wait", ga.CurrentPod)
		now := metav1.Now()
		ga.StartedAt = now
		ga.DeadlineAt = metav1.NewTime(now.Add(time.Duration(waitPodReadyTimeoutFactor*resource.DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS) * time.Second))
		ga.LastMessage = fmt.Sprintf("Timed out waiting for replacement pod %s to become ready, continuing to wait", ga.CurrentPod)
		return nil
	}

	ga.LastMessage = fmt.Sprintf("Waiting for replacement pod %s to become ready", ga.CurrentPod)
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) refreshRollingUpdateTargetRevision(est *appv1.StatefulSet, ga *dv1.GracefulAction) {
	if ga == nil || ga.Type != dv1.GracefulActionRollingUpdate {
		return
	}
	if est == nil || est.Status.UpdateRevision == "" {
		return
	}
	if ga.TargetRevision != "" && ga.TargetRevision != est.Status.UpdateRevision {
		klog.Infof("refreshRollingUpdateTargetRevision: statefulset %s/%s target revision changed from %s to %s",
			est.Namespace, est.Name, ga.TargetRevision, est.Status.UpdateRevision)
	}
	ga.TargetRevision = est.Status.UpdateRevision
}

// handleWaitBEAlive waits until FE reports the replacement backend as alive.
func (dcgs *DisaggregatedComputeGroupsController) handleWaitBEAlive(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	ga *dv1.GracefulAction,
) error {
	if ga.DeadlineAt.IsZero() {
		now := metav1.Now()
		ga.StartedAt = now
		ga.DeadlineAt = metav1.NewTime(now.Add(time.Duration(waitBEAliveTimeoutFactor*resource.DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS) * time.Second))
	}

	backend, err := dcgs.getBackendByPodName(ctx, cluster, cgStatus, ga.CurrentPod)
	if err != nil {
		if !ga.DeadlineAt.IsZero() && time.Now().After(ga.DeadlineAt.Time) {
			klog.Warningf("handleWaitBEAlive: timeout waiting for backend %s to appear in FE, advancing rollout", ga.CurrentPod)
			ga.LastMessage = fmt.Sprintf("Timed out waiting for backend %s to appear in FE, forcing advance", ga.CurrentPod)
			dcgs.advanceToNextPod(ga)
			return nil
		}
		ga.LastMessage = fmt.Sprintf("Waiting for backend %s to appear in FE: %v", ga.CurrentPod, err)
		return nil
	}

	shutdown, err := backendIsShutdown(backend)
	if err != nil {
		if !ga.DeadlineAt.IsZero() && time.Now().After(ga.DeadlineAt.Time) {
			klog.Warningf("handleWaitBEAlive: timeout waiting for parseable backend status on %s, advancing rollout", ga.CurrentPod)
			ga.LastMessage = fmt.Sprintf("Timed out waiting for backend %s status to become parseable, forcing advance", ga.CurrentPod)
			dcgs.advanceToNextPod(ga)
			return nil
		}
		ga.LastMessage = fmt.Sprintf("Waiting for backend %s status to be parseable: %v", ga.CurrentPod, err)
		return nil
	}

	currentStartTime := backendLastStartTime(backend)
	currentEpoch, currentEpochKnown := backendProcessEpoch(backend)
	acceptStartTime := currentStartTime != "" && currentStartTime != ga.InitialBackendStartTime
	acceptEpoch := true
	if ga.InitialBackendEpoch != "" && currentEpochKnown {
		acceptEpoch = currentEpoch != ga.InitialBackendEpoch
	}

	if backend.Alive && !shutdown && acceptStartTime && acceptEpoch {
		if ga.ReplacementBackendStartTime != currentStartTime || ga.ReplacementBackendEpoch != currentEpoch {
			ga.ReplacementBackendStartTime = currentStartTime
			ga.ReplacementBackendEpoch = currentEpoch
			ga.StableBackendObservations = 1
		} else {
			ga.StableBackendObservations++
		}
		if ga.StableBackendObservations >= requiredStableBackendObservations {
			klog.Infof("handleWaitBEAlive: backend %s accepted new generation oldStartTime=%s newStartTime=%s oldEpoch=%s newEpoch=%s stableObservations=%d restartAnomaly=%t",
				ga.CurrentPod, ga.InitialBackendStartTime, ga.ReplacementBackendStartTime, ga.InitialBackendEpoch, ga.ReplacementBackendEpoch, ga.StableBackendObservations, ga.RestartAnomalyDetected)
			dcgs.K8srecorder.Eventf(cluster, string(sc.EventNormal), string(sc.GracefulReplacementReady),
				"Backend %s is alive in FE with new generation", ga.CurrentPod)
			dcgs.advanceToNextPod(ga)
			return nil
		}
		ga.LastMessage = fmt.Sprintf(
			"Waiting for backend %s new generation to stabilize in FE (alive=%t shutdown=%t oldStartTime=%s newStartTime=%s oldEpoch=%s newEpoch=%s stableObservations=%d/%d)",
			ga.CurrentPod, backend.Alive, shutdown, ga.InitialBackendStartTime, currentStartTime, ga.InitialBackendEpoch, currentEpoch, ga.StableBackendObservations, requiredStableBackendObservations)
		klog.Infof("handleWaitBEAlive: backend %s observed candidate new generation alive=%t shutdown=%t oldStartTime=%s newStartTime=%s oldEpoch=%s newEpoch=%s epochKnown=%t stableObservations=%d/%d",
			ga.CurrentPod, backend.Alive, shutdown, ga.InitialBackendStartTime, currentStartTime, ga.InitialBackendEpoch, currentEpoch, currentEpochKnown, ga.StableBackendObservations, requiredStableBackendObservations)
		return nil
	}

	rejectReason := "unknown"
	switch {
	case !backend.Alive:
		rejectReason = "alive=false"
	case shutdown:
		rejectReason = "shutdown=true"
	case currentStartTime == "":
		rejectReason = "startTime empty"
	case currentStartTime == ga.InitialBackendStartTime:
		rejectReason = "startTime unchanged"
	case ga.InitialBackendEpoch != "" && currentEpochKnown && currentEpoch == ga.InitialBackendEpoch:
		rejectReason = "epoch unchanged"
	case ga.InitialBackendEpoch != "" && !currentEpochKnown:
		rejectReason = "epoch unknown"
	}
	klog.Infof("handleWaitBEAlive: backend %s rejected current generation reason=%s alive=%t shutdown=%t oldStartTime=%s currentStartTime=%s oldEpoch=%s currentEpoch=%s epochKnown=%t heartbeatFailures=%d err=%s",
		ga.CurrentPod, rejectReason, backend.Alive, shutdown, ga.InitialBackendStartTime, currentStartTime, ga.InitialBackendEpoch, currentEpoch, currentEpochKnown, backend.HeartbeatFailureCounter, backend.ErrMsg)

	if !ga.DeadlineAt.IsZero() && time.Now().After(ga.DeadlineAt.Time) {
		klog.Warningf("handleWaitBEAlive: timeout waiting for backend %s to become alive in FE with new generation, lastRejectReason=%s", ga.CurrentPod, rejectReason)
		ga.LastMessage = fmt.Sprintf(
			"Timed out waiting for backend %s to become alive in FE (alive=%t shutdown=%t heartbeatFailures=%d err=%s), forcing advance",
			ga.CurrentPod, backend.Alive, shutdown, backend.HeartbeatFailureCounter, backend.ErrMsg)
		dcgs.advanceToNextPod(ga)
		return nil
	}

	ga.LastMessage = fmt.Sprintf(
		"Waiting for backend %s to become alive in FE with new generation (alive=%t shutdown=%t oldStartTime=%s currentStartTime=%s oldEpoch=%s currentEpoch=%s heartbeatFailures=%d err=%s)",
		ga.CurrentPod, backend.Alive, shutdown, ga.InitialBackendStartTime, currentStartTime, ga.InitialBackendEpoch, currentEpoch, backend.HeartbeatFailureCounter, backend.ErrMsg)
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) shouldFinalizeGracefulAction(
	ctx context.Context,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) (bool, error) {
	if ga == nil {
		return true, nil
	}
	switch ga.Type {
	case dv1.GracefulActionRollingUpdate:
		if est == nil {
			return false, nil
		}
		_, _, found := dcgs.selectNextRollingUpdatePod(ctx, est.Name, est, ga)
		if found {
			return false, nil
		}
	}
	return true, nil
}

func (dcgs *DisaggregatedComputeGroupsController) supportsTerminatingSentinel(
	ctx context.Context,
	restConfig *rest.Config,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) (bool, string) {
	podName, _, found := dcgs.selectNextPod(ctx, cluster, cg, cgStatus, est, ga)
	if !found {
		return true, "no pod needs graceful action"
	}
	cmd := []string{"sh", "-c", `
test -f /opt/apache-doris/be_disaggregated_entrypoint.sh &&
grep -q "TERMINATING_SENTINEL_PATH" /opt/apache-doris/be_disaggregated_entrypoint.sh &&
grep -q "exit_if_terminating_sentinel_exists" /opt/apache-doris/be_disaggregated_entrypoint.sh
`}
	stdout, stderr, err := execInPod(ctx, restConfig, cluster.Namespace, podName, beMainContainerName, cmd, execTimeout)
	if err != nil {
		return false, fmt.Sprintf("pod %s image does not support terminating sentinel, stdout=%q stderr=%q err=%v", podName, stdout, stderr, err)
	}
	return true, ""
}

func (dcgs *DisaggregatedComputeGroupsController) getBackendByPodName(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cgStatus *dv1.ComputeGroupStatus,
	podName string,
) (*mysql.Backend, error) {
	sqlClient, err := dcgs.getMasterSqlClient(ctx, cluster)
	if err != nil {
		return nil, err
	}
	defer sqlClient.Close()

	backends, err := sqlClient.GetBackendsByComputeGroupId(cgStatus.ComputeGroupId)
	if err != nil {
		return nil, err
	}
	for _, backend := range backends {
		if backendMatchesPod(backend, podName) {
			return backend, nil
		}
	}
	return nil, fmt.Errorf("%w for pod %s", errBackendNotFound, podName)
}

func (dcgs *DisaggregatedComputeGroupsController) dropBackendByPodName(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cgStatus *dv1.ComputeGroupStatus,
	podName string,
) error {
	sqlClient, err := dcgs.getMasterSqlClient(ctx, cluster)
	if err != nil {
		return err
	}
	defer sqlClient.Close()

	backends, err := sqlClient.GetBackendsByComputeGroupId(cgStatus.ComputeGroupId)
	if err != nil {
		return err
	}
	for _, backend := range backends {
		if backendMatchesPod(backend, podName) {
			return dcgs.dropBackendOnce(sqlClient, backend)
		}
	}
	klog.Infof("dropBackendByPodName: backend for pod %s is already absent", podName)
	return nil
}

func gracefulScaleDownPodStarted(ga *dv1.GracefulAction) bool {
	if ga == nil || ga.Type != dv1.GracefulActionScaleDown {
		return false
	}
	return ga.CurrentPod != "" || ga.DrainTriggered || ga.Phase != dv1.GracefulPhaseTriggerDrain
}

func backendIsShutdown(backend *mysql.Backend) (bool, error) {
	if backend == nil || backend.Status == "" {
		return false, nil
	}
	var status map[string]interface{}
	if err := json.Unmarshal([]byte(backend.Status), &status); err != nil {
		return false, err
	}
	raw, ok := status["isShutdown"]
	if !ok {
		return false, nil
	}
	shutdown, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("backend status isShutdown has unexpected type %T", raw)
	}
	return shutdown, nil
}

func backendMatchesPod(backend *mysql.Backend, podName string) bool {
	if backend == nil {
		return false
	}
	return strings.HasPrefix(backend.Host, podName+".") || backend.Host == podName
}

// selectNextPod finds the next pod to process for the current graceful action.
func (dcgs *DisaggregatedComputeGroupsController) selectNextPod(
	ctx context.Context,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
	cgStatus *dv1.ComputeGroupStatus,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) (podName string, ordinal int32, found bool) {
	stsName := cgStatus.StatefulsetName

	switch ga.Type {
	case dv1.GracefulActionRollingUpdate:
		// Find pods that don't match the target revision, process from highest ordinal.
		return dcgs.selectNextRollingUpdatePod(ctx, stsName, est, ga)

	case dv1.GracefulActionScaleDown:
		// Process from highest ordinal down to desired replicas.
		if ga.DesiredReplicas == nil {
			return "", 0, false
		}
		desiredReplicas := *ga.DesiredReplicas
		currentReplicas := *est.Spec.Replicas
		if desiredReplicas >= currentReplicas {
			return "", 0, false
		}
		// Highest ordinal that still exists.
		ordinal := currentReplicas - 1
		podName = fmt.Sprintf("%s-%d", stsName, ordinal)
		return podName, ordinal, true

	case dv1.GracefulActionDelete:
		// Process all pods from highest to lowest.
		currentReplicas := *est.Spec.Replicas
		if currentReplicas <= 0 {
			return "", 0, false
		}
		ordinal := currentReplicas - 1
		podName = fmt.Sprintf("%s-%d", stsName, ordinal)
		return podName, ordinal, true
	}

	return "", 0, false
}

// selectNextRollingUpdatePod finds the next pod that needs updating (not using the target revision).
func (dcgs *DisaggregatedComputeGroupsController) selectNextRollingUpdatePod(
	ctx context.Context,
	_ string,
	est *appv1.StatefulSet,
	ga *dv1.GracefulAction,
) (string, int32, bool) {
	targetRevision := ga.TargetRevision
	if targetRevision == "" {
		targetRevision = est.Status.UpdateRevision
	}

	selector, err := metav1.LabelSelectorAsSelector(est.Spec.Selector)
	if err != nil {
		klog.Errorf("selectNextRollingUpdatePod: failed to build selector for statefulset %s/%s: %v", est.Namespace, est.Name, err)
		return "", 0, false
	}
	var podList corev1.PodList
	if err := dcgs.K8sclient.List(ctx, &podList, client.InNamespace(est.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		klog.Errorf("selectNextRollingUpdatePod: failed to list pods: %v", err)
		return "", 0, false
	}

	// Sort pods by ordinal descending (process highest ordinal first).
	var outdatedPods []corev1.Pod
	for _, pod := range podList.Items {
		if int32(extractOrdinal(pod.Name)) >= ptr.Deref(est.Spec.Replicas, 1) {
			continue // A scale-in has removed this pod. It does not come back.
		}
		podRevision := pod.Labels[resource.POD_CONTROLLER_REVISION_HASH_KEY]
		if podRevision != targetRevision {
			outdatedPods = append(outdatedPods, pod)
		}
	}

	if len(outdatedPods) == 0 {
		return "", 0, false
	}

	// Sort by ordinal descending.
	sort.Slice(outdatedPods, func(i, j int) bool {
		oi := extractOrdinal(outdatedPods[i].Name)
		oj := extractOrdinal(outdatedPods[j].Name)
		return oi > oj
	})

	pod := outdatedPods[0]
	ordinal := extractOrdinal(pod.Name)
	return pod.Name, int32(ordinal), true
}

// advanceToNextPod resets current pod state and goes back to TriggerDrain for the next pod,
// or marks Done if no more pods.
func (dcgs *DisaggregatedComputeGroupsController) advanceToNextPod(ga *dv1.GracefulAction) {
	ga.CurrentPod = ""
	ga.CurrentOrdinal = 0
	ga.DrainTriggered = false
	ga.InitialRestartCount = 0
	ga.SentinelWritten = false
	ga.RestartAnomalyDetected = false
	ga.InitialPodUID = ""
	ga.InitialContainerID = ""
	ga.InitialBackendStartTime = ""
	ga.InitialBackendEpoch = ""
	ga.ReplacementPodUID = ""
	ga.ReplacementContainerID = ""
	ga.ReplacementBackendStartTime = ""
	ga.ReplacementBackendEpoch = ""
	ga.StableBackendObservations = 0
	resetGracefulPhaseTimer(ga)
	ga.LastMessage = ""
	ga.Phase = dv1.GracefulPhaseTriggerDrain
	// The next reconcile loop will call selectNextPod; if none found, phase becomes Done.
}

func resetGracefulPhaseTimer(ga *dv1.GracefulAction) {
	if ga == nil {
		return
	}
	ga.StartedAt = metav1.Time{}
	ga.DeadlineAt = metav1.Time{}
}

// getPod gets a specific pod by namespace and name.
func (dcgs *DisaggregatedComputeGroupsController) getPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	var pod corev1.Pod
	if err := dcgs.K8sclient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod); err != nil {
		return nil, err
	}
	return &pod, nil
}

// isContainerTerminated checks if the named container in the pod has terminated.
func isContainerTerminated(pod *corev1.Pod, containerName string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.State.Terminated != nil
		}
	}
	return false
}

// getContainerRestartCount returns the restart count for the named container.
func getContainerRestartCount(pod *corev1.Pod, containerName string) int32 {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.RestartCount
		}
	}
	return 0
}

func getContainerID(pod *corev1.Pod, containerName string) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.ContainerID
		}
	}
	return ""
}

func describeLastTerminatedState(pod *corev1.Pod, containerName string) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName && cs.LastTerminationState.Terminated != nil {
			t := cs.LastTerminationState.Terminated
			return fmt.Sprintf("reason=%s exitCode=%d startedAt=%s finishedAt=%s", t.Reason, t.ExitCode, t.StartedAt.Format(time.RFC3339), t.FinishedAt.Format(time.RFC3339))
		}
	}
	return ""
}

func describeTerminationState(pod *corev1.Pod, containerName string) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName {
			continue
		}
		parts := make([]string, 0, 2)
		if cs.State.Terminated != nil {
			t := cs.State.Terminated
			parts = append(parts, fmt.Sprintf("stateTerminated(reason=%s exitCode=%d startedAt=%s finishedAt=%s)", t.Reason, t.ExitCode, t.StartedAt.Format(time.RFC3339), t.FinishedAt.Format(time.RFC3339)))
		}
		if cs.LastTerminationState.Terminated != nil {
			t := cs.LastTerminationState.Terminated
			parts = append(parts, fmt.Sprintf("lastTerminated(reason=%s exitCode=%d startedAt=%s finishedAt=%s)", t.Reason, t.ExitCode, t.StartedAt.Format(time.RFC3339), t.FinishedAt.Format(time.RFC3339)))
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func backendLastStartTime(backend *mysql.Backend) string {
	if backend == nil || backend.LastStartTime == nil {
		return ""
	}
	return strings.TrimSpace(*backend.LastStartTime)
}

func backendProcessEpoch(backend *mysql.Backend) (string, bool) {
	if backend == nil || backend.Status == "" {
		return "", false
	}
	var status map[string]interface{}
	if err := json.Unmarshal([]byte(backend.Status), &status); err != nil {
		return "", false
	}
	for _, key := range []string{"processEpoch", "process_epoch", "beStartTime", "be_start_time"} {
		if raw, ok := status[key]; ok {
			return fmt.Sprintf("%v", raw), true
		}
	}
	return "", false
}

// extractOrdinal extracts the ordinal number from a StatefulSet pod name (e.g., "sts-name-2" -> 2).
func extractOrdinal(podName string) int {
	for i := len(podName) - 1; i >= 0; i-- {
		if podName[i] == '-' {
			ordinal := 0
			for j := i + 1; j < len(podName); j++ {
				ordinal = ordinal*10 + int(podName[j]-'0')
			}
			return ordinal
		}
	}
	return 0
}

// gracefulActionPriority returns the priority of a graceful action type (higher = more urgent).
func gracefulActionPriority(t dv1.GracefulActionType) int {
	switch t {
	case dv1.GracefulActionDelete:
		return 3
	case dv1.GracefulActionScaleDown:
		return 2
	case dv1.GracefulActionRollingUpdate:
		return 1
	default:
		return 0
	}
}

// ensureOnDeleteStrategy ensures the StatefulSet uses OnDelete update strategy.
// This prevents K8s from auto-deleting pods when the template changes.
func ensureOnDeleteStrategy(st *appv1.StatefulSet) {
	st.Spec.UpdateStrategy = appv1.StatefulSetUpdateStrategy{
		Type:          appv1.OnDeleteStatefulSetStrategyType,
		RollingUpdate: nil,
	}
}

func prepareGracefulStatefulSet(st, est *appv1.StatefulSet, ga *dv1.GracefulAction) {
	ensureOnDeleteStrategy(st)
	if ga.Type == dv1.GracefulActionScaleDown || ga.Type == dv1.GracefulActionDelete {
		st.Spec.Replicas = est.Spec.Replicas
	}
}

func (dcgs *DisaggregatedComputeGroupsController) statefulSetSpecChanged(st, est *appv1.StatefulSet) bool {
	nst := st.DeepCopy()
	eSt := est.DeepCopy()
	dcgs.RestrictConditionsEqual(nst, eSt)
	normalizeGracefulStatefulSetForCompare(nst)
	normalizeGracefulStatefulSetForCompare(eSt)
	// Scale-down has its own action. Adding replicas alone must not drain
	// existing Pods. The apply path still compares and writes the count.
	return !resource.StatefulsetDeepEqualWithKey(nst, eSt, dv1.DisaggregatedSpecHashValueAnnotation, true)
}

func normalizeGracefulStatefulSetForCompare(st *appv1.StatefulSet) {
	st.Spec.UpdateStrategy = appv1.StatefulSetUpdateStrategy{}
	clearGracefulAction(st)
}

func getGracefulAction(st *appv1.StatefulSet) (*dv1.GracefulAction, error) {
	if st.Annotations == nil {
		return nil, nil
	}
	raw := st.Annotations[gracefulActionAnnotation]
	if raw == "" {
		return nil, nil
	}
	var ga dv1.GracefulAction
	if err := json.Unmarshal([]byte(raw), &ga); err != nil {
		return nil, fmt.Errorf("failed to decode graceful action annotation on statefulset %s/%s: %w", st.Namespace, st.Name, err)
	}
	return &ga, nil
}

func setGracefulAction(st *appv1.StatefulSet, ga *dv1.GracefulAction) {
	if st.Annotations == nil {
		st.Annotations = map[string]string{}
	}
	bs, err := json.Marshal(ga)
	if err != nil {
		klog.Errorf("setGracefulAction: failed to marshal graceful action for statefulset %s/%s: %v", st.Namespace, st.Name, err)
		return
	}
	st.Annotations[gracefulActionAnnotation] = string(bs)
}

func clearGracefulAction(st *appv1.StatefulSet) {
	if st.Annotations == nil {
		return
	}
	delete(st.Annotations, gracefulActionAnnotation)
}

func (dcgs *DisaggregatedComputeGroupsController) finalizeGracefulAction(ctx context.Context, st *appv1.StatefulSet) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{"%s":null}}}`, gracefulActionAnnotation))
	live := &appv1.StatefulSet{}
	live.Namespace = st.Namespace
	live.Name = st.Name
	if err := dcgs.K8sclient.Patch(ctx, live, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("failed to finalize graceful action for statefulset %s/%s: %w", st.Namespace, st.Name, err)
	}
	ensureOnDeleteStrategy(st)
	clearGracefulAction(st)
	return nil
}

func gracefulStatefulSetControlEqual(new, old *appv1.StatefulSet) bool {
	if new.Spec.UpdateStrategy.Type != old.Spec.UpdateStrategy.Type && !resource.RolloutPaused(old) {
		return false
	}
	if gracefulAnnotationValue(new) != gracefulAnnotationValue(old) {
		return false
	}
	return true
}

func gracefulAnnotationValue(st *appv1.StatefulSet) string {
	if st.Annotations == nil {
		return ""
	}
	return st.Annotations[gracefulActionAnnotation]
}
