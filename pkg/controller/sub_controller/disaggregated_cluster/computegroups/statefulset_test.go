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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/jmoiron/sqlx"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDropBackendEnsuringAbsent(t *testing.T) {
	tests := []struct {
		name        string
		dropErr     error
		showRows    *sqlmock.Rows
		showErr     error
		noVerify    bool
		wantErrText string
	}{
		{
			name:     "drop error but backend is absent",
			showRows: sqlmock.NewRows([]string{"Host", "HeartbeatPort"}),
		},
		{
			// MS no longer has the node, while FE still lists it until its next cloud cluster check.
			name:     "meta service no longer has the node",
			dropErr:  errors.New("Error 1105 (HY000): errCode = 2, detailMessage = failed to alter backends errorCode: CLUSTER_NOT_FOUND msg: not found ,can not find to drop nodes by cloud_unique_id=1:1:x"),
			noVerify: true,
		},
		{
			name: "drop error and backend is still present",
			showRows: sqlmock.NewRows([]string{"Host", "HeartbeatPort"}).
				AddRow("test-be-2.test-be-internal.default.svc.cluster.local", 9050),
			wantErrText: "backend is still present",
		},
		{
			name:        "drop error and verification fails",
			showErr:     errors.New("show backends failed"),
			wantErrText: "verify backend state failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mysqlDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock new failed: %v", err)
			}
			db := &mysql.DB{DB: sqlx.NewDb(mysqlDB, "mysql")}
			defer db.Close()

			target := &mysql.Backend{Host: "test-be-2.test-be-internal.default.svc.cluster.local", HeartbeatPort: 9050}
			dropErr := tt.dropErr
			if dropErr == nil {
				dropErr = errors.New("drop failed")
			}
			mock.ExpectExec("ALTER SYSTEM DROPP BACKEND").WillReturnError(dropErr)
			if !tt.noVerify {
				showExpectation := mock.ExpectQuery("show backends")
				if tt.showErr != nil {
					showExpectation.WillReturnError(tt.showErr)
				} else {
					showExpectation.WillReturnRows(tt.showRows)
				}
			}

			err = dropBackendEnsuringAbsent(db, target)
			if tt.wantErrText == "" && err != nil {
				t.Fatalf("expected success, got: %v", err)
			}
			if tt.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrText)) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErrText, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestDroppedBackendIsNotDroppedAgainWhileFEListsIt(t *testing.T) {
	dcgs := &DisaggregatedComputeGroupsController{dropped: &sync.Map{}}
	node := &mysql.Backend{Host: "ddc-cg1-2.ddc-cg1.ns.svc.cluster.local", HeartbeatPort: 9050, BackendID: "10003"}
	if dcgs.droppedRecently(node) {
		t.Fatalf("a backend that was never dropped must be dropped")
	}
	dcgs.rememberDropped(node)
	if !dcgs.droppedRecently(node) {
		t.Fatalf("a backend dropped a moment ago must not be dropped again")
	}
	// A registration with a new BackendId is a different backend.
	again := *node
	again.BackendID = "10004"
	if dcgs.droppedRecently(&again) {
		t.Fatalf("a backend that registered again must be dropped")
	}
	dcgs.dropped.Store(droppedKey(node), time.Now().Add(-droppedTTL))
	if dcgs.droppedRecently(node) {
		t.Fatalf("a backend still listed after the FE check interval must be dropped again")
	}
	// A controller built without the cache, as in some tests, never skips.
	if (&DisaggregatedComputeGroupsController{}).droppedRecently(node) {
		t.Fatalf("no cache means no skipped DROPP")
	}
}

