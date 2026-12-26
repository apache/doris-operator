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
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ sc.DisaggregatedSubController = &DisaggregatedFEController{}

var (
	disaggregatedFEController = "disaggregatedFEController"
)

type DisaggregatedFEController struct {
	sc.DisaggregatedSubDefaultController
	showFrontends func(context.Context, *v1.DorisDisaggregatedCluster) ([]*mysql.Frontend, error)
}

func New(mgr ctrl.Manager) *DisaggregatedFEController {
	return &DisaggregatedFEController{
		DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
			K8sclient:      mgr.GetClient(),
			APIReader:      mgr.GetAPIReader(),
			K8srecorder:    k8s.NewDedupRecorder(mgr.GetEventRecorderFor(disaggregatedFEController)),
			ControllerName: disaggregatedFEController},
	}
}

func (dfc *DisaggregatedFEController) Sync(ctx context.Context, obj client.Object, volumes *sc.ExpansionReport) error {
	ddc := obj.(*v1.DorisDisaggregatedCluster)
	conflicts := ddc.ServiceNameConflicts(nil)
	if err := conflicts[ddc.GetFEInternalServiceName()]; err != nil {
		return condition.Block(condition.ReasonInvalidConfiguration, err)
	}
	if err := conflicts[ddc.GetFEServiceName()]; err != nil {
		return condition.Block(condition.ReasonInvalidConfiguration, err)
	}
	//deploying fe when ms is available.
	if !dfc.msAvailable(ddc) {
		return condition.Wait(string(sc.WaitMetaServiceAvailable), fmt.Errorf("waiting for a ready Meta Service endpoint before checking FE"))
	}

	dfc.CheckSecretMountPath(ddc, ddc.Spec.FeSpec.Secrets)
	dfc.CheckSecretExist(ctx, ddc, ddc.Spec.FeSpec.Secrets)

	if ddc.Spec.FeSpec.Replicas == nil {
		klog.Errorf("disaggregatedFEController sync disaggregatedDorisCluster namespace=%s,name=%s ,The number of disaggregated fe replicas is nil and has been corrected to the default value %d", ddc.Namespace, ddc.Name, v1.DefaultFeReplicaNumber)
		dfc.K8srecorder.Event(ddc, string(sc.EventNormal), string(sc.FESpecSetError), "The number of disaggregated fe replicas is nil and has been corrected to the default value 2")
		ddc.Spec.FeSpec.Replicas = &v1.DefaultFeReplicaNumber
	}

	electionNumber := ddc.GetElectionNumber()

	if *(ddc.Spec.FeSpec.Replicas) < electionNumber {
		dfc.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.FESpecSetError), "The number of disaggregated fe ElectionNumber is large than Replicas, Replicas has been corrected to the correct minimum value")
		klog.Errorf("disaggregatedFEController Sync disaggregatedDorisCluster namespace=%s,name=%s ,The number of disaggregated fe ElectionNumber(%d) is large than Replicas(%d), Replicas has been corrected to the correct minimum value", ddc.Namespace, ddc.Name, electionNumber, *(ddc.Spec.FeSpec.Replicas))
		ddc.Spec.FeSpec.Replicas = &electionNumber
	}

	confMap, err := dfc.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return err
	}
	svcInternal := dfc.newInternalService(ddc, confMap)
	svc := dfc.newService(ddc, confMap)

	st, err := dfc.RenderStatefulSet(ctx, ddc, confMap)
	if err != nil {
		return err
	}
	if resource.IsDisaggregatedFEIPMode(confMap) {
		if err := dfc.CheckDisaggregatedFEAddressMode(ctx, ddc, dfc.feConfigMapName(ddc), confMap, st, func() ([]*mysql.Frontend, error) {
			return dfc.readFrontends(ctx, ddc, confMap)
		}); err != nil {
			return err
		}
	}
	sc.CheckSystemInitialization(dfc.K8srecorder, ddc, st, false)
	//initial fe status on start. in resource process step, may be use the status record the process.
	dfc.initialFEStatus(ddc)

	event, err := dfc.DefaultReconcileService(ctx, ddc, svcInternal)
	if err != nil {
		if event != nil {
			dfc.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
		}
		klog.Errorf("disaggregatedFEController reconcile internal service namespace %s name %s failed, err=%s", svc.Namespace, svc.Name, err.Error())
		return err
	}

	event, err = dfc.DefaultReconcileService(ctx, ddc, svc)
	if err != nil {
		if event != nil {
			dfc.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
		}
		klog.Errorf("disaggregatedFEController reconcile service namespace %s name %s failed, err=%s", svc.Namespace, svc.Name, err.Error())
		return err
	}

	// Keep Service repair active while an FE image change waits for BE.
	if err := sc.CheckFrontendUpgrade(ctx, dfc.reader(), ddc); err != nil {
		if sc.IsBackendUpgradePending(err) {
			dfc.K8srecorder.Event(ddc, string(sc.EventNormal), sc.WaitBackendUpgrade, err.Error())
		}
		return err
	}

	if grace := st.Spec.Template.Spec.TerminationGracePeriodSeconds; grace != nil && *grace < resource.DEFAULT_FE_TERMINATION_GRACE_PERIOD_SECONDS {
		dfc.K8srecorder.Eventf(ddc, corev1.EventTypeWarning, "ShortFEGracePeriod", "FE termination grace of %ds is below the default %ds and may interrupt running queries", *grace, resource.DEFAULT_FE_TERMINATION_GRACE_PERIOD_SECONDS)
	}
	if err := volumes.Collect(dfc.PrepareClaims(ctx, ddc, st)); err != nil {
		return err
	}
	event, err = dfc.reconcileStatefulset(ctx, st, ddc)
	if _, held := condition.From(err); held {
		return err
	}
	if err != nil {
		if event != nil {
			dfc.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
		}
		klog.Errorf("disaggregatedFEController reconcile statefulset namespace %s name %s failed, err=%s", st.Namespace, st.Name, err.Error())
		return err
	}

	return nil
}

