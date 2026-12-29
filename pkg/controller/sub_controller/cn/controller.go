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

package cn

import (
	"context"
	"fmt"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Controller struct {
	Reader client.Reader
	sub_controller.SubDefaultController
}

const (
	CN_SEARCH_SUFFIX = "-search"
)

func (cn *Controller) GetControllerName() string {
	return "cnController"
}
func New(k8sclient client.Client, k8srecorder record.EventRecorder) *Controller {
	return &Controller{
		SubDefaultController: sub_controller.SubDefaultController{
			K8sclient:   k8sclient,
			K8srecorder: k8srecorder,
		},
	}
}

func (cn *Controller) Sync(ctx context.Context, dcr *dorisv1.DorisCluster, volumes *sub_controller.ExpansionReport) error {
	if dcr.Spec.CnSpec != nil && dcr.Spec.CnSpec.AutoScalingPolicy != nil && (dcr.Spec.CnSpec.Elasticity != nil || scaling.Find(dcr.Status.Elasticity, "cn") != nil) {
		return nil
	}
	if dcr.Spec.CnSpec == nil {
		if _, err := cn.ClearResources(ctx, dcr); err != nil {
			klog.Errorf("cn controller sync clearResource  namespace=%s,srcName=%s, err=%s\n", dcr.Namespace, dcr.Name, err.Error())
			return err
		}
		return nil
	}

	var oldStatus dorisv1.ComponentStatus
	if dcr.Status.CnStatus != nil {
		oldStatus = *(dcr.Status.CnStatus.ComponentStatus.DeepCopy())
	}
	if err := cn.CheckFEAvailable(ctx, dcr, dorisv1.Component_CN); err != nil {
		return err
	}

	cnSpec := dcr.Spec.CnSpec

	config, source, err := k8s.GetConfigWithSource(ctx, cn.K8sclient, &cnSpec.BaseSpec, dcr.Namespace, dorisv1.Component_CN)
	if err != nil {
		klog.Errorf("cn controller sync resolve cn configMap failed, namespace %s ，err : %s", dcr.Namespace, err.Error())
		return err
	}
	cn.CheckConfigMountPath(dcr, dorisv1.Component_CN)
	sub_controller.CheckCNNodeRole(cn.K8srecorder, dcr, config)
	cn.CheckSecretMountPath(dcr, dorisv1.Component_CN)
	cn.CheckSecretExist(ctx, dcr, dorisv1.Component_CN)
	cnStatefulSet, err := cn.RenderStatefulSet(ctx, dcr, config)
	if err != nil {
		return err
	}

	svc := resource.BuildExternalService(dcr, dorisv1.Component_CN, config)
	internalSVC := resource.BuildInternalService(dcr, dorisv1.Component_CN, config)

	if err := k8s.ApplyService(ctx, cn.K8sclient, cn.K8srecorder, dcr, &internalSVC, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("cn controller sync apply internalService name=%s, namespace=%s, clusterName=%s failed.message=%s.",
			internalSVC.Name, internalSVC.Namespace, dcr.Name, err.Error())
		return err
	}

	if err := k8s.ApplyService(ctx, cn.K8sclient, cn.K8srecorder, dcr, &svc, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("cn controller sync apply externalService name=%s, namespace=%s, clusterName=%s failed.message=%s.",
			svc.Name, svc.Namespace, dcr.Name, err.Error())
		return err
	}
	if err := cn.CheckHostType(ctx, dcr, dorisv1.Component_CN); err != nil {
		return err
	}
	sub_controller.CheckSystemInitialization(cn.K8srecorder, dcr, cnStatefulSet, true)
	if err := runtimeuser.AdmitHelper(ctx, cn.K8sclient, cn.K8srecorder, dcr, cnStatefulSet); err != nil {
		return err
	}
	if err := volumes.Collect(cn.PrepareClaims(ctx, dcr, cnStatefulSet)); err != nil {
		return err
	}

	reader := cn.Reader
	if reader == nil {
		reader = cn.K8sclient
	}
	var live appv1.StatefulSet
	if err := reader.Get(ctx, client.ObjectKeyFromObject(cnStatefulSet), &live); err == nil {
		if handled, err := scaling.ReconcileCount(ctx, cn.K8sclient, reader, dcr, cnStatefulSet, &live, "cn", dcr.Status.Elasticity); handled {
			return err
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	} else if pool := scaling.Find(dcr.Status.Elasticity, "cn"); pool != nil && pool.Action != nil {
		return fmt.Errorf("cannot recreate CN with an active scaling action")
	}
	if dcr.Status.CnStatus == nil {
		dcr.Status.CnStatus = &dorisv1.CnStatus{}
	}
	restart := cn.PrepareRestart(ctx, reader, dcr, dorisv1.Component_CN, oldStatus, config, source, cnStatefulSet)
	if restart != nil && !sub_controller.IsChangeHeld(restart) {
		return restart
	}
	if err = cn.applyStatefulSet(ctx, cnStatefulSet, cnSpec.AutoScalingPolicy != nil); err != nil {
		klog.Errorf("cn controller sync statefulset name=%s, namespace=%s,failed. message=%s.",
			cnStatefulSet.Name, cnStatefulSet.Namespace, err.Error())
		return err
	}

	//create autoscaler.
	if cnSpec.AutoScalingPolicy != nil {
		err = cn.deployAutoScaler(ctx, *cnSpec.AutoScalingPolicy, cnStatefulSet, dcr)
	}

	return restart
}

func (cn *Controller) UpdateComponentStatus(cluster *dorisv1.DorisCluster) error {
	// if spec is not exit, status is empty. but before clear status we must clear all resource about cn.
	if cluster.Spec.CnSpec == nil {
		cluster.Status.CnStatus = nil
		return nil
	}

	cs := &dorisv1.CnStatus{
		ComponentStatus: dorisv1.ComponentStatus{
			ComponentCondition: dorisv1.ComponentCondition{
				SubResourceName: dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_CN),
				Phase:           dorisv1.Reconciling,

				LastTransitionTime: metav1.NewTime(time.Now()),
			},
		},
	}

	if cluster.Spec.CnSpec.AutoScalingPolicy != nil {
		cs.HorizontalScaler = &dorisv1.HorizontalScaler{
			Version: cluster.Spec.CnSpec.AutoScalingPolicy.Version,
			Name:    resource.CNAutoscalerName(cluster),
		}
	}

	if prev := cluster.Status.CnStatus; prev != nil {
		cs.CoreConfigMapHashValue = prev.CoreConfigMapHashValue
		if prev.ComponentCondition.Phase == dorisv1.Restarting {
			cs.ComponentCondition.Phase = dorisv1.Restarting
		}
	}
	cluster.Status.CnStatus = cs

	// start autoscaler, the replicas should get from statefulset, statefulset's replicas will update by autoscaler when not set.
	var est appv1.StatefulSet
	if err := cn.K8sclient.Get(context.Background(), types.NamespacedName{Namespace: cluster.Namespace, Name: dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_CN)}, &est); err != nil {
		cn.K8srecorder.Eventf(cluster, string(sub_controller.EventWarning), sub_controller.StatefulSetNotExist, "the cn statefulset %s not exist.", dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_CN))
		return nil
	}

	replicas := *est.Spec.Replicas
	cs.AccessService = dorisv1.GenerateExternalServiceName(cluster, dorisv1.Component_CN)
	return cn.ClassifyConfigPods(cluster, dorisv1.Component_CN, replicas)
}

