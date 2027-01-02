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

package fe

import (
	"context"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Controller struct {
	sub_controller.SubDefaultController
}

func (fc *Controller) ClearResources(ctx context.Context, cluster *v1.DorisCluster) (bool, error) {
	if cluster.Spec.FeSpec == nil {
		return fc.ClearCommonResources(ctx, cluster, v1.Component_FE)
	}

	if cluster.Status.FEStatus == nil {
		return true, nil
	}

	if cluster.DeletionTimestamp.IsZero() {
		return true, nil
	}

	return fc.ClearCommonResources(ctx, cluster, v1.Component_FE)
}

func (fc *Controller) UpdateComponentStatus(cluster *v1.DorisCluster) error {
	// ClearResources has already removed the managed FE workload and Services.
	if cluster.Spec.FeSpec == nil {
		cluster.Status.FEStatus = nil
		return nil
	}

	return fc.ClassifyConfigPods(cluster, v1.Component_FE, ptr.Deref(cluster.Spec.FeSpec.Replicas, 1))
}

// New construct a FeController.
func New(k8sclient client.Client, k8sRecorder record.EventRecorder) *Controller {
	return &Controller{
		SubDefaultController: sub_controller.SubDefaultController{
			K8sclient:   k8sclient,
			K8srecorder: k8sRecorder,
		},
	}
}

func (fc *Controller) GetControllerName() string {
	return "feController"
}

// Sync DorisCluster to fe statefulset and service.
func (fc *Controller) Sync(ctx context.Context, cluster *v1.DorisCluster, volumes *sub_controller.ExpansionReport) error {
	if cluster.Spec.FeSpec == nil {
		klog.Info("fe Controller Sync ", "the fe component is not needed ", "namespace ", cluster.Namespace, " doris cluster name ", cluster.Name)
		return nil
	}
	var oldStatus v1.ComponentStatus
	if cluster.Status.FEStatus != nil {
		oldStatus = *(cluster.Status.FEStatus.DeepCopy())
	}
	fc.InitStatus(cluster, v1.Component_FE)

	feSpec := cluster.Spec.FeSpec
	//get the fe configMap for resolve ports.
	config, source, err := k8s.GetConfigWithSource(ctx, fc.K8sclient, &feSpec.BaseSpec, cluster.Namespace, v1.Component_FE)
	if err != nil {
		klog.Error("fe Controller Sync ", "resolve fe configmap failed, namespace ", cluster.Namespace, " error :", err)
		return err
	}
	fc.CheckConfigMountPath(cluster, v1.Component_FE)
	fc.CheckSecretMountPath(cluster, v1.Component_FE)
	fc.CheckSecretExist(ctx, cluster, v1.Component_FE)

	// A rejected storage edit must not change the ports of the working FE.
	if err := fc.CheckConfigFile(ctx, cluster, &feSpec.BaseSpec, v1.Component_FE, config); err != nil {
		return err
	}
	var st *appv1.StatefulSet
	if resource.HasSharedVolume(cluster, v1.Component_FE) {
		st, err = fc.RenderStatefulSet(ctx, cluster, config)
		if err != nil {
			return err
		}
	}

	//generate new fe service.
	svc := resource.BuildExternalService(cluster, v1.Component_FE, config)
	//create or update fe external and domain search service, update the status of fe on src.
	internalService := resource.BuildInternalService(cluster, v1.Component_FE, config)
	if err := k8s.ApplyService(ctx, fc.K8sclient, fc.K8srecorder, cluster, &internalService, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("fe controller sync apply internalService name=%s, namespace=%s, clusterName=%s failed.message=%s.",
			internalService.Name, internalService.Namespace, cluster.Name, err.Error())
		return err
	}
	if err := k8s.ApplyService(ctx, fc.K8sclient, fc.K8srecorder, cluster, &svc, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("fe controller sync apply external service name=%s, namespace=%s, clusterName=%s failed. message=%s.",
			svc.Name, svc.Namespace, cluster.Name, err.Error())
		return err
	}

	if err := fc.CheckFEAddressMode(ctx, cluster, config); err != nil {
		return err
	}

	// Keep Service repair active while an FE image change waits for BE.
	reader := client.Reader(fc.K8sclient)
	if fc.APIReader != nil {
		reader = fc.APIReader
	}
	if err := sub_controller.CheckFrontendUpgrade(ctx, reader, cluster); err != nil {
		if sub_controller.IsBackendUpgradePending(err) {
			fc.K8srecorder.Event(cluster, string(sub_controller.EventNormal), sub_controller.WaitBackendUpgrade, err.Error())
		}
		return err
	}

	if st == nil {
		st, err = fc.RenderStatefulSet(ctx, cluster, config)
		if err != nil {
			return err
		}
	}
	sub_controller.CheckSystemInitialization(fc.K8srecorder, cluster, st, false)
	if err := volumes.Collect(fc.PrepareClaims(ctx, cluster, st)); err != nil {
		return err
	}

	scaleIn := fc.prepareScaleIn(ctx, cluster, st, config)
	if scaleIn != nil && !sub_controller.IsChangeHeld(scaleIn) {
		return scaleIn
	}
	// The status counts the Pods that stay.
	feSpec.Replicas = st.Spec.Replicas

	restart := fc.PrepareRestart(ctx, reader, cluster, v1.Component_FE, oldStatus, config, source, st)
	if restart != nil && !sub_controller.IsChangeHeld(restart) {
		return restart
	}
	if err := fc.PublishSharedConfig(ctx, cluster, st, v1.Component_FE, source); err != nil {
		return err
	}
	if err := sub_controller.SaveOnlineConfig(ctx, fc.K8sclient, fc.APIReader, fc.RestConfig, st); err != nil {
		return err
	}
	if err = k8s.ApplyStatefulSetWithReader(ctx, fc.K8sclient, fc.APIReader, st, func(new *appv1.StatefulSet, old *appv1.StatefulSet) bool {
		fc.RestrictConditionsEqual(new, old)
		return resource.StatefulSetDeepEqual(new, old, false)
	}); err != nil {
		klog.Errorf("fe controller sync statefulset name=%s, namespace=%s, clusterName=%s failed. message=%s.",
			st.Name, st.Namespace, cluster.Name, err.Error())
		return err
	}
	// In IP mode a new Pod has another IP, with which its FE cannot join.
	if resource.GetStartMode(config) == resource.START_MODEL_FQDN {
		if err := fc.ReplaceFailedFEs(ctx, reader, cluster, st.Name, resource.DataDirectories(config, v1.Component_FE)[0]); err != nil {
			return err
		}
	}

	if scaleIn != nil {
		return scaleIn
	}
	return restart
}

// CheckSharedMounts implements sub_controller.SharedMountsChecker.
func (fc *Controller) CheckSharedMounts(ctx context.Context, cluster *v1.DorisCluster) error {
	if cluster.Spec.FeSpec == nil {
		return nil
	}
	return fc.SharedMountConflict(ctx, cluster, &cluster.Spec.FeSpec.BaseSpec, v1.Component_FE, "spec.feSpec", func(dcr *v1.DorisCluster, config map[string]interface{}) (appv1.StatefulSet, error) {
		return fc.buildFEStatefulSet(dcr, config), nil
	})
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (fc *Controller) RenderStatefulSet(ctx context.Context, cluster *v1.DorisCluster, config map[string]interface{}) (*appv1.StatefulSet, error) {
	st := fc.buildFEStatefulSet(cluster, config)
	plan := resource.PlanSharedStorage(cluster, v1.Component_FE, config)
	if err := fc.CheckStorage(ctx, cluster, &st, plan); err != nil {
		return nil, err
	}
	if err := fc.CheckConfigFile(ctx, cluster, &cluster.Spec.FeSpec.BaseSpec, v1.Component_FE, config); err != nil {
		return nil, err
	}
	class := cluster.Spec.FeSpec.InitialRootPasswordSecretProviderClass
	if class != "" {
		if err := validateInitialRootPassword(class, config, &st); err != nil {
			return nil, condition.Block(condition.ReasonInvalidConfiguration, err)
		}
	}
	init := resource.SystemInitialization(&cluster.Spec.FeSpec.BaseSpec, v1.Component_FE)
	if err := runtimeuser.Prepare(ctx, fc.K8sclient, fc.K8srecorder, cluster, &st, init, cluster.Spec.FeSpec.VolumePermissionMigration); err != nil {
		return nil, err
	}
	if err := feheap.Prepare(cluster, &st, cluster.Spec.FeSpec.HeapMemory); err != nil {
		return nil, err
	}
	if err := runtimeconfig.Prepare(ctx, fc.K8sclient, cluster, &st, config); err != nil {
		return nil, err
	}
	if class != "" {
		if err := prepareInitialRootPassword(class, &st.Spec.Template.Spec); err != nil {
			return nil, condition.Block(condition.ReasonInvalidConfiguration, err)
		}
	}
	if err := resource.MountManagementCSI(&st, cluster); err != nil {
		return nil, err
	}
	return plan.Finish(&st, &cluster.Spec.FeSpec.PodExtensions, "spec.feSpec")
}