// The graceful scale-down drops the backend of the Pod it deletes, and the
// scale-in that follows lists the same backend while FE still shows it. Only
// the first sends DROPP.
func TestBackendIsDroppedOnceAcrossScaleInPaths(t *testing.T) {
	mysqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new failed: %v", err)
	}
	db := &mysql.DB{DB: sqlx.NewDb(mysqlDB, "mysql")}
	defer db.Close()
	dcgs := &DisaggregatedComputeGroupsController{dropped: &sync.Map{}}
	node := &mysql.Backend{Host: "ddc-cg1-2.ddc-cg1.ns.svc.cluster.local", HeartbeatPort: 9050, BackendID: "10003"}
	mock.ExpectExec("ALTER SYSTEM DROPP BACKEND").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := dcgs.dropBackendOnce(db, node); err != nil {
		t.Fatalf("first drop: %v", err)
	}
	listed := *node
	if err := dcgs.dropBackendOnce(db, &listed); err != nil {
		t.Fatalf("second drop: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func Test_NewPodTemplateSpec_TerminationGracePeriodSeconds(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ddc",
			Namespace: "default",
		},
	}
	cg := &dv1.ComputeGroup{
		UniqueId: "cg1",
		CommonSpec: dv1.CommonSpec{
			Replicas: pointer.Int32(1),
			Image:    "apache/doris:be-4.1.6",
		},
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	defaults := dcgs.NewPodTemplateSpec(ddc, map[string]string{}, nil, cg)
	if got := pointer.Int64Deref(defaults.Spec.TerminationGracePeriodSeconds, -1); got != 200 {
		t.Fatalf("expected 200 seconds by default, got %d", got)
	}
	pts := dcgs.NewPodTemplateSpec(ddc, map[string]string{}, map[string]interface{}{resource.GRACE_SHUTDOWN_WAIT_SECONDS: "120", resource.GRACE_SHUTDOWN_POST_DELAY_SECONDS: "45"}, cg)
	if pts.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("expected BE terminationGracePeriodSeconds")
	}
	if *pts.Spec.TerminationGracePeriodSeconds != 215 {
		t.Errorf("expected BE terminationGracePeriodSeconds=%d, got %d", 215, *pts.Spec.TerminationGracePeriodSeconds)
	}
	foundRuntimeVolume := false
	for _, v := range pts.Spec.Volumes {
		if v.Name == gracefulRuntimeVolumeName && v.EmptyDir != nil {
			foundRuntimeVolume = true
			break
		}
	}
	if !foundRuntimeVolume {
		t.Fatalf("expected pod template to include emptyDir volume %q", gracefulRuntimeVolumeName)
	}
	foundRuntimeMount := false
	for _, c := range pts.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, vm := range c.VolumeMounts {
			if vm.Name == gracefulRuntimeVolumeName && vm.MountPath == gracefulRuntimeMountPath {
				foundRuntimeMount = true
				break
			}
		}
	}
	if !foundRuntimeMount {
		t.Fatalf("expected compute container to mount %q at %q", gracefulRuntimeVolumeName, gracefulRuntimeMountPath)
	}
	foundPodInfoMount := false
	for _, c := range pts.Spec.Containers {
		if c.Name != resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME {
			continue
		}
		for _, vm := range c.VolumeMounts {
			if vm.Name == resource.POD_INFO_VOLUME_NAME && vm.MountPath == resource.POD_INFO_PATH {
				foundPodInfoMount = true
				break
			}
		}
	}
	if !foundPodInfoMount {
		t.Fatalf("expected compute container to keep podinfo mount %q at %q", resource.POD_INFO_VOLUME_NAME, resource.POD_INFO_PATH)
	}
}

func Test_newSpecificEnvs_AlwaysUseFQDNHostType(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ddc",
			Namespace: "default",
		},
	}
	cg := &dv1.ComputeGroup{
		UniqueId: "cg1",
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	envs := dcgs.newSpecificEnvs(ddc, cg)

	if got := findEnvValue(envs, "HOST_TYPE"); got != resource.START_MODEL_FQDN {
		t.Fatalf("expected HOST_TYPE=%s, got %s", resource.START_MODEL_FQDN, got)
	}
}

