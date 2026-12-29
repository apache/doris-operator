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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	WaitBackendUpgrade  = "WaitBackendUpgrade"
	UpgradeRequeueAfter = 5 * time.Second
)

// BackendUpgradePending is a normal wait, not a reconciliation failure. The
// parent must continue syncing BE controllers and revisit the FE even if the
// old, healthy pods leave CR status unchanged.
type BackendUpgradePending struct{ Message string }

func (p *BackendUpgradePending) Error() string { return p.Message }

func IsBackendUpgradePending(err error) bool {
	var pending *BackendUpgradePending
	return errors.As(err, &pending)
}

type backendUpgradeTarget struct {
	name, container, image string
	replicas               *int32
}

// CheckFrontendUpgrade only gates image changes to an existing FE StatefulSet.
// Creation and reconciles without an FE image change retain their existing
// behavior. No remembered generation or previous patch is needed: both combined
// and separate BE/FE patches are checked against the current desired backends.
// Read from the API server, because the caches of StatefulSets and Pods can differ.
func CheckFrontendUpgrade(ctx context.Context, reader client.Reader, obj client.Object) error {
	var feName, feImage, feContainer string
	var voters int32
	var targets []backendUpgradeTarget
	switch cluster := obj.(type) {
	case *dorisv1.DorisCluster:
		if cluster.Spec.FeSpec == nil {
			return nil
		}
		feName = dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_FE)
		feImage, feContainer = cluster.Spec.FeSpec.Image, string(dorisv1.Component_FE)
		voters = cluster.GetElectionNumber()
		if cluster.Spec.BeSpec != nil {
			targets = append(targets, backendUpgradeTarget{
				name:      dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_BE),
				container: string(dorisv1.Component_BE), image: cluster.Spec.BeSpec.Image,
				replicas: cluster.Spec.BeSpec.Replicas,
			})
		}
	case *dv1.DorisDisaggregatedCluster:
		feName, feImage, feContainer = cluster.GetFEStatefulsetName(), cluster.Spec.FeSpec.Image, resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME
		voters = cluster.GetElectionNumber()
		for i := range cluster.Spec.ComputeGroups {
			cg := &cluster.Spec.ComputeGroups[i]
			targets = append(targets, backendUpgradeTarget{
				name: cluster.GetCGStatefulsetName(cg), container: resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME,
				image: cg.Image, replicas: cg.Replicas,
			})
		}
	default:
		return fmt.Errorf("unsupported frontend upgrade resource %T", obj)
	}

	var fe appsv1.StatefulSet
	if err := reader.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: feName}, &fe); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // FE must be created before BE can register.
		}
		return err
	}
	if runtimeuser.MatchesRequestedImage(&fe, mainContainerImage(fe.Spec.Template.Spec.Containers, feContainer), feImage) {
		return nil
	}
	if lost, err := majorityLost(ctx, reader, &fe, voters); err != nil {
		return err
	} else if lost {
		return nil // BE cannot become Ready before FE does.
	}
	for _, target := range targets {
		if err := checkBackendUpgrade(ctx, reader, obj.GetNamespace(), target); err != nil {
			return err
		}
	}
	return nil
}

// majorityLost reports that too many of the voting FEs cannot start for the others to
// elect a master.
func majorityLost(ctx context.Context, reader client.Reader, fe *appsv1.StatefulSet, voters int32) (bool, error) {
	pods, err := podsOf(ctx, reader, fe)
	if err != nil {
		return false, err
	}
	replicas := ptr.Deref(fe.Spec.Replicas, 1)
	voters = min(voters, replicas)
	absent, lost := voters, int32(0)
	for i := range pods {
		if ordinal, ok := podOrdinal(pods[i].Name); ok && ordinal < voters {
			absent--
			if runtimeuser.StuckPodReason(&pods[i]) != "" {
				lost++
			}
		}
	}
	// Kubernetes updates the status after it has tried to create the absent Pods. It
	// could not create those that the status does not count either.
	lost += min(absent, replicas-fe.Status.Replicas)
	return voters-lost <= voters/2, nil
}

func podOrdinal(name string) (int32, bool) {
	ordinal, err := strconv.ParseInt(name[strings.LastIndex(name, "-")+1:], 10, 32)
	return int32(ordinal), err == nil
}