func (dfc *DisaggregatedFEController) msAvailable(ddc *v1.DorisDisaggregatedCluster) bool {
	endpoints := corev1.Endpoints{}
	if err := dfc.K8sclient.Get(context.Background(), types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetMSServiceName()}, &endpoints); err != nil {
		klog.Infof("DisaggregatedFEController Sync wait meta service name %s available occur failed %s\n", ddc.GetMSServiceName(), err.Error())
		return false
	}

	for _, sub := range endpoints.Subsets {
		if len(sub.Addresses) > 0 {
			return true
		}
	}
	return false
}

func (dfc *DisaggregatedFEController) ClearResources(ctx context.Context, obj client.Object) (bool, error) {
	ddc := obj.(*v1.DorisDisaggregatedCluster)

	if err := dfc.recycleResources(ctx, ddc); err != nil {
		klog.Errorf("DisaggregatedFE ClearResources RecycleResources failed, namespace %s name %s, err:%s.", ddc.Namespace, ddc.Name, err.Error())
		return false, err
	}

	statefulsetName := ddc.GetFEStatefulsetName()
	serviceName := ddc.GetFEServiceName()
	serviceInternalName := ddc.GetFEInternalServiceName()

	if ddc.DeletionTimestamp.IsZero() {
		return true, nil
	}

	if err := k8s.DeleteService(ctx, dfc.K8sclient, ddc.Namespace, serviceName); err != nil {
		klog.Errorf("disaggregatedFEController delete service namespace %s name %s failed, err=%s", ddc.Namespace, serviceName, err.Error())
		dfc.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.FEServiceDeleteFailed), err.Error())
		return false, err
	}

	if err := k8s.DeleteService(ctx, dfc.K8sclient, ddc.Namespace, serviceInternalName); err != nil {
		klog.Errorf("disaggregatedFEController delete internal service namespace %s name %s failed, err=%s", ddc.Namespace, serviceInternalName, err.Error())
		dfc.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.FEServiceDeleteFailed), err.Error())
		return false, err
	}

	if err := k8s.DeleteStatefulset(ctx, dfc.K8sclient, ddc.Namespace, statefulsetName); err != nil {
		klog.Errorf("disaggregatedFEController delete statefulset namespace %s name %s failed, err=%s", ddc.Namespace, statefulsetName, err.Error())
		dfc.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.FEStatefulsetDeleteFailed), err.Error())
		return false, err
	}

	return true, nil
}

