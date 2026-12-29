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

package metaservice

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type DisaggregatedMSController struct {
	sc.DisaggregatedSubDefaultController
}

func (dms *DisaggregatedMSController) ClearResources(ctx context.Context, obj client.Object) (bool, error) {
	ddc := obj.(*v1.DorisDisaggregatedCluster)

	statefulsetName := ddc.GetMSStatefulsetName()
	serviceName := ddc.GetMSServiceName()

	if ddc.DeletionTimestamp.IsZero() {
		return true, nil
	}

	if err := k8s.DeleteService(ctx, dms.K8sclient, ddc.Namespace, serviceName); err != nil {
		klog.Errorf("dms controller delete service namespace %s name %s failed, err=%s", ddc.Namespace, serviceName, err.Error())
		dms.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.MSServiceDeletedFailed), err.Error())
		return false, err
	}

	if err := k8s.DeleteStatefulset(ctx, dms.K8sclient, ddc.Namespace, statefulsetName); err != nil {
		klog.Errorf("dms controller delete statefulset namespace %s name %s failed, err=%s", ddc.Namespace, statefulsetName, err.Error())
		dms.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.MSStatefulsetDeleteFailed), err.Error())
		return false, err
	}

	return true, nil
}

func (dms *DisaggregatedMSController) GetControllerName() string {
	return dms.ControllerName
}

func (dms *DisaggregatedMSController) UpdateComponentStatus(obj client.Object) error {
	ddc := obj.(*v1.DorisDisaggregatedCluster)

	msSpec := ddc.Spec.MetaService
	confMap, err := dms.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.MS_RESOLVEKEY, msSpec.ConfigMaps)
	if err != nil {
		return err
	}
	port := resource.GetPort(confMap, resource.BRPC_LISTEN_PORT)
	msEndPoint := ddc.GetMSServiceName() + "." + ddc.Namespace + ":" + strconv.Itoa(int(port))
	ddc.Status.MetaServiceStatus.MetaServiceEndpoint = msEndPoint
	token := resource.DefaultMsToken
	if v, ok := confMap[resource.DefaultMsTokenKey]; ok {
		token = v.(string)
	}
	ddc.Status.MetaServiceStatus.MsToken = token

	status := &ddc.Status.MetaServiceStatus
	status.Phase = v1.Reconciling
	sts, err := dms.RolloutStatefulSet(ddc, ddc.GetMSStatefulsetName())
	if err != nil {
		return err
	}
	rollout, err := dms.ObserveRollout(ddc, sts, dms.newMSPodsSelector(ddc.Name),
		resource.DISAGGREGATED_MS_MAIN_CONTAINER_NAME, msSpec.Image, ptr.Deref(msSpec.Replicas, v1.DefaultMetaserviceNumber))
	if err != nil {
		return err
	}
	status.AvailableStatus = v1.UnAvailable
	if len(rollout.Ready) > 0 {
		status.AvailableStatus = v1.Available
	}
	if rollout.Pending == "" {
		status.Phase = v1.Ready
	}
	return nil
}

var _ sc.DisaggregatedSubController = &DisaggregatedMSController{}

var (
	metaServiceController = "metaServiceController"
)

func New(mgr ctrl.Manager) *DisaggregatedMSController {
	return &DisaggregatedMSController{
		sc.DisaggregatedSubDefaultController{
			K8sclient:      mgr.GetClient(),
			APIReader:      mgr.GetAPIReader(),
			K8srecorder:    k8s.NewDedupRecorder(mgr.GetEventRecorderFor(metaServiceController)),
			ControllerName: metaServiceController,
		}}
}