func findEnvValue(envs []corev1.EnvVar, name string) string {
	for _, env := range envs {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func TestComputeGroupRolloutStatus(t *testing.T) {
	for _, tc := range []struct {
		name           string
		updated, ready int32
		want           dv1.Phase
	}{
		{"mixed", 1, 3, dv1.Reconciling},
		{"still starting", 3, 2, dv1.Reconciling},
		{"terminating", 2, 2, dv1.Reconciling},
		{"wrong owner", 2, 2, dv1.Reconciling},
		{"stale generation", 0, 3, dv1.Reconciling},
		{"stale write marker", 0, 3, dv1.Reconciling},
		{"graceful", 3, 3, dv1.GracefulRolling},
		{"decommission", 3, 3, dv1.Decommissioning},
		{"complete", 3, 3, dv1.Ready},
		{"admission has rewritten an image", 3, 3, dv1.Ready},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ddc := newTestDDC()
			ddc.Generation = 7
			ddc.Annotations = map[string]string{fmt.Sprintf(dv1.UpdateStatefulsetName, "doris-cg1"): "true"}
			ddc.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "cg1", CommonSpec: dv1.CommonSpec{Image: "be:new", Replicas: pointer.Int32(3)}}}
			ddc.Status.ComputeGroupStatuses = []dv1.ComputeGroupStatus{{UniqueId: "cg1", StatefulsetName: "doris-cg1", ComputeGroupId: "id", Phase: dv1.Ready}}
			ctrl := &DisaggregatedComputeGroupsController{}
			sts := ctrl.NewStatefulset(ddc, &ddc.Spec.ComputeGroups[0], nil)
			sts.UID = "sts"
			sts.Generation = 4
			sts.Annotations = map[string]string{dv1.UpdateStatefulsetGeneration: "7"}
			sts.Status = appv1.StatefulSetStatus{ObservedGeneration: 4, UpdateRevision: "new", CurrentRevision: "old"}
			switch tc.name {
			case "stale generation":
				sts.Status.ObservedGeneration--
			case "stale write marker":
				sts.Annotations[dv1.UpdateStatefulsetGeneration] = "6"
			case "graceful":
				sts.Annotations[gracefulActionAnnotation] = `{"type":"RollingUpdate","phase":"WaitBEAlive"}`
			case "decommission":
				sts.Annotations[decommissionActionAnnotation] = "active"
			}
			objects := []client.Object{sts}
			for i := 0; i < 3; i++ {
				labels := ctrl.newCGPodsSelector(ddc.Name, "cg1")
				labels[appv1.StatefulSetRevisionLabel] = "new"
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", sts.Name, i), Namespace: ddc.Namespace, Labels: labels,
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
					Spec:   *sts.Spec.Template.Spec.DeepCopy(),
					Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
				}
				if tc.name == "mixed" && i < 2 {
					labels[appv1.StatefulSetRevisionLabel] = "old"
				}
				if i == 0 {
					switch tc.name {
					case "still starting":
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
					case "terminating":
						now := metav1.Now()
						pod.DeletionTimestamp = &now
						pod.Finalizers = []string{"test"}
					case "wrong owner":
						pod.OwnerReferences[0].UID = "another"
					case "admission has rewritten an image":
						pod.Spec.Containers[0].Image = "mirror.example/be:new"
					}
				}
				objects = append(objects, pod)
			}
			ctrl.K8sclient = fake.NewClientBuilder().WithObjects(objects...).Build()
			if err := ctrl.UpdateComponentStatus(ddc); err != nil {
				t.Fatal(err)
			}
			got := ddc.Status.ComputeGroupStatuses[0]
			health := ddc.Status.ClusterHealth
			if got.Phase != tc.want || got.AvailableReplicas != tc.ready || got.UpdatedReplicas != tc.updated ||
				health.CGAvailableCount != 1 || (health.CGFullAvailableCount == 1) != (tc.want == dv1.Ready) {
				t.Fatalf("unexpected group status %+v, health %+v", got, health)
			}
		})
	}
}

func TestNewStatefulset_UsesDefaultRollingUpdateStrategy(t *testing.T) {
	ddc := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris",
			Namespace: "default",
		},
	}
	replicas := int32(3)
	cg := &dv1.ComputeGroup{
		UniqueId: "cg1",
		CommonSpec: dv1.CommonSpec{
			Replicas: &replicas,
			Image:    "apache/doris:be-4.1.6",
		},
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	st := dcgs.NewStatefulset(ddc, cg, map[string]interface{}{})

	if st.Spec.UpdateStrategy.Type == appv1.OnDeleteStatefulSetStrategyType {
		t.Fatalf("expected default strategy not to be %s", appv1.OnDeleteStatefulSetStrategyType)
	}
	if st.Spec.UpdateStrategy.Type != appv1.RollingUpdateStatefulSetStrategyType {
		t.Fatalf("expected update strategy %s, got %s", appv1.RollingUpdateStatefulSetStrategyType, st.Spec.UpdateStrategy.Type)
	}
	if st.Spec.UpdateStrategy.RollingUpdate == nil {
		t.Fatalf("expected rollingUpdate config to be preserved")
	}
}