// applyStatefulSet keeps the live replicas if an autoscaler owns them or the
// cluster does not declare any.
func (cn *Controller) applyStatefulSet(ctx context.Context, st *appv1.StatefulSet, autoscaler bool) error {
	excludeReplica := autoscaler || st.Spec.Replicas == nil
	return k8s.ApplyStatefulSetWithReader(ctx, cn.K8sclient, cn.APIReader, st, func(new, est *appv1.StatefulSet) bool {
		if excludeReplica && est.Spec.Replicas != nil {
			new.Spec.Replicas = est.Spec.Replicas
		}
		cn.RestrictConditionsEqual(new, est)
		return resource.StatefulSetDeepEqual(new, est, excludeReplica)
	})
}

func (cn *Controller) deleteAutoScaler(ctx context.Context, dcr *dorisv1.DorisCluster) error {
	if dcr.Status.CnStatus == nil {
		return nil
	}

	if dcr.Status.CnStatus.HorizontalScaler.Name == "" {
		klog.V(4).Infof("cnController not need delete the autoScaler, namespace=%s, src name=%s.", dcr.Namespace, dcr.Name)
		return nil
	}

	autoScalerName := dcr.Status.CnStatus.HorizontalScaler.Name
	version := dcr.Status.CnStatus.HorizontalScaler.Version
	if err := k8s.DeleteAutoscaler(ctx, cn.K8sclient, dcr.Namespace, autoScalerName, version); err != nil && !apierrors.IsNotFound(err) {
		klog.Errorf("cnController sync deploy or delete failed, namespace=%s, autosclaer name=%s, autoscaler version=%s", dcr.GetNamespace(), autoScalerName, version)
		return err
	}

	dcr.Status.CnStatus.HorizontalScaler = nil
	return nil
}