func (dms *DisaggregatedMSController) Sync(ctx context.Context, obj client.Object, volumes *sc.ExpansionReport) error {
	ddc := obj.(*v1.DorisDisaggregatedCluster)
	conflicts := ddc.ServiceNameConflicts(nil)
	if err := conflicts[ddc.GetMSServiceName()]; err != nil {
		return condition.Block(condition.ReasonInvalidConfiguration, err)
	}
	msSpec := ddc.Spec.MetaService
	confMap, err := dms.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.MS_RESOLVEKEY, msSpec.ConfigMaps)
	if err != nil {
		return err
	}
	used, err := dms.MetaServicePort(ctx, ddc, resource.GetPort(confMap, resource.BRPC_LISTEN_PORT))
	if err != nil {
		return err
	}
	svc := dms.newService(ddc, confMap)
	if svc.Spec.Ports[0].Port != used {
		former, err := dms.formerPort(ctx, ddc, used)
		if err != nil {
			return err
		}
		svc.Spec.Ports = append(svc.Spec.Ports, former)
	}

	st, err := dms.RenderStatefulSet(ctx, ddc, confMap)
	if err != nil {
		return err
	}
	sc.CheckSystemInitialization(dms.K8srecorder, ddc, st, false)
	dms.initMSStatus(ddc)

	dms.CheckSecretMountPath(ddc, ddc.Spec.MetaService.Secrets)
	dms.CheckSecretExist(ctx, ddc, ddc.Spec.MetaService.Secrets)

	event, err := dms.DefaultReconcileService(ctx, ddc, svc)
	if err != nil {
		if event != nil {
			dms.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
		}
		klog.Errorf("dms controller reconcile service namespace %s name %s failed, err=%s", svc.Namespace, svc.Name, err.Error())
		return err
	}

	if err := volumes.Collect(dms.PrepareClaims(ctx, ddc, st)); err != nil {
		return err
	}
	event, err = dms.reconcileStatefulset(ctx, st, ddc)
	if err != nil {
		if event != nil {
			dms.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
		}
		klog.Errorf("dms controller reconcile statefulset namespace %s name %s failed, err=%s", st.Namespace, st.Name, err.Error())
		return err
	}

	return nil
}

func (dms *DisaggregatedMSController) reconcileStatefulset(ctx context.Context, st *appv1.StatefulSet, ddc *v1.DorisDisaggregatedCluster) (*sc.Event, error) {
	var est appv1.StatefulSet
	if err := dms.K8sclient.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &est); apierrors.IsNotFound(err) {
		if err = k8s.CreateStatefulSet(ctx, dms.K8sclient, st); err != nil {
			klog.Errorf("dms controller reconcileStatefulset create statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
			return &sc.Event{Type: sc.EventWarning, Reason: sc.CGCreateResourceFailed, Message: err.Error()}, err
		}

		return nil, nil
	} else if err != nil {
		klog.Errorf("dms controller reconcileStatefulset get statefulset failed, namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return nil, err
	}

	if err := k8s.ValidateResourceOwner(ddc, &est); err != nil {
		return nil, err
	}
	if err := sc.PreserveLegacyPodSelector(st, &est); err != nil {
		return nil, err
	}

	if err := k8s.ApplyStatefulSetWithReader(ctx, dms.K8sclient, dms.APIReader, st, func(new, est *appv1.StatefulSet) bool {
		dms.RestrictConditionsEqual(new, est)
		//store annotations "doris.disaggregated.cluster/generation={generation}" on statefulset
		//store annotations "doris.disaggregated.cluster/update-{uniqueid}=true/false" on DorisDisaggregatedCluster
		equal := resource.StatefulsetDeepEqualWithKey(new, est, v1.DisaggregatedSpecHashValueAnnotation, false)
		if !equal {
			if len(new.Annotations) == 0 {
				new.Annotations = map[string]string{}
			}
			st_annos := (resource.Annotations)(new.Annotations)
			st_annos.Add(v1.UpdateStatefulsetGeneration, strconv.FormatInt(ddc.Generation, 10))
			if len(ddc.Annotations) == 0 {
				ddc.Annotations = map[string]string{}
			}
			ddc_annos := (resource.Annotations)(ddc.Annotations)
			msUniqueIdKey := strings.ToLower(fmt.Sprintf(v1.UpdateStatefulsetName, ddc.GetMSStatefulsetName()))
			ddc_annos.Add(msUniqueIdKey, "true")
		}

		return equal
	}); err != nil {
		klog.Errorf("dms controller reconcileStatefulset apply statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGApplyResourceFailed, Message: err.Error()}, err
	}

	return nil, nil
}

func (dms *DisaggregatedMSController) initMSStatus(ddc *v1.DorisDisaggregatedCluster) {
	initPhase := v1.Reconciling
	if ddc.Status.MetaServiceStatus.Phase != "" {
		initPhase = ddc.Status.MetaServiceStatus.Phase
	}

	//re initial status to un available
	ddc.Status.MetaServiceStatus.AvailableStatus = v1.UnAvailable
	ddc.Status.MetaServiceStatus.Phase = initPhase
}

// formerPort returns the port of the Service that FE and the compute nodes go on using. It
// leads to the port that each Pod declares. The Pods of an earlier Operator do not declare
// theirs, which is the former one. They serve until a Pod with the new port is ready.
func (dms *DisaggregatedMSController) formerPort(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, used int32) (corev1.ServicePort, error) {
	name := resource.GetPortKey(resource.BRPC_LISTEN_PORT)
	port := corev1.ServicePort{Name: sc.FormerMetaServicePort, Port: used, TargetPort: intstr.FromString(name)}
	var pods corev1.PodList
	if err := dms.K8sclient.List(ctx, &pods, client.InNamespace(ddc.Namespace), client.MatchingLabels(dms.newMSPodsSelector(ddc.Name))); err != nil {
		return port, err
	}
	for i := range pods.Items {
		if !sc.PodReadyForService(&pods.Items[i]) {
			continue
		}
		for _, c := range pods.Items[i].Spec.Containers {
			if slices.ContainsFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == name }) {
				port.TargetPort = intstr.FromString(name)
				return port, nil
			}
		}
		port.TargetPort = intstr.FromInt32(used)
	}
	return port, nil
}