func TestGracefulRolloutReconcile_DisablesGracefulActionWhenSentinelUnsupported(t *testing.T) {
	dcgs, cluster, cg, cgStatus, desired, existing := newGracefulScaleDownTestObjects(t)
	oldExecInPod := sc.ExecInPod
	t.Cleanup(func() { sc.ExecInPod = oldExecInPod })
	sc.ExecInPod = func(context.Context, *rest.Config, string, string, string, []string, time.Duration) (string, string, error) {
		return "", "missing sentinel", fmt.Errorf("unsupported sentinel")
	}

	skipApply, err := dcgs.gracefulRolloutReconcile(context.Background(), &rest.Config{}, desired, existing, cluster, cg, cgStatus)
	if err != nil {
		t.Fatalf("gracefulRolloutReconcile failed: %v", err)
	}
	if skipApply {
		t.Fatalf("expected normal StatefulSet apply when sentinel is unsupported")
	}
	if desired.Spec.UpdateStrategy.Type == appv1.OnDeleteStatefulSetStrategyType {
		t.Fatalf("expected desired StatefulSet to keep non-OnDelete strategy")
	}
	if gracefulAnnotationValue(desired) != "" {
		t.Fatalf("expected no graceful action annotation, got %q", gracefulAnnotationValue(desired))
	}
	if cgStatus.Phase == dv1.GracefulScaling {
		t.Fatalf("expected compute group phase not to enter %s", dv1.GracefulScaling)
	}
}

func TestGracefulRolloutReconcile_EnablesGracefulActionWhenSentinelSupported(t *testing.T) {
	dcgs, cluster, cg, cgStatus, desired, existing := newGracefulScaleDownTestObjects(t)
	oldExecInPod := sc.ExecInPod
	t.Cleanup(func() { sc.ExecInPod = oldExecInPod })
	sc.ExecInPod = func(context.Context, *rest.Config, string, string, string, []string, time.Duration) (string, string, error) {
		return "supported", "", nil
	}

	skipApply, err := dcgs.gracefulRolloutReconcile(context.Background(), &rest.Config{}, desired, existing, cluster, cg, cgStatus)
	if err != nil {
		t.Fatalf("gracefulRolloutReconcile failed: %v", err)
	}
	if !skipApply {
		t.Fatalf("expected graceful action to skip normal StatefulSet apply")
	}
	if desired.Spec.UpdateStrategy.Type != appv1.OnDeleteStatefulSetStrategyType {
		t.Fatalf("expected update strategy %s, got %s", appv1.OnDeleteStatefulSetStrategyType, desired.Spec.UpdateStrategy.Type)
	}
	ga, err := getGracefulAction(desired)
	if err != nil {
		t.Fatalf("getGracefulAction failed: %v", err)
	}
	if ga == nil {
		t.Fatalf("expected graceful action annotation")
	}
	if ga.Type != dv1.GracefulActionScaleDown {
		t.Fatalf("expected graceful action type %s, got %s", dv1.GracefulActionScaleDown, ga.Type)
	}
	if cgStatus.Phase != dv1.GracefulScaling {
		t.Fatalf("expected compute group phase %s, got %s", dv1.GracefulScaling, cgStatus.Phase)
	}
}