func (cn *Controller) deployAutoScaler(ctx context.Context, policy dorisv1.AutoScalingPolicy, target *appv1.StatefulSet, dcr *dorisv1.DorisCluster) error {
	params := cn.buildCnAutoscalerParams(policy, target, dcr)
	autoScaler := resource.BuildHorizontalPodAutoscaler(params)
	if err := k8s.CreateOrUpdateClientObject(ctx, cn.K8sclient, autoScaler); err != nil {
		klog.Errorf("cnController deployAutoscaler failed, namespace=%s,name=%s,version=%s,error=%s", autoScaler.GetNamespace(), autoScaler.GetName(), policy.Version, err.Error())
		return err
	}

	return nil
}

func (cn *Controller) ClearResources(ctx context.Context, dcr *dorisv1.DorisCluster) (bool, error) {
	if dcr.Spec.CnSpec == nil && dcr.DeletionTimestamp.IsZero() {
		if s := scaling.Find(dcr.Status.Elasticity, "cn"); s != nil && s.CommittedReplicas > 0 {
			return true, nil
		}
		// Most clusters without cnSpec never had a CN, so do not ask the API
		// server about it on every reconcile.
		var reader client.Reader = cn.K8sclient
		if cn.Reader != nil && dcr.Status.CnStatus != nil {
			reader = cn.Reader
		}
		var live appv1.StatefulSet
		if err := reader.Get(ctx, client.ObjectKey{Namespace: dcr.Namespace, Name: dorisv1.GenerateComponentStatefulSetName(dcr, dorisv1.Component_CN)}, &live); err == nil {
			if live.Annotations[scaling.Marker] != "" {
				return true, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	// clear autoscaler when autoscaler config deleted or the doriscluster deleted.
	// guard the dereference, only calls ClearResources when CnSpec is nil.
	if dcr.Spec.CnSpec == nil || dcr.Spec.CnSpec.AutoScalingPolicy == nil || !dcr.DeletionTimestamp.IsZero() {
		if err := cn.DeleteAutoscaler(ctx, dcr); err != nil {
			cn.K8srecorder.Eventf(dcr, string(sub_controller.EventWarning), sub_controller.AutoScalerDeleteFailed, "cn autoscaler deleted failed."+err.Error())
			return false, err
		}
	}

	if dcr.Spec.CnSpec == nil {
		return cn.ClearCommonResources(ctx, dcr, dorisv1.Component_CN)
	}

	return true, nil
}

func (cn *Controller) DeleteAutoscaler(ctx context.Context, dcr *dorisv1.DorisCluster) error {
	if dcr.Status.CnStatus == nil || dcr.Status.CnStatus.HorizontalScaler == nil || dcr.Status.CnStatus.HorizontalScaler.Name == "" {
		// A cluster that was created again has no status, but it can own the
		// autoscaler of the former cluster.
		var former autoscalingv2.HorizontalPodAutoscaler
		if err := cn.K8sclient.Get(ctx, client.ObjectKey{Namespace: dcr.Namespace, Name: resource.CNAutoscalerName(dcr)}, &former); err != nil {
			return client.IgnoreNotFound(err)
		}
		if k8s.ValidateResourceOwner(dcr, &former) != nil {
			return nil
		}
		return client.IgnoreNotFound(cn.K8sclient.Delete(ctx, &former))
	}

	autoScalerName := dcr.Status.CnStatus.HorizontalScaler.Name
	version := dcr.Status.CnStatus.HorizontalScaler.Version
	if err := k8s.DeleteAutoscaler(ctx, cn.K8sclient, dcr.Namespace, autoScalerName, version); err != nil && !apierrors.IsNotFound(err) {
		klog.Errorf("cnController delete failed, namespace=%s, autosclaer name=%s, autoscaler version=%s", dcr.GetNamespace(), autoScalerName, version)
		return err
	}

	dcr.Status.CnStatus.HorizontalScaler = nil
	return nil
}

func (cn *Controller) GetConfig(ctx context.Context, spec *dorisv1.BaseSpec, namespace string) (map[string]interface{}, error) {
	return k8s.GetConfig(ctx, cn.K8sclient, spec, namespace, dorisv1.Component_CN)
}

func (cn *Controller) getFeConfig(ctx context.Context, spec *dorisv1.BaseSpec, namespace string) (map[string]interface{}, error) {
	return k8s.GetConfig(ctx, cn.K8sclient, spec, namespace, dorisv1.Component_FE)
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (cn *Controller) RenderStatefulSet(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) (*appv1.StatefulSet, error) {
	cnSpec := dcr.Spec.CnSpec
	cnStatefulSet, err := cn.buildCnStatefulSet(dcr, config)
	if err != nil {
		return nil, err
	}
	plan := resource.PlanSharedStorage(dcr, dorisv1.Component_CN, config)
	if err := cn.CheckStorage(ctx, dcr, &cnStatefulSet, plan); err != nil {
		return nil, err
	}
	if err := cn.CheckConfigFile(ctx, dcr, &cnSpec.BaseSpec, dorisv1.Component_CN, config); err != nil {
		return nil, err
	}
	policy := runtimeuser.BackendPolicy{SystemInitMode: cnSpec.SystemInitMode, SkipDefaultSystemInit: cnSpec.SkipDefaultSystemInit,
		DefaultSystemInitResources: cnSpec.DefaultSystemInitResources,
		SystemInitialization:       resource.SystemInitialization(&cnSpec.BaseSpec, dorisv1.Component_CN),
		WorkloadGroup:              cnSpec.EnableWorkloadGroup, Config: config, Recorder: cn.K8srecorder}
	if err := runtimeuser.PrepareBackend(ctx, cn.K8sclient, dcr, &cnStatefulSet, policy, cnSpec.VolumePermissionMigration); err != nil {
		return nil, fmt.Errorf("spec.cnSpec: %w", err)
	}
	if err := runtimeuser.AttachHelper(&cnStatefulSet, policy.WorkloadGroup); err != nil {
		return nil, err
	}
	if err := resource.MountManagementCSI(&cnStatefulSet, dcr); err != nil {
		return nil, err
	}
	return plan.Finish(&cnStatefulSet, &cnSpec.PodExtensions, "spec.cnSpec")
}
