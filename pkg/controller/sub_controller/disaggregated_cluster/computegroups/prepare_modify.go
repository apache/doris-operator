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
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// holdReplicas keeps the count of est in st if it cannot change yet, and returns
// the ScaleInHeld error that says why.
func (dcgs *DisaggregatedComputeGroupsController) holdReplicas(ctx context.Context, st, est *appv1.StatefulSet, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) (held, err error) {
	current, want := *est.Spec.Replicas, *st.Spec.Replicas
	if want > current {
		// A pod whose backend has left Doris does not join again while it runs. The
		// StatefulSet must stop it before the same ordinal can start anew.
		var pods corev1.PodList
		if err := dcgs.K8sclient.List(ctx, &pods, client.InNamespace(est.Namespace), client.MatchingLabels(dcgs.newCGPodsSelector(cluster.Name, cg.UniqueId))); err != nil {
			return nil, err
		}
		for _, pod := range pods.Items {
			if int32(extractOrdinal(pod.Name)) >= current && pod.DeletionTimestamp.IsZero() {
				st.Spec.Replicas = ptr.To(current)
				return &sc.ScaleInHeld{Err: condition.Wait(condition.ReasonWaitReplicas,
					fmt.Errorf("%s gets %d replicas after Pod %s of the last scale-in has stopped", est.Name, want, pod.Name))}, nil
			}
		}
		if held := dcgs.waitForRemoval(ctx, cluster, est.Name, current, want); held != nil {
			st.Spec.Replicas = ptr.To(current)
			return held, nil
		}
		return nil, nil
	}
	if action, err := getGracefulAction(est); want == current || err != nil || gracefulScaleDownPodStarted(action) {
		return nil, err
	}
	// Ask Doris before a backend stops. Its registration can then be removed, and
	// until then the user can still take the scale-in back.
	for i := range cluster.Status.ComputeGroupStatuses {
		if status := &cluster.Status.ComputeGroupStatuses[i]; status.UniqueId == cg.UniqueId {
			if err := dcgs.findComputeGroupId(ctx, cluster, est, status); err != nil {
				return sc.HoldScaleIn(est, st, cannotAskDoris, err), nil
			}
		}
	}
	return nil, nil
}

// findComputeGroupId asks Doris for the id of a compute group, and stores it if
// the status has none. It stays empty if none of the backends has joined Doris.
func (dcgs *DisaggregatedComputeGroupsController) findComputeGroupId(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster, est *appv1.StatefulSet, status *dv1.ComputeGroupStatus) error {
	ids, err := dcgs.computeGroupIds(ctx, cluster)
	if err != nil {
		return err
	}
	if status.ComputeGroupId = cmp.Or(status.ComputeGroupId, ids[est.Name]); status.ComputeGroupId == "" && est.Status.ReadyReplicas != 0 {
		// An FE that has just started lists no backends yet.
		return condition.Wait(condition.ReasonWaitReplicas, errors.New("the FE does not list any of them yet, although some of the Pods are ready"))
	}
	return nil
}

// holdForGracefulAction keeps the count of est in st while a graceful action owns
// the pod lifecycle.
func (dcgs *DisaggregatedComputeGroupsController) holdForGracefulAction(ctx context.Context, st, est *appv1.StatefulSet) error {
	if *st.Spec.Replicas == *est.Spec.Replicas {
		return nil
	}
	action, err := getGracefulAction(est)
	if err != nil {
		return err
	}
	problem := "its rolling update goes first"
	if action.Type == dv1.GracefulActionScaleDown {
		problem = "its last scale-in goes first"
	}
	cause := dcgs.stoppedRollout(ctx, est)
	if cause == nil {
		cause = condition.Wait(condition.ReasonWaitReplicas, errors.New(cmp.Or(action.LastMessage, string(action.Phase))))
	}
	return sc.HoldScaleIn(est, st, problem, cause)
}

