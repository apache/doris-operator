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

package be

import (
	"context"
	"fmt"

	"github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Controller struct {
	sub_controller.SubDefaultController
}

const (
	BE_SEARCH_SUFFIX = "-search"
)

func New(k8sclient client.Client, k8srecorder record.EventRecorder) *Controller {
	return &Controller{
		SubDefaultController: sub_controller.SubDefaultController{
			K8sclient:   k8sclient,
			K8srecorder: k8srecorder,
		},
	}
}

func (be *Controller) GetControllerName() string {
	return "beController"
}

func (be *Controller) Sync(ctx context.Context, dcr *v1.DorisCluster, volumes *sub_controller.ExpansionReport) error {
	if dcr.Spec.BeSpec == nil {
		return nil
	}

	var oldStatus v1.ComponentStatus
	if dcr.Status.BEStatus != nil {
		oldStatus = *(dcr.Status.BEStatus.DeepCopy())
	}
	be.InitStatus(dcr, v1.Component_BE)
	if err := be.CheckFEAvailable(ctx, dcr, v1.Component_BE); err != nil {
		return err
	}

	beSpec := dcr.Spec.BeSpec
	//get the be configMap for resolve ports.
	//2. get config for generate statefulset and service.
	config, source, err := k8s.GetConfigWithSource(ctx, be.K8sclient, &beSpec.BaseSpec, dcr.Namespace, v1.Component_BE)
	if err != nil {
		klog.Error("BeController Sync ", "resolve be configmap failed, namespace ", dcr.Namespace, " error :", err)
		return err
	}

	be.CheckConfigMountPath(dcr, v1.Component_BE)
	be.CheckSecretMountPath(dcr, v1.Component_BE)
	be.CheckSecretExist(ctx, dcr, v1.Component_BE)
	st, err := be.RenderStatefulSet(ctx, dcr, config)
	if err != nil {
		return err
	}

	//generate new be service.
	svc := resource.BuildExternalService(dcr, v1.Component_BE, config)
	//create or update be external and domain search service, update the status of fe on src.
	internalService := resource.BuildInternalService(dcr, v1.Component_BE, config)
	if err := k8s.ApplyService(ctx, be.K8sclient, be.K8srecorder, dcr, &internalService, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("be controller sync apply internalService name=%s, namespace=%s, clusterName=%s failed.message=%s.",
			internalService.Name, internalService.Namespace, dcr.Name, err.Error())
		return err
	}
	if err := k8s.ApplyService(ctx, be.K8sclient, be.K8srecorder, dcr, &svc, resource.ServiceDeepEqual); err != nil {
		klog.Errorf("be controller sync apply external service name=%s, namespace=%s, clusterName=%s failed. message=%s.",
			svc.Name, svc.Namespace, dcr.Name, err.Error())
		return err
	}

	if err := be.CheckHostType(ctx, dcr, v1.Component_BE); err != nil {
		return err
	}

	sub_controller.CheckSystemInitialization(be.K8srecorder, dcr, st, true)
	if err := runtimeuser.AdmitHelper(ctx, be.K8sclient, be.K8srecorder, dcr, st); err != nil {
		return err
	}
	if err := volumes.Collect(be.PrepareClaims(ctx, dcr, st)); err != nil {
		return err
	}

	restart := be.PrepareRestart(ctx, be.APIReader, dcr, v1.Component_BE, oldStatus, config, source, st)
	if restart != nil && !sub_controller.IsChangeHeld(restart) {
		return restart
	}
	if err := be.PublishSharedConfig(ctx, dcr, st, v1.Component_BE, source); err != nil {
		return err
	}
	if err := sub_controller.SaveOnlineConfig(ctx, be.K8sclient, be.APIReader, be.RestConfig, st); err != nil {
		return err
	}
	if err = k8s.ApplyStatefulSetWithReader(ctx, be.K8sclient, be.APIReader, st, be.statefulSetsEqual); err != nil {
		klog.Errorf("fe controller sync statefulset name=%s, namespace=%s, clusterName=%s failed. message=%s.",
			st.Name, st.Namespace, dcr.Name, err.Error())
		return err
	}

	return restart
}

func (be *Controller) UpdateComponentStatus(cluster *v1.DorisCluster) error {
	//if spec is not exist, status is empty. but before clear status we must clear all resource about be.
	if cluster.Spec.BeSpec == nil {
		cluster.Status.BEStatus = nil
		return nil
	}

	return be.ClassifyConfigPods(cluster, v1.Component_BE, *cluster.Spec.BeSpec.Replicas)
}

func (be *Controller) ClearResources(ctx context.Context, dcr *v1.DorisCluster) (bool, error) {
	if dcr.Spec.BeSpec == nil {
		return be.ClearCommonResources(ctx, dcr, v1.Component_BE)
	}

	return true, nil
}

// CheckSharedMounts implements sub_controller.SharedMountsChecker.
func (be *Controller) CheckSharedMounts(ctx context.Context, dcr *v1.DorisCluster) error {
	if dcr.Spec.BeSpec == nil {
		return nil
	}
	return be.SharedMountConflict(ctx, dcr, &dcr.Spec.BeSpec.BaseSpec, v1.Component_BE, "spec.beSpec", be.buildBEStatefulSet)
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (be *Controller) RenderStatefulSet(ctx context.Context, dcr *v1.DorisCluster, config map[string]interface{}) (*appv1.StatefulSet, error) {
	beSpec := dcr.Spec.BeSpec
	st, err := be.buildBEStatefulSet(dcr, config)
	if err != nil {
		return nil, err
	}
	plan := resource.PlanSharedStorage(dcr, v1.Component_BE, config)
	if err := be.CheckStorage(ctx, dcr, &st, plan); err != nil {
		return nil, err
	}
	if err := be.CheckConfigFile(ctx, dcr, &beSpec.BaseSpec, v1.Component_BE, config); err != nil {
		return nil, err
	}
	policy := runtimeuser.BackendPolicy{SystemInitMode: beSpec.SystemInitMode, SkipDefaultSystemInit: beSpec.SkipDefaultSystemInit,
		DefaultSystemInitResources: beSpec.DefaultSystemInitResources,
		SystemInitialization:       resource.SystemInitialization(&beSpec.BaseSpec, v1.Component_BE),
		WorkloadGroup:              beSpec.EnableWorkloadGroup, Config: config, Recorder: be.K8srecorder}
	if err := runtimeuser.PrepareBackend(ctx, be.K8sclient, dcr, &st, policy, beSpec.VolumePermissionMigration); err != nil {
		return nil, fmt.Errorf("spec.beSpec: %w", err)
	}
	if err := runtimeconfig.Prepare(ctx, be.K8sclient, dcr, &st, config); err != nil {
		return nil, err
	}
	if err := runtimeuser.AttachHelper(&st, policy.WorkloadGroup); err != nil {
		return nil, err
	}
	if err := resource.MountManagementCSI(&st, dcr); err != nil {
		return nil, err
	}
	return plan.Finish(&st, &beSpec.PodExtensions, "spec.beSpec")
}