func TestGracefulRolloutReconcileCancelsUntouchedScaleDownAfterScaleUp(t *testing.T) {
	dcgs, cluster, cg, cgStatus, desired, existing := newGracefulScaleDownTestObjects(t)
	requestedReplicas := int32(2)
	desired.Spec.Replicas = &requestedReplicas
	storedDesiredReplicas := int32(1)
	setGracefulAction(existing, &dv1.GracefulAction{
		Type:            dv1.GracefulActionScaleDown,
		Phase:           dv1.GracefulPhaseTriggerDrain,
		DesiredReplicas: &storedDesiredReplicas,
	})
	if err := dcgs.K8sclient.Update(context.Background(), existing.DeepCopy()); err != nil {
		t.Fatalf("update existing StatefulSet: %v", err)
	}

	skipApply, err := dcgs.gracefulRolloutReconcile(context.Background(), &rest.Config{}, desired, existing, cluster, cg, cgStatus)
	if err != nil {
		t.Fatalf("gracefulRolloutReconcile failed: %v", err)
	}
	if skipApply {
		t.Fatal("expected untouched scale-down action to be cancelled")
	}
	if cgStatus.Phase != dv1.Reconciling {
		t.Fatalf("expected phase %s, got %s", dv1.Reconciling, cgStatus.Phase)
	}

	live := &appv1.StatefulSet{}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(existing), live); err != nil {
		t.Fatalf("get live StatefulSet: %v", err)
	}
	if hasGracefulAction(live) {
		t.Fatalf("expected graceful action annotation to be cleared, got %q", gracefulAnnotationValue(live))
	}
}

func TestUpdateStatefulSetReplicasUpdatesLiveAndCachedState(t *testing.T) {
	dcgs, _, _, _, _, existing := newGracefulScaleDownTestObjects(t)

	if err := dcgs.updateStatefulSetReplicas(context.Background(), existing, 1); err != nil {
		t.Fatalf("updateStatefulSetReplicas failed: %v", err)
	}
	if got := *existing.Spec.Replicas; got != 1 {
		t.Fatalf("expected cached StatefulSet replicas 1, got %d", got)
	}

	live := &appv1.StatefulSet{}
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(existing), live); err != nil {
		t.Fatalf("get live StatefulSet: %v", err)
	}
	if got := *live.Spec.Replicas; got != 1 {
		t.Fatalf("expected live StatefulSet replicas 1, got %d", got)
	}
}

func TestGetOperationTypeDoesNotRetryScaleDownAfterScaleUp(t *testing.T) {
	desired := newGracefulTestStatefulSet("default", "doris-cg1", 3)
	existing := newGracefulTestStatefulSet("default", "doris-cg1", 3)
	if got := getOperationType(desired, existing, dv1.ScaleDownFailed); got != "" {
		t.Fatalf("expected no scale-down when desired equals existing, got %q", got)
	}

	*desired.Spec.Replicas = 2
	if got := getOperationType(desired, existing, dv1.ScaleDownFailed); got != "scaleDown" {
		t.Fatalf("expected replica difference to trigger scale-down, got %q", got)
	}
}

func TestFinalizeGracefulAction_KeepsOnDeleteStrategy(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add appv1 scheme: %v", err)
	}

	sts := &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris-cg1",
			Namespace: "default",
			Annotations: map[string]string{
				gracefulActionAnnotation: `{"type":"RollingUpdate","phase":"Done"}`,
			},
		},
		Spec: appv1.StatefulSetSpec{
			UpdateStrategy: appv1.StatefulSetUpdateStrategy{
				Type: appv1.OnDeleteStatefulSetStrategyType,
			},
		},
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sts.DeepCopy()).Build()

	if err := dcgs.finalizeGracefulAction(context.Background(), sts); err != nil {
		t.Fatalf("finalizeGracefulAction failed: %v", err)
	}

	if sts.Spec.UpdateStrategy.Type != appv1.OnDeleteStatefulSetStrategyType {
		t.Fatalf("expected in-memory update strategy %s, got %s", appv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	}

	live := &appv1.StatefulSet{}
	live.Namespace = sts.Namespace
	live.Name = sts.Name
	if err := dcgs.K8sclient.Get(context.Background(), client.ObjectKeyFromObject(live), live); err != nil {
		t.Fatalf("get live statefulset failed: %v", err)
	}
	if live.Spec.UpdateStrategy.Type != appv1.OnDeleteStatefulSetStrategyType {
		t.Fatalf("expected live update strategy %s, got %s", appv1.OnDeleteStatefulSetStrategyType, live.Spec.UpdateStrategy.Type)
	}
	if live.Annotations[gracefulActionAnnotation] != "" {
		t.Fatalf("expected graceful action annotation cleared, got %q", live.Annotations[gracefulActionAnnotation])
	}
}

