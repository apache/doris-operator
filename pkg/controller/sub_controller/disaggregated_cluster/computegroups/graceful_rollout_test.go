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
	"errors"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type podDeleteTrackingClient struct {
	client.Client
	statefulSetName  string
	replicaUpdateErr error
	replicasAtDelete int32
	podDeleteCalls   int
}

func (c *podDeleteTrackingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appv1.StatefulSet); ok && c.replicaUpdateErr != nil {
		return c.replicaUpdateErr
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *podDeleteTrackingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		var sts appv1.StatefulSet
		if err := c.Client.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: c.statefulSetName}, &sts); err == nil {
			c.replicasAtDelete = *sts.Spec.Replicas
		}
		c.podDeleteCalls++
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestHandleDeletePodLowersReplicasBeforeDeletingPod(t *testing.T) {
	dcgs, cluster, cg, cgStatus, _, existing := newGracefulScaleDownTestObjects(t)
	trackingClient := &podDeleteTrackingClient{Client: dcgs.K8sclient, statefulSetName: existing.Name}
	dcgs.K8sclient = trackingClient
	podName := existing.Name + "-1"
	ga := &dv1.GracefulAction{
		Type:           dv1.GracefulActionDelete,
		Phase:          dv1.GracefulPhaseDeletePod,
		CurrentPod:     podName,
		CurrentOrdinal: 1,
	}

	if err := dcgs.handleDeletePod(context.Background(), cluster, cg, cgStatus, existing, ga); err != nil {
		t.Fatalf("handleDeletePod failed: %v", err)
	}
	if trackingClient.podDeleteCalls != 1 || trackingClient.replicasAtDelete != 1 {
		t.Fatalf("pod delete calls=%d, replicas at delete=%d; expected one delete at replicas 1", trackingClient.podDeleteCalls, trackingClient.replicasAtDelete)
	}

	live := &appv1.StatefulSet{}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(existing), live); err != nil {
		t.Fatalf("get StatefulSet: %v", err)
	}
	if *live.Spec.Replicas != 1 {
		t.Fatalf("expected StatefulSet replicas 1, got %d", *live.Spec.Replicas)
	}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKey{Namespace: cluster.Namespace, Name: podName}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected drained pod to be deleted after replica update, got %v", err)
	}
	if ga.CurrentPod != "" {
		t.Fatalf("expected action to advance after deleting pod, current pod is %q", ga.CurrentPod)
	}
}

func TestHandleDeletePodKeepsPodWhenReplicaUpdateFails(t *testing.T) {
	dcgs, cluster, cg, cgStatus, _, existing := newGracefulScaleDownTestObjects(t)
	trackingClient := &podDeleteTrackingClient{
		Client:           dcgs.K8sclient,
		statefulSetName:  existing.Name,
		replicaUpdateErr: errors.New("injected StatefulSet update failure"),
	}
	dcgs.K8sclient = trackingClient
	podName := existing.Name + "-1"
	ga := &dv1.GracefulAction{
		Type:           dv1.GracefulActionDelete,
		Phase:          dv1.GracefulPhaseDeletePod,
		CurrentPod:     podName,
		CurrentOrdinal: 1,
	}

	if err := dcgs.handleDeletePod(context.Background(), cluster, cg, cgStatus, existing, ga); err == nil {
		t.Fatal("expected replica update failure")
	}
	if trackingClient.podDeleteCalls != 0 {
		t.Fatalf("expected no pod deletion after replica update failure, got %d calls", trackingClient.podDeleteCalls)
	}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKey{Namespace: cluster.Namespace, Name: podName}, &corev1.Pod{}); err != nil {
		t.Fatalf("expected pod to remain after replica update failure, got %v", err)
	}
	live := &appv1.StatefulSet{}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(existing), live); err != nil {
		t.Fatalf("get StatefulSet: %v", err)
	}
	if *live.Spec.Replicas != 2 {
		t.Fatalf("expected StatefulSet replicas to remain 2, got %d", *live.Spec.Replicas)
	}
	if ga.CurrentPod != podName {
		t.Fatalf("expected action to remain on pod %q, got %q", podName, ga.CurrentPod)
	}
}