func (dfc *DisaggregatedFEController) GetControllerName() string {
	return disaggregatedFEController
}

// podIsFollower if fe pod name has tail: '-n', n is less than electionNumber is follower
func (dfc *DisaggregatedFEController) podIsFollower(podName, stfName string, electionNumber int) bool {
	if !strings.HasPrefix(podName, stfName+"-") {
		return false
	}
	suffix := podName[len(stfName)+1:]
	num, err := strconv.Atoi(suffix)
	if err != nil {
		return false
	}
	return num < electionNumber
}

func (dfc *DisaggregatedFEController) UpdateComponentStatus(obj client.Object) error {
	ddc := obj.(*v1.DorisDisaggregatedCluster)
	status := &ddc.Status.FEStatus
	if status.Phase == v1.Ready {
		status.Phase = v1.Reconciling
	}
	sts := &appv1.StatefulSet{}
	key := types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetFEStatefulsetName()}
	if err := dfc.reader().Get(context.Background(), key, sts); err != nil {
		return err
	}
	spec := &ddc.Spec.FeSpec
	rollout, err := dfc.ObserveRollout(ddc, sts, dfc.newFEPodsSelector(ddc.Name),
		resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME, spec.Image, ptr.Deref(spec.Replicas, v1.DefaultFeReplicaNumber))
	if err != nil {
		return err
	}
	electionNumber := ddc.GetElectionNumber()
	var voters int32
	for _, pod := range rollout.Ready {
		if dfc.podIsFollower(pod.Name, sts.Name, int(electionNumber)) {
			voters++
		}
	}
	ddc.Status.ClusterHealth.FeAvailable = voters > 0
	status.AvailableStatus = v1.UnAvailable
	if voters > 0 {
		status.AvailableStatus = v1.Available
	}
	_, active := sts.Annotations[feActionKey]
	switch {
	case active || (sts.Spec.UpdateStrategy.Type == appv1.OnDeleteStatefulSetStrategyType && !resource.RolloutPaused(sts) &&
		sts.Status.UpdateRevision != "" && sts.Spec.Replicas != nil && rollout.Updated < *sts.Spec.Replicas):
		status.Phase = v1.GracefulRolling
	case rollout.Pending == "" && voters == electionNumber:
		status.Phase = v1.Ready
	}
	return nil
}

// initial fe status before sync resources. status changing with sync steps, and generate the last status by classify pods.
func (dfc *DisaggregatedFEController) initialFEStatus(ddc *v1.DorisDisaggregatedCluster) {
	switch ddc.Status.FEStatus.Phase {
	case v1.Reconciling, v1.ScaleDownFailed, v1.Scaling, v1.GracefulRolling:
		return
	}
	feStatus := v1.FEStatus{
		Phase:     v1.Reconciling,
		ClusterId: fmt.Sprintf("%d", ddc.GetInstanceHashId()),
	}
	ddc.Status.FEStatus = feStatus
}