func TestShouldFinalizeGracefulActionForOnDeleteRollingUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add appv1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}

	replicas := int32(2)
	selector := map[string]string{
		dv1.DorisDisaggregatedClusterName:          "doris",
		dv1.DorisDisaggregatedComputeGroupUniqueId: "cg1",
		dv1.DorisDisaggregatedPodType:              "compute",
	}
	sts := &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris-cg1",
			Namespace: "default",
		},
		Spec: appv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selector},
		},
		Status: appv1.StatefulSetStatus{
			CurrentRevision: "rev-old",
			UpdateRevision:  "rev-new",
		},
	}

	pod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris-cg1-0",
			Namespace: "default",
			Labels: map[string]string{
				dv1.DorisDisaggregatedClusterName:          "doris",
				dv1.DorisDisaggregatedComputeGroupUniqueId: "cg1",
				dv1.DorisDisaggregatedPodType:              "compute",
				resource.POD_CONTROLLER_REVISION_HASH_KEY:  "rev-old",
			},
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris-cg1-1",
			Namespace: "default",
			Labels: map[string]string{
				dv1.DorisDisaggregatedClusterName:          "doris",
				dv1.DorisDisaggregatedComputeGroupUniqueId: "cg1",
				dv1.DorisDisaggregatedPodType:              "compute",
				resource.POD_CONTROLLER_REVISION_HASH_KEY:  "rev-new",
			},
		},
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sts, pod0, pod1).Build()

	ga := &dv1.GracefulAction{
		Type:           dv1.GracefulActionRollingUpdate,
		Phase:          dv1.GracefulPhaseDone,
		TargetRevision: "rev-new",
	}

	finished, err := dcgs.shouldFinalizeGracefulAction(context.Background(), sts, ga)
	if err != nil {
		t.Fatalf("shouldFinalizeGracefulAction failed: %v", err)
	}
	if finished {
		t.Fatalf("expected finalize gate blocked while outdated pod exists")
	}

	pod0.Labels[resource.POD_CONTROLLER_REVISION_HASH_KEY] = "rev-new"
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sts, pod0, pod1).Build()

	finished, err = dcgs.shouldFinalizeGracefulAction(context.Background(), sts, ga)
	if err != nil {
		t.Fatalf("shouldFinalizeGracefulAction failed after revision update: %v", err)
	}
	if !finished {
		t.Fatalf("expected finalize gate pass once no outdated pod remains, even if currentRevision still lags")
	}
}

func TestHandleWaitPodReadyTimeoutExtendsDeadline(t *testing.T) {
	dcgs := &DisaggregatedComputeGroupsController{}
	cluster := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris",
			Namespace: "default",
		},
	}
	cg := &dv1.ComputeGroup{UniqueId: "cg1"}
	cgStatus := &dv1.ComputeGroupStatus{StatefulsetName: "doris-cg1"}
	est := &appv1.StatefulSet{}
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	ga := &dv1.GracefulAction{
		Type:       dv1.GracefulActionRollingUpdate,
		Phase:      dv1.GracefulPhaseWaitPodReady,
		CurrentPod: "doris-cg1-0",
		StartedAt:  past,
		DeadlineAt: past,
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).Build()
	dcgs.K8srecorder = record.NewFakeRecorder(10)

	before := ga.DeadlineAt
	if err := dcgs.handleWaitPodReady(context.Background(), cluster, cg, cgStatus, est, ga); err != nil {
		t.Fatalf("handleWaitPodReady failed: %v", err)
	}
	if !strings.Contains(ga.LastMessage, "Timed out waiting for replacement pod") {
		t.Fatalf("expected timeout message, got %q", ga.LastMessage)
	}
	if !ga.DeadlineAt.After(before.Time) {
		t.Fatalf("expected deadline extended, before=%s after=%s", before.Time, ga.DeadlineAt.Time)
	}
	if ga.Phase != dv1.GracefulPhaseWaitPodReady {
		t.Fatalf("expected phase to stay WaitPodReady, got %s", ga.Phase)
	}
}