func TestHandleDeletePodLowersReplicasWhenPodAlreadyGone(t *testing.T) {
	dcgs, cluster, cg, cgStatus, _, existing := newGracefulScaleDownTestObjects(t)
	baseClient := dcgs.K8sclient
	podName := existing.Name + "-1"
	if err := baseClient.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: podName}}); err != nil {
		t.Fatalf("delete pod fixture: %v", err)
	}
	trackingClient := &podDeleteTrackingClient{Client: baseClient, statefulSetName: existing.Name}
	dcgs.K8sclient = trackingClient
	ga := &dv1.GracefulAction{
		Type:           dv1.GracefulActionDelete,
		Phase:          dv1.GracefulPhaseDeletePod,
		CurrentPod:     podName,
		CurrentOrdinal: 1,
	}

	if err := dcgs.handleDeletePod(context.Background(), cluster, cg, cgStatus, existing, ga); err != nil {
		t.Fatalf("handleDeletePod failed: %v", err)
	}
	live := &appv1.StatefulSet{}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(existing), live); err != nil {
		t.Fatalf("get StatefulSet: %v", err)
	}
	if *live.Spec.Replicas != 1 {
		t.Fatalf("expected StatefulSet replicas 1 after pod was already gone, got %d", *live.Spec.Replicas)
	}
	if ga.CurrentPod != "" {
		t.Fatalf("expected action to advance after missing pod, current pod is %q", ga.CurrentPod)
	}
}

// Pods keep the limit of the Operator that created them. Their drain needs the
// time that be.conf asks for, which the new template contains.
func TestDrainDeadlineFollowsTheConfiguration(t *testing.T) {
	// A proxy on the machine can accept a connection to any host name and then
	// never answer.
	t.Cleanup(func() { connectDorisMaster = mysql.NewDorisMasterSqlDB })
	connectDorisMaster = func(mysql.DBConfig, *mysql.TLSConfig, *corev1.Secret) (*mysql.DB, error) {
		return nil, errors.New("no FE answers")
	}
	for _, tc := range []struct{ pod, configured, want int64 }{{120, 200, 200}, {600, 200, 600}} {
		dcgs, cluster, cg, cgStatus, desired, existing := newGracefulScaleDownTestObjects(t)
		ctx := context.Background()
		pod := &corev1.Pod{}
		if err := dcgs.K8sclient.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: existing.Name + "-1"}, pod); err != nil {
			t.Fatal(err)
		}
		pod.Spec.TerminationGracePeriodSeconds = &tc.pod
		if err := dcgs.K8sclient.Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: beMainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
		if err := dcgs.K8sclient.Status().Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
		existing.Spec.Template.Spec.TerminationGracePeriodSeconds = &tc.pod
		desired.Spec.Template.Spec.TerminationGracePeriodSeconds = &tc.configured
		replicas := int32(1)
		setGracefulAction(existing, &dv1.GracefulAction{Type: dv1.GracefulActionScaleDown, Phase: dv1.GracefulPhaseTriggerDrain, DesiredReplicas: &replicas, DrainTriggered: true,
			CurrentPod: pod.Name, CurrentOrdinal: 1})
		exec := sc.ExecInPod
		sc.ExecInPod = func(context.Context, *rest.Config, string, string, string, []string, time.Duration) (string, string, error) {
			return "", "", nil
		}
		if _, err := dcgs.gracefulRolloutReconcile(ctx, &rest.Config{}, desired, existing, cluster, cg, cgStatus); err != nil {
			t.Fatal(err)
		}
		sc.ExecInPod = exec
		action, err := getGracefulAction(desired)
		if err != nil || action == nil || action.Phase != dv1.GracefulPhaseWaitDrain {
			t.Fatalf("the drain did not start: %+v, %v", action, err)
		}
		if got := action.DeadlineAt.Sub(action.StartedAt.Time); got != time.Duration(tc.want)*time.Second {
			t.Errorf("Pod limit %ds, configured %ds: the drain may take %s, want %ds", tc.pod, tc.configured, got, tc.want)
		}
	}
}