func (dfc *DisaggregatedFEController) reconcileStatefulset(ctx context.Context, st *appv1.StatefulSet, cluster *v1.DorisDisaggregatedCluster) (*sc.Event, error) {
	var est appv1.StatefulSet
	if err := dfc.reader().Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &est); apierrors.IsNotFound(err) {
		if err = k8s.CreateStatefulSet(ctx, dfc.K8sclient, st); err != nil {
			klog.Errorf("disaggregatedFEController reconcileStatefulset create statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
			return &sc.Event{Type: sc.EventWarning, Reason: sc.FECreateResourceFailed, Message: err.Error()}, err
		}

		return nil, nil
	} else if err != nil {
		klog.Errorf("disaggregatedFEController reconcileStatefulset get statefulset failed, namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return nil, err
	}

	if err := k8s.ValidateResourceOwner(cluster, &est); err != nil {
		return nil, err
	}

	// Do not decommission observers, prune their claims or overwrite the
	// active template while an FE is being replaced.
	if cluster.DeletionTimestamp.IsZero() && est.DeletionTimestamp.IsZero() {
		if err := dfc.reconcileRollout(ctx, cluster, st, &est); err != nil {
			cluster.Status.FEStatus.Phase = v1.GracefulRolling
			return nil, err
		}
	}

	var replicas int32
	if cluster.Spec.FeSpec.Replicas != nil {
		replicas = *cluster.Spec.FeSpec.Replicas
	}
	electionNumber := cluster.GetElectionNumber()
	if replicas < electionNumber {
		dfc.K8srecorder.Event(cluster, string(sc.EventWarning), string(sc.FESpecSetError), "The number of disaggregated fe ElectionNumber is large than Replicas, Replicas has been corrected to the correct minimum value")
		klog.Errorf("disaggregatedFEController reconcileStatefulset disaggregatedDorisCluster namespace=%s,name=%s ,The number of disaggregated fe ElectionNumber(%d) is large than Replicas(%d)", cluster.Namespace, cluster.Name, electionNumber, *(cluster.Spec.FeSpec.Replicas))
		cluster.Spec.FeSpec.Replicas = &electionNumber
		st.Spec.Replicas = &electionNumber
	}

	// fe scale check and set FEStatus phase
	willRemovedAmount := replicas - *(est.Spec.Replicas)

	//  if fe scale, drop fe node by http
	if willRemovedAmount < 0 || cluster.Status.FEStatus.Phase == v1.ScaleDownFailed {
		if err := dfc.dropFEBySQLClient(ctx, dfc.K8sclient, cluster); err != nil {
			cluster.Status.FEStatus.Phase = v1.ScaleDownFailed
			klog.Errorf("ScaleDownFE failed, err:%s ", err.Error())
			return &sc.Event{Type: sc.EventWarning, Reason: sc.FEHTTPFailed, Message: err.Error()},
				err
		}
		cluster.Status.FEStatus.Phase = v1.Scaling
	}

	return dfc.applyStatefulSet(ctx, st, cluster)
}

func (dfc *DisaggregatedFEController) applyStatefulSet(ctx context.Context, st *appv1.StatefulSet, cluster *v1.DorisDisaggregatedCluster) (*sc.Event, error) {
	if err := k8s.ApplyStatefulSetWithReader(ctx, dfc.K8sclient, dfc.APIReader, st, func(new, est *appv1.StatefulSet) bool {
		dfc.RestrictConditionsEqual(new, est)
		//store annotations "doris.disaggregated.cluster/generation={generation}" on statefulset
		//store annotations "doris.disaggregated.cluster/update-{uniqueid}=true/false" on DorisDisaggregatedCluster
		equal := resource.StatefulsetDeepEqualWithKey(new, est, v1.DisaggregatedSpecHashValueAnnotation, false)
		if !equal {
			if len(new.Annotations) == 0 {
				new.Annotations = map[string]string{}
			}
			st_annos := (resource.Annotations)(new.Annotations)
			st_annos.Add(v1.UpdateStatefulsetGeneration, strconv.FormatInt(cluster.Generation, 10))
			if len(cluster.Annotations) == 0 {
				cluster.Annotations = map[string]string{}
			}
			ddc_annos := (resource.Annotations)(cluster.Annotations)
			msUniqueIdKey := strings.ToLower(fmt.Sprintf(v1.UpdateStatefulsetName, cluster.GetFEStatefulsetName()))
			ddc_annos.Add(msUniqueIdKey, "true")
		}
		return equal
	}); err != nil {
		klog.Errorf("disaggregatedFEController reconcileStatefulset apply statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return &sc.Event{Type: sc.EventWarning, Reason: sc.FEApplyResourceFailed, Message: err.Error()}, err
	}
	return nil, nil
}

// RecycleResources pvc resource for fe recycle
func (dfc *DisaggregatedFEController) recycleResources(ctx context.Context, ddc *v1.DorisDisaggregatedCluster) error {
	if ddc.Spec.FeSpec.PersistentVolume != nil || len(ddc.Spec.FeSpec.PersistentVolumes) != 0 {
		return dfc.listAndDeletePersistentVolumeClaim(ctx, ddc)
	}
	return nil
}

func (dfc *DisaggregatedFEController) masterDB(ctx context.Context, cluster *v1.DorisDisaggregatedCluster, confMap map[string]interface{}) (*mysql.DB, error) {
	adminUserName, password, err := dfc.GetManagementAdminUserAndPWD(ctx, cluster)
	if err != nil {
		return nil, err
	}

	host := cluster.GetFEVIPAddresss()
	queryPort := resource.GetPort(confMap, resource.QUERY_PORT)
	tlsConfig, secretName := dfc.DisaggregatedSubDefaultController.FindSecretTLSConfig(confMap, cluster)
	var secret *corev1.Secret
	if secretName != "" {
		secret, err = k8s.GetSecret(ctx, dfc.K8sclient, cluster.Namespace, secretName)
		if err != nil {
			return nil, err
		}
	}

	dbConf := mysql.DBConfig{
		User:     adminUserName,
		Password: password,
		Host:     host,
		Port:     strconv.FormatInt(int64(queryPort), 10),
		Database: "mysql",
		Timeout:  5 * time.Second,
	}
	return mysql.NewDorisMasterSqlDB(dbConf, tlsConfig, secret)
}

// dropFEBySQLClient only delete the fe nodes whose pod number is greater than the expected number (cluster.Spec.FeSpec.Replicas) by calling the drop_node interface
func (dfc *DisaggregatedFEController) dropFEBySQLClient(ctx context.Context, k8sclient client.Client, cluster *v1.DorisDisaggregatedCluster) error {
	confMap, err := dfc.GetConfigValuesFromConfigMaps(cluster.Namespace, resource.FE_RESOLVEKEY, cluster.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return err
	}
	masterDBClient, err := dfc.masterDB(ctx, cluster, confMap)
	if err != nil {
		klog.Errorf("NewDorisMasterSqlDB failed, get fe node connection err:%s", err.Error())
		return err
	}
	defer masterDBClient.Close()

	allObserves, err := masterDBClient.GetObservers()
	if err != nil {
		klog.Errorf("dropFEFromSQLClient failed, GetObservers err:%s", err.Error())
		return err
	}

	// means: needRemovedAmount = allobservers - (replicas - election)
	electionNumber := cluster.GetElectionNumber()
	needRemovedAmount := int32(len(allObserves)) - *(cluster.Spec.FeSpec.Replicas) + electionNumber
	if needRemovedAmount <= 0 {
		klog.Errorf("dropFEFromSQLClient failed, Observers number(%d) is not larger than scale number(%d) ", len(allObserves), *(cluster.Spec.FeSpec.Replicas)-electionNumber)
		return nil
	}

	// get will delete Observes
	var frontendMap map[int]*mysql.Frontend // frontendMap key is fe pod index ,value is frontend
	stsName := cluster.GetFEStatefulsetName()

	if !resource.IsDisaggregatedFEIPMode(confMap) { // use host
		frontendMap, err = mysql.BuildSeqNumberToFrontendMap(allObserves, nil, stsName)
		if err != nil {
			klog.Errorf("dropFEFromSQLClient failed, buildSeqNumberToFrontend err:%s", err.Error())
			return nil
		}
	} else { // use ip, which is deprecated; only clusters that already run in IP mode get here
		podMap := make(map[string]string) // key is pod ip, value is pod name
		pods, err := k8s.GetPods(ctx, k8sclient, cluster.Namespace, dfc.newFEPodsSelector(cluster.Name))
		if err != nil {
			klog.Errorf("dropFEFromSQLClient failed, GetPods err:%s", err)
			return nil
		}
		for _, item := range pods.Items {
			if strings.HasPrefix(item.GetName(), stsName) {
				podMap[item.Status.PodIP] = item.GetName()
			}
		}
		frontendMap, err = mysql.BuildSeqNumberToFrontendMap(allObserves, podMap, stsName)
		if err != nil {
			klog.Errorf("dropFEFromSQLClient failed, buildSeqNumberToFrontend err:%s", err.Error())
			return nil
		}
	}
	observes := mysql.FindNeedDeletedObservers(frontendMap, needRemovedAmount)
	// drop node and return
	return masterDBClient.DropObserver(observes)
}

// feConfigMapName returns the ConfigMap whose fe.conf the FE uses.
func (dfc *DisaggregatedFEController) feConfigMapName(ddc *v1.DorisDisaggregatedCluster) string {
	if configMap := dfc.ConfigFile(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps); configMap != nil {
		return configMap.Name
	}
	return ""
}

// checkVolumes returns the settings for the volumes. It holds an FE whose
// metadata can be inside the containers, because a volume is at the default
// directory instead of meta_dir.
func (dfc *DisaggregatedFEController) checkVolumes(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, confMap map[string]interface{}) (map[string]interface{}, bool, error) {
	var live appv1.StatefulSet
	key := types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetFEStatefulsetName()}
	if err := dfc.K8sclient.Get(ctx, key, &live); err != nil {
		return confMap, false, client.IgnoreNotFound(err)
	}
	var placed []string
	for _, volume := range ddc.Spec.FeSpec.PersistentVolumes {
		placed = append(placed, volume.MountPaths...)
	}
	if err := resource.CheckDefaultDirectory(&live, resource.FE_RESOLVEKEY, dfc.feConfigMapName(ddc), []string{dfc.GetFEMetaPath(confMap)}, placed,
		"set meta_dir to "+dfc.GetFEMetaPath(nil)); err != nil {
		return nil, false, condition.Block("StorageMigrationRequired", err)
	}
	settings, keep := dfc.VolumeSettings(&live, confMap, v1.DisaggregatedFE, &ddc.Spec.FeSpec.CommonSpec)
	return settings, keep, nil
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (dfc *DisaggregatedFEController) RenderStatefulSet(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, confMap map[string]interface{}) (*appv1.StatefulSet, error) {
	if ddc.Spec.FeSpec.Replicas == nil || *ddc.Spec.FeSpec.Replicas < ddc.GetElectionNumber() {
		replicas := v1.DefaultFeReplicaNumber
		if ddc.Spec.FeSpec.Replicas != nil {
			replicas = *ddc.Spec.FeSpec.Replicas
		}
		replicas = max(replicas, ddc.GetElectionNumber())
		ddc.Spec.FeSpec.Replicas = &replicas
	}
	// The template also depends on the configuration of the Meta Service.
	if _, err := dfc.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.MS_RESOLVEKEY, ddc.Spec.MetaService.ConfigMaps); err != nil {
		return nil, err
	}
	volumes, keep, err := dfc.checkVolumes(ctx, ddc, confMap)
	if err != nil {
		return nil, err
	}
	st := dfc.NewStatefulset(ddc, volumes)
	resource.MarkDefaultVolumes(st, keep)
	dfc.RemindSkippedSettings(ddc, st.Name, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
	init := resource.DisaggregatedSystemInitialization(&ddc.Spec.FeSpec.CommonSpec)
	if err := runtimeuser.Prepare(ctx, dfc.K8sclient, dfc.K8srecorder, ddc, st, init, ddc.Spec.FeSpec.VolumePermissionMigration); err != nil {
		return nil, err
	}
	if err := feheap.Prepare(ddc, st, ddc.Spec.FeSpec.HeapMemory, confMap); err != nil {
		return nil, err
	}
	if err := runtimeconfig.Prepare(ctx, dfc.K8sclient, dfc.K8srecorder, ddc, st, confMap); err != nil {
		return nil, err
	}
	if err := resource.MountManagementCSI(st, ddc); err != nil {
		return nil, err
	}
	return resource.WithPodExtensions(st, &ddc.Spec.FeSpec.PodExtensions, "spec.feSpec")
}