func TestBackendProcessEpoch(t *testing.T) {
	be := &mysql.Backend{
		Status: `{"isShutdown":false,"processEpoch":"177","be_start_time":"177"}`,
	}
	epoch, ok := backendProcessEpoch(be)
	if !ok {
		t.Fatalf("expected process epoch to be parsed")
	}
	if epoch != "177" {
		t.Fatalf("expected epoch 177, got %q", epoch)
	}
}

func newGracefulScaleDownTestObjects(t *testing.T) (*DisaggregatedComputeGroupsController, *dv1.DorisDisaggregatedCluster, *dv1.ComputeGroup, *dv1.ComputeGroupStatus, *appv1.StatefulSet, *appv1.StatefulSet) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add appv1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}

	cluster := &dv1.DorisDisaggregatedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "doris",
			Namespace: "default",
		},
	}
	replicas := int32(1)
	cg := &dv1.ComputeGroup{
		UniqueId: "cg1",
		CommonSpec: dv1.CommonSpec{
			Replicas: &replicas,
			Image:    "apache/doris:be-4.1.6",
		},
	}
	cgStatus := &dv1.ComputeGroupStatus{
		UniqueId:        cg.UniqueId,
		StatefulsetName: cluster.GetCGStatefulsetName(cg),
		Replicas:        2,
		Phase:           dv1.Ready,
	}

	desired := newGracefulTestStatefulSet(cluster.Namespace, cgStatus.StatefulsetName, 1)
	existing := newGracefulTestStatefulSet(cluster.Namespace, cgStatus.StatefulsetName, 2)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cgStatus.StatefulsetName + "-1",
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				dv1.DorisDisaggregatedClusterName:          cluster.Name,
				dv1.DorisDisaggregatedComputeGroupUniqueId: cg.UniqueId,
				dv1.DorisDisaggregatedPodType:              "compute",
				resource.POD_CONTROLLER_REVISION_HASH_KEY:  "rev-old",
			},
		},
	}

	dcgs := &DisaggregatedComputeGroupsController{}
	dcgs.K8sclient = fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(existing.DeepCopy(), pod).Build()
	dcgs.K8srecorder = record.NewFakeRecorder(10)

	return dcgs, cluster, cg, cgStatus, desired, existing
}

func newGracefulTestStatefulSet(namespace, name string, replicas int32) *appv1.StatefulSet {
	labels := map[string]string{
		dv1.DorisDisaggregatedClusterName:          "doris",
		dv1.DorisDisaggregatedComputeGroupUniqueId: "cg1",
		dv1.DorisDisaggregatedPodType:              "compute",
	}
	return &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: appv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			UpdateStrategy: appv1.StatefulSetUpdateStrategy{
				Type: appv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appv1.RollingUpdateStatefulSetStrategy{
					Partition: pointer.Int32(0),
				},
			},
		},
		Status: appv1.StatefulSetStatus{
			CurrentRevision: "rev-old",
			UpdateRevision:  "rev-old",
		},
	}
}

// Removing one group while another is waiting to render can leave the number
// of status entries unchanged. The old entry must not satisfy the new spec.
func TestComputeGroupRolloutUsesDesiredGroups(t *testing.T) {
	ddc := newTestDDC()
	ddc.Spec.ComputeGroups = []dv1.ComputeGroup{
		{UniqueId: "new"},
		{UniqueId: "scaled", CommonSpec: dv1.CommonSpec{Image: "be:new", Replicas: pointer.Int32(0)}},
	}
	ddc.Status.ComputeGroupStatuses = []dv1.ComputeGroupStatus{
		{UniqueId: "removed", ComputeGroupId: "old", Phase: dv1.Ready, AvailableReplicas: 3},
		{UniqueId: "scaled", ComputeGroupId: "id", StatefulsetName: "doris-scaled", Phase: dv1.Scaling},
	}
	ctrl := &DisaggregatedComputeGroupsController{}
	sts := ctrl.NewStatefulset(ddc, &ddc.Spec.ComputeGroups[1], nil)
	sts.Status.UpdateRevision = "new"
	ctrl.K8sclient = fake.NewClientBuilder().WithObjects(sts).Build()
	if err := ctrl.UpdateComponentStatus(ddc); err != nil {
		t.Fatal(err)
	}
	health := ddc.Status.ClusterHealth
	if health.CGCount != 2 || health.CGFullAvailableCount != 1 || health.CGAvailableCount != 0 {
		t.Fatalf("wrong counts for a missing group and an intentionally empty group: %+v", health)
	}
}