func TestHaltedComputeGroupKeepsItsStrategy(t *testing.T) {
	dcgs, _, _, cgStatus, desired, halted := newGracefulScaleDownTestObjects(t)
	desired.Spec.Replicas = halted.Spec.Replicas
	action := func(st *appv1.StatefulSet) dv1.GracefulActionType {
		if ga := dcgs.detectGracefulAction(st, halted, cgStatus); ga != nil {
			return ga.Type
		}
		return ""
	}
	halted.Status = appv1.StatefulSetStatus{Replicas: 2, UpdatedReplicas: 1, UpdateRevision: "new", CurrentRevision: "old"}
	for _, strategy := range []appv1.StatefulSetUpdateStrategy{{Type: appv1.OnDeleteStatefulSetStrategyType},
		{Type: appv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(1))}}} {
		halted.Spec.UpdateStrategy = strategy
		if got := action(desired); got != "" || !gracefulStatefulSetControlEqual(desired, halted) {
			t.Errorf("the halted rollout goes on: %q, %+v", got, strategy)
		}
	}
	// It goes on as soon as somebody releases it, and the next image ends it.
	halted.Spec.UpdateStrategy = appv1.StatefulSetUpdateStrategy{Type: appv1.RollingUpdateStatefulSetStrategyType}
	if got := action(desired); got != dv1.GracefulActionRollingUpdate {
		t.Errorf("the released rollout does not go on: %q", got)
	}
	halted.Spec.UpdateStrategy = appv1.StatefulSetUpdateStrategy{Type: appv1.OnDeleteStatefulSetStrategyType}
	next := desired.DeepCopy()
	next.Spec.Template.Spec.Containers = []corev1.Container{{Name: beMainContainerName, Image: "doris:next"}}
	if got := action(next); got != dv1.GracefulActionRollingUpdate {
		t.Errorf("the next image does not replace the pods: %q", got)
	}
	halted.Status.UpdatedReplicas = 2
	if gracefulStatefulSetControlEqual(desired, halted) {
		t.Error("the finished rollout must return to the strategy of the Operator")
	}
}

// The cache can lag behind, and something else can replace a pod. The rolling update
// must neither delete a new pod nor take the old one for its replacement.
func TestRollingUpdateTellsPodsApart(t *testing.T) {
	const old, updated = "uid-old", "uid-new"
	for _, tc := range []struct {
		name          string
		phase         dv1.GracefulActionPhase
		initial       string
		pod, revision string
		want          dv1.GracefulActionPhase
		deleted       bool
	}{
		{"delete the drained pod", dv1.GracefulPhaseDeletePod, old, old, "v1", dv1.GracefulPhaseWaitPodReady, true},
		{"already replaced", dv1.GracefulPhaseDeletePod, old, updated, "v2", dv1.GracefulPhaseWaitPodReady, false},
		{"still in the cache", dv1.GracefulPhaseWaitPodReady, old, old, "v1", dv1.GracefulPhaseWaitPodReady, false},
		{"replaced", dv1.GracefulPhaseWaitPodReady, old, updated, "v2", dv1.GracefulPhaseWaitBEAlive, false},
		{"template changed since", dv1.GracefulPhaseWaitPodReady, old, updated, "v1", dv1.GracefulPhaseTriggerDrain, false},
		{"template changed since, waiting for FE", dv1.GracefulPhaseWaitBEAlive, old, updated, "v1", dv1.GracefulPhaseTriggerDrain, false},
		{"template changed back", dv1.GracefulPhaseTriggerDrain, "", updated, "v2", dv1.GracefulPhaseWaitPodReady, false},
		{"template changed back, 26.0.1 could not delete the pod", dv1.GracefulPhaseDeletePod, old, old, "v2", dv1.GracefulPhaseWaitPodReady, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dcgs, cluster, cg, cgStatus, desired, existing := newGracefulScaleDownTestObjects(t)
			calls := stubExecInPod(t, "", nil)
			ctx := context.Background()
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: existing.Name + "-1"}
			if err := dcgs.K8sclient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: types.UID(tc.pod), Labels: map[string]string{appv1.StatefulSetRevisionLabel: tc.revision}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					ContainerStatuses: []corev1.ContainerStatus{{Name: beMainContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
			if err := dcgs.K8sclient.Create(ctx, pod); err != nil {
				t.Fatal(err)
			}
			existing.Status.UpdateRevision = "v2"
			ga := &dv1.GracefulAction{Type: dv1.GracefulActionRollingUpdate, Phase: tc.phase, TargetRevision: "v2", CurrentPod: key.Name, CurrentOrdinal: 1, InitialPodUID: tc.initial}
			if err := dcgs.runGracefulStateMachine(ctx, &rest.Config{}, cluster, cg, cgStatus, desired, existing, ga); err != nil {
				t.Fatal(err)
			}
			if ga.Phase != tc.want || ga.CurrentPod != key.Name || ga.CurrentOrdinal != 1 {
				t.Errorf("got phase %s of pod %q, want %s", ga.Phase, ga.CurrentPod, tc.want)
			}
			if gone := apierrors.IsNotFound(dcgs.K8sclient.Get(ctx, key, &corev1.Pod{})); gone != tc.deleted {
				t.Errorf("deleted=%t, want %t", gone, tc.deleted)
			}
			if len(*calls) != 0 {
				t.Errorf("a command ran in the pod: %v", *calls)
			}
		})
	}
}