// podsOf returns the Pods that a StatefulSet controls.
func podsOf(ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(sts.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool { return !metav1.IsControlledBy(&pod, sts) }), nil
}

func checkBackendUpgrade(ctx context.Context, reader client.Reader, namespace string, target backendUpgradeTarget) error {
	wait := func(reason string) error {
		return &BackendUpgradePending{Message: fmt.Sprintf("FE image update is waiting for backend %s/%s: %s", namespace, target.name, reason)}
	}
	var sts appsv1.StatefulSet
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: target.name}, &sts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // Its first Pods start with the desired image.
		}
		return err
	}
	image := mainContainerImage(sts.Spec.Template.Spec.Containers, target.container)
	if !sts.DeletionTimestamp.IsZero() || !runtimeuser.MatchesRequestedImage(&sts, image, target.image) {
		return wait("StatefulSet has not applied the desired image")
	}
	replicas := int32(1)
	if target.replicas != nil {
		replicas = *target.replicas
	}
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != replicas || sts.Status.ObservedGeneration < sts.Generation {
		return wait("StatefulSet has not observed the desired replicas and generation")
	}
	// Graceful OnDelete rollouts also wait for BE membership after Pod readiness.
	// Respect their existing state machine rather than replacing its completion
	// checks with native RollingUpdate counters or currentRevision equality.
	if raw := sts.Annotations["doris.disaggregated.cluster/graceful-action"]; raw != "" {
		var action dv1.GracefulAction
		if err := json.Unmarshal([]byte(raw), &action); err != nil {
			return wait("graceful action cannot be decoded")
		}
		if action.Phase != dv1.GracefulPhaseDone {
			if action.CurrentPod == "" {
				return wait("its rolling update has not finished")
			}
			return wait("Pod " + action.CurrentPod + " is being replaced")
		}
	}
	if sts.Spec.Selector == nil {
		return wait("StatefulSet selector is missing")
	}
	pods, err := podsOf(ctx, reader, &sts)
	if err != nil {
		return err
	}
	// Kubernetes makes the revisions equal when every Pod was Ready on the newest one.
	// A Pod that fails after that does not hold FE back.
	if revision := sts.Status.UpdateRevision; revision != "" && sts.Status.CurrentRevision == revision &&
		!slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return pod.Labels[appsv1.StatefulSetRevisionLabel] != revision }) {
		return nil
	}
	if rollout := observePods(&sts, pods, replicas); rollout.Pending != "" {
		return wait(rollout.Pending)
	}
	return nil
}

// PodRollout keeps serving capacity separate from progress toward the desired
// template. A Ready Pod can still be on the old revision between replacements.
type PodRollout struct {
	Ready   []*corev1.Pod
	Updated int32
	Pending string
}

// Both the FE upgrade gate and DDC status use the actual controlled Pods.
// OnDelete can leave currentRevision behind even after every Pod has changed.
func observePods(sts *appsv1.StatefulSet, pods []corev1.Pod, replicas int32) PodRollout {
	var result PodRollout
	var count int32
	var outdated, notReady string
	for i := range pods {
		pod := &pods[i]
		if !metav1.IsControlledBy(pod, sts) {
			continue
		}
		count++
		// Only the revision counts, because admission can change the image of a Pod.
		updated := pod.DeletionTimestamp.IsZero() && sts.Status.UpdateRevision != "" &&
			pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision
		if updated {
			result.Updated++
		}
		ready := PodReadyForService(pod)
		if ready {
			result.Ready = append(result.Ready, pod)
		}
		switch {
		case !updated && outdated == "":
			outdated = "Pod " + pod.Name + " has not reached the desired revision"
		case updated && !ready && notReady == "":
			notReady = "Pod " + pod.Name + " " + cmp.Or(runtimeuser.StuckPodReason(pod), "is not Ready")
		}
	}
	// The outdated Pods wait until the updated ones are Ready.
	result.Pending = cmp.Or(notReady, outdated)
	if count != replicas {
		result.Pending = fmt.Sprintf("expected %d Pods, found %d", replicas, count)
	}
	return result
}

// PodReadyForService excludes terminating Pods even while their last
// PodReady condition remains true.
func PodReadyForService(pod *corev1.Pod) bool {
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func mainContainerImage(containers []corev1.Container, name string) string {
	for _, container := range containers {
		if container.Name == name {
			return container.Image
		}
	}
	return ""
}