// keepDeclaredPort keeps the declared port of a meta service that an earlier Operator
// created, until the user changes the port. It is the one of a broker, but another
// declaration would restart the Pods.
func (dms *DisaggregatedMSController) keepDeclaredPort(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, st *appv1.StatefulSet, configured int32) error {
	used, err := dms.MetaServicePort(ctx, ddc, configured)
	if err != nil || used != configured {
		return err
	}
	var live appv1.StatefulSet
	if err := dms.K8sclient.Get(ctx, client.ObjectKeyFromObject(st), &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	main, former := &st.Spec.Template.Spec.Containers[0], resource.GetPortKey(resource.BROKER_IPC_PORT)
	for _, c := range live.Spec.Template.Spec.Containers {
		if c.Name == main.Name && len(c.Ports) != 0 && c.Ports[0].Name == former {
			main.Ports = c.Ports
		}
	}
	return nil
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (dms *DisaggregatedMSController) RenderStatefulSet(ctx context.Context, ddc *v1.DorisDisaggregatedCluster, confMap map[string]interface{}) (*appv1.StatefulSet, error) {
	fdbEndpoint, err := dms.resolveFDBEndpoint(ctx, ddc)
	if err != nil {
		dms.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.FDBAddressNotConfiged), err.Error())
		return nil, err
	}
	st := dms.newStatefulset(ddc, confMap, fdbEndpoint)
	if err := dms.keepDeclaredPort(ctx, ddc, st, resource.GetPort(confMap, resource.BRPC_LISTEN_PORT)); err != nil {
		return nil, err
	}
	if fdbEndpoint == "" && !slices.ContainsFunc(ddc.Spec.MetaService.EnvVars, func(env corev1.EnvVar) bool { return env.Name == resource.FDB_ENDPOINT }) {
		runtimeuser.Remind(dms.K8sclient, dms.K8srecorder, ddc, st.Name, string(sc.FDBAddressNotConfiged),
			"has no FoundationDB address. Set spec.metaService.fdb.address, both the name and the namespace of the ConfigMap in spec.metaService.fdb.configMapNamespaceName, or FDB_ENDPOINT in spec.metaService.envVars.")
	}
	dms.RemindSkippedSettings(ddc, st.Name, resource.MS_RESOLVEKEY, ddc.Spec.MetaService.ConfigMaps)
	init := resource.DisaggregatedSystemInitialization(&ddc.Spec.MetaService.CommonSpec)
	if err := runtimeuser.Prepare(ctx, dms.K8sclient, dms.K8srecorder, ddc, st, init, ddc.Spec.MetaService.VolumePermissionMigration); err != nil {
		return nil, err
	}
	return resource.WithPodExtensions(st, &ddc.Spec.MetaService.PodExtensions, "spec.metaService")
}