// waitForRemoval returns a ScaleInHeld error while FE still lists a backend of
// the pods from ordinal first up to end that has just been dropped. A pod that
// starts now would find itself in that list and not join Doris.
func (dcgs *DisaggregatedComputeGroupsController) waitForRemoval(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster, sts string, first, end int32) error {
	returns := func(host string) bool {
		pod, _, _ := strings.Cut(host, ".")
		ordinal := int32(extractOrdinal(pod))
		return pod == fmt.Sprintf("%s-%d", sts, ordinal) && first <= ordinal && ordinal < end
	}
	recent := false
	if dcgs.dropped != nil {
		dcgs.dropped.Range(func(key, at any) bool {
			recent = returns(key.(string)) && time.Since(at.(time.Time)) < droppedTTL
			return !recent
		})
	}
	if !recent {
		return nil
	}
	wait := func(err error) error {
		return &sc.ScaleInHeld{Err: condition.Wait(condition.ReasonWaitReplicas,
			fmt.Errorf("%s gets %d replicas after the backends of the last scale-in are gone from Doris: %w", sts, end, err))}
	}
	db, err := dcgs.getMasterSqlClient(ctx, cluster)
	if err != nil {
		return wait(err)
	}
	defer db.Close()
	nodes, err := db.ShowBackends()
	if err != nil {
		return wait(err)
	}
	for _, node := range nodes {
		if returns(node.Host) && dcgs.droppedRecently(node) {
			return wait(fmt.Errorf("the master FE still lists %s", node.Host))
		}
	}
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) preApplyStatefulSet(ctx context.Context, st, est *appv1.StatefulSet, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) error {
	var cgStatus *dv1.ComputeGroupStatus
	uniqueId := cg.UniqueId
	for i := range cluster.Status.ComputeGroupStatuses {
		if cluster.Status.ComputeGroupStatuses[i].UniqueId == uniqueId {
			cgStatus = &cluster.Status.ComputeGroupStatuses[i]
			break
		}
	}
	optType := getOperationType(st, est, cgStatus.Phase)

	switch optType {
	case "scaleDown":
		if handsOver(cluster, cg) {
			return nil // The persistent MS-driven state machine owns this operation.
		}
		err := dcgs.scaleOut(ctx, cgStatus, cluster, cg)
		if err != nil {
			return err
		}
	default:
		// default do nothing, not need pre ApplyStatefulSet
	}

	return nil

}

func (dcgs *DisaggregatedComputeGroupsController) scaleOut(ctx context.Context, cgStatus *dv1.ComputeGroupStatus, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) error {
	sqlClient, err := dcgs.getMasterSqlClient(ctx, cluster)
	if err != nil {
		klog.Errorf("ScaleOut getMasterSqlClient failed, get fe master node connection err:%s", err.Error())
		return err
	}
	defer sqlClient.Close()

	cgKeepAmount := *cg.Replicas
	cgid := cgStatus.ComputeGroupId

	if err := dcgs.scaledOutBENodesByDrop(sqlClient, cgid, cgKeepAmount); err != nil {
		cgStatus.Phase = dv1.ScaleDownFailed
		return err
	}
	cgStatus.Phase = dv1.Scaling
	// return nil will apply sts
	return nil
}

func getOperationType(st, est *appv1.StatefulSet, _ dv1.Phase) string {
	//Should not check 'phase == dv1.Ready', because the default value of the state initialization is Reconciling in the new Reconcile
	// *st.Spec.Replicas < *est.Spec.Replicas represents need initial scaleDown, it belongs to the start phase.
	if *(st.Spec.Replicas) < *(est.Spec.Replicas) {
		return "scaleDown"
	}
	return ""
}

func (dcgs *DisaggregatedComputeGroupsController) scaledOutBENodesByDrop(
	masterDBClient *mysql.DB,
	cgid string,
	cgKeepAmount int32) error {

	dropNodes, err := getScaledOutBENode(masterDBClient, cgid, cgKeepAmount)
	if err != nil {
		klog.Errorf("scaledOutBENodesByDrop getScaledOutBENode cgid %s failed, err:%s ", cgid, err.Error())
		return err
	}

	if len(dropNodes) == 0 {
		return nil
	}
	for _, node := range dropNodes {
		if err := dcgs.dropBackendOnce(masterDBClient, node); err != nil {
			klog.Errorf("scaledOutBENodesByDrop cgid %s DropBENode failed, err:%s ", cgid, err.Error())
			return err
		}
	}
	return nil
}

// dropBackendOnce drops a backend unless it was dropped during the last
// minute. FE lists a dropped backend until its next cloud cluster check, and
// sending DROPP again only produces CLUSTER_NOT_FOUND errors. The scale-in and
// the graceful scale-down both drop through it, so neither sends DROPP again
// for a backend that the other has just dropped.
func (dcgs *DisaggregatedComputeGroupsController) dropBackendOnce(sqlClient *mysql.DB, node *mysql.Backend) error {
	if dcgs.droppedRecently(node) {
		return nil
	}
	if err := dropBackendEnsuringAbsent(sqlClient, node); err != nil {
		return err
	}
	dcgs.rememberDropped(node)
	return nil
}

// droppedTTL covers FE's cloud cluster check (cloud_cluster_check_interval_second,
// 10 seconds by default) with a margin. A backend that FE still lists after it
// is dropped again.
const droppedTTL = time.Minute

func droppedKey(node *mysql.Backend) string {
	return fmt.Sprintf("%s:%d/%s", node.Host, node.HeartbeatPort, node.BackendID)
}

func (dcgs *DisaggregatedComputeGroupsController) droppedRecently(node *mysql.Backend) bool {
	if dcgs.dropped == nil {
		return false
	}
	if v, ok := dcgs.dropped.Load(droppedKey(node)); ok && time.Since(v.(time.Time)) < droppedTTL {
		return true
	}
	return false
}