func TestComputeGroupRolloutReadFailureRevokesReady(t *testing.T) {
	ddc := newTestDDC()
	ddc.Spec.ComputeGroups = []dv1.ComputeGroup{{UniqueId: "cg"}}
	ddc.Status.ComputeGroupStatuses = []dv1.ComputeGroupStatus{{
		UniqueId: "cg", StatefulsetName: "doris-cg", ComputeGroupId: "id", Phase: dv1.Ready, UpdatedReplicas: 1,
	}}
	ctrl := &DisaggregatedComputeGroupsController{}
	ctrl.K8sclient = fake.NewClientBuilder().Build()
	if err := ctrl.UpdateComponentStatus(ddc); err == nil {
		t.Fatal("expected missing StatefulSet")
	}
	got := ddc.Status.ComputeGroupStatuses[0]
	if got.Phase == dv1.Ready || got.UpdatedReplicas != 0 || ddc.Status.ClusterHealth.CGFullAvailableCount != 0 {
		t.Fatalf("stale completion after read failure: %+v", got)
	}
}

func TestLegacyComputeGroupScalePreservesTemplate(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		ctx := context.Background()
		cluster := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Name: "warehouse", Namespace: "ns", UID: "cluster"}}
		group := &dv1.ComputeGroup{UniqueId: "batch", CommonSpec: dv1.CommonSpec{Image: "be:old", Replicas: pointer.Int32(2)}}
		cluster.Status.ComputeGroupStatuses = []dv1.ComputeGroupStatus{{UniqueId: group.UniqueId}}
		dc := &DisaggregatedComputeGroupsController{}
		original := dc.NewStatefulset(cluster, group, nil)
		delete(original.Annotations, resource.AffinityPolicyAnnotation)
		original.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector.MatchLabels = nil
		dc.K8sclient = fake.NewClientBuilder().WithObjects(original).Build()
		dc.K8srecorder = record.NewFakeRecorder(10)
		if graceful {
			dc.RestConfig = &rest.Config{}
		}
		reconcile := func() *appv1.StatefulSet {
			t.Helper()
			desired := dc.NewStatefulset(cluster, group, nil)
			if _, err := dc.reconcileStatefulset(ctx, desired, cluster, group); err != nil {
				t.Fatal(err)
			}
			var result appv1.StatefulSet
			if err := dc.K8sclient.Get(ctx, client.ObjectKeyFromObject(original), &result); err != nil {
				t.Fatal(err)
			}
			return &result
		}
		for _, replicas := range []int32{2, 3, 3} {
			group.Replicas = pointer.Int32(replicas)
			actual := reconcile()
			if *actual.Spec.Replicas != replicas || !equality.Semantic.DeepEqual(actual.Spec.Template, original.Spec.Template) || hasGracefulAction(actual) {
				t.Fatalf("graceful=%t: scaling to %d must leave the template and drain state untouched", graceful, replicas)
			}
		}
		group.Image = "be:new"
		desired := dc.NewStatefulset(cluster, group, nil)
		resource.PreserveLegacySpread(desired, original, dv1.DorisDisaggregatedComputeGroupUniqueId)
		if !dc.statefulSetSpecChanged(desired, original) {
			t.Fatal("missed an image change")
		}
		dc.RestConfig = nil
		got := reconcile()
		sel := got.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector
		if sel.MatchLabels[dv1.DorisDisaggregatedClusterName] != cluster.Name {
			t.Fatal("image change must adopt scoped rule")
		}
		group.EnableDefaultAffinity = pointer.Bool(false)
		if got := reconcile(); got.Spec.Template.Spec.Affinity != nil {
			t.Fatal("explicit false did not remove the compute group preference")
		}

	}
}