func (dcgs *DisaggregatedComputeGroupsController) rememberDropped(node *mysql.Backend) {
	if dcgs.dropped == nil {
		return
	}
	now := time.Now()
	dcgs.dropped.Range(func(k, v any) bool {
		if now.Sub(v.(time.Time)) >= droppedTTL {
			dcgs.dropped.Delete(k)
		}
		return true
	})
	dcgs.dropped.Store(droppedKey(node), now)
}

// droppedInMetaService reports MS's answer for a node it no longer has, for
// example after an earlier DROPP that FE has not synchronized yet. FE removes
// the backend at its next cloud cluster check.
func droppedInMetaService(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "CLUSTER_NOT_FOUND") && strings.Contains(msg, "can not find to drop nodes")
}

func dropBackendEnsuringAbsent(sqlClient *mysql.DB, target *mysql.Backend) error {
	if target == nil {
		return errors.New("drop backend target is nil")
	}

	dropErr := sqlClient.DropBE([]*mysql.Backend{target})
	if dropErr == nil {
		return nil
	}
	if droppedInMetaService(dropErr) {
		klog.Infof("drop backend %s:%d: the meta service no longer has the node; FE removes it at its next cloud cluster check", target.Host, target.HeartbeatPort)
		return nil
	}

	backends, verifyErr := sqlClient.ShowBackends()
	if verifyErr != nil {
		return fmt.Errorf("drop backend %s:%d failed: %w; verify backend state failed: %v",
			target.Host, target.HeartbeatPort, dropErr, verifyErr)
	}
	for _, backend := range backends {
		if backend.Host == target.Host && backend.HeartbeatPort == target.HeartbeatPort {
			return fmt.Errorf("drop backend %s:%d failed and backend is still present: %w",
				target.Host, target.HeartbeatPort, dropErr)
		}
	}

	klog.Infof("drop backend %s:%d returned an error but the backend is already absent", target.Host, target.HeartbeatPort)
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) getMasterSqlClient(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster) (*mysql.DB, error) {
	// get user and password
	adminUserName, password, err := dcgs.GetManagementAdminUserAndPWD(ctx, cluster)
	if err != nil {
		return nil, err
	}

	// get host and port
	// When the operator and dcr are deployed in different namespace, it will be inaccessible, so need to add the dcr svc namespace
	host := cluster.GetFEVIPAddresss()
	confMap, err := dcgs.GetConfigValuesFromConfigMaps(cluster.Namespace, resource.FE_RESOLVEKEY, cluster.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return nil, err
	}
	queryPort := resource.GetPort(confMap, resource.QUERY_PORT)

	// connect to doris sql to get master node
	// It may not be the master, or even the node that needs to be deleted, causing the deletion SQL to fail.
	dbConf := mysql.DBConfig{
		User:     adminUserName,
		Password: password,
		Host:     host,
		Port:     strconv.FormatInt(int64(queryPort), 10),
		Database: "mysql",
		Timeout:  queryTimeout,
	}
	tlsConfig, secretName := dcgs.DisaggregatedSubDefaultController.FindSecretTLSConfig(confMap, cluster)
	secret, err := k8s.GetSecret(ctx, dcgs.K8sclient, cluster.Namespace, secretName)
	if tlsConfig != nil && err != nil {
		return nil, err
	}

	// Connect to the master and run the SQL statement of system admin, because it is not excluded that the user can shrink be and fe at the same time
	masterDBClient, err := connectDorisMaster(dbConf, tlsConfig, secret)
	if err != nil {
		klog.Errorf("getMasterSqlClient NewDorisMasterSqlDB failed for ddc %s namespace %s, get fe node connection err:%s", cluster.Namespace, cluster.Name, err.Error())
		return nil, err
	}
	return masterDBClient, nil
}

func getScaledOutBENode(
	masterDBClient *mysql.DB,
	cgid string,
	cgKeepAmount int32) ([]*mysql.Backend, error) {

	allBackends, err := masterDBClient.GetBackendsByComputeGroupId(cgid)
	if err != nil {
		klog.Errorf("scaledOutBEPreprocessing failed,  cgid %s ShowBackends err:%s", cgid, err.Error())
		return nil, err
	}

	var dropNodes []*mysql.Backend
	for i := range allBackends {
		node := allBackends[i]
		split := strings.Split(node.Host, ".")
		splitCGIDArr := strings.Split(split[0], "-")
		podNum, err := strconv.Atoi(splitCGIDArr[len(splitCGIDArr)-1])
		if err != nil {
			klog.Errorf("scaledOutBEPreprocessing  cgid %s splitCGIDArr can not split host : %s,err:%s", cgid, node.Host, err.Error())
			return nil, err
		}
		if podNum >= int(cgKeepAmount) {
			dropNodes = append(dropNodes, node)
		}
	}
	return dropNodes, nil
}
