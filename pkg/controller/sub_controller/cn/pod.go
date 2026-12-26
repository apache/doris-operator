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
	"strconv"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
)

func (cn *Controller) buildCnPodTemplateSpec(dcr *v1.DorisCluster, config map[string]interface{}) (corev1.PodTemplateSpec, error) {
	podTemplateSpec := resource.NewPodTemplateSpec(dcr, config, v1.Component_CN)
	if err := resource.AddBETerminationGracePeriodSeconds(&podTemplateSpec, config); err != nil {
		return corev1.PodTemplateSpec{}, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.cnSpec: %w", err))
	}
	var containers []corev1.Container
	containers = append(containers, podTemplateSpec.Spec.Containers...)
	cnContainer, err := cn.cnContainer(dcr, config)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	containers = append(containers, cnContainer)

	containers = resource.ApplySecurityContext(containers, dcr.Spec.CnSpec.ContainerSecurityContext)
	podTemplateSpec.Spec.Containers = containers
	return podTemplateSpec, nil
}

func (cn *Controller) cnContainer(dcr *v1.DorisCluster, cnConfig map[string]interface{}) (corev1.Container, error) {
	container := resource.NewBaseMainContainer(dcr, cnConfig, v1.Component_CN)
	address, port := v1.GetConfigFEAddrForAccess(dcr, v1.Component_CN)
	// if address is empty
	var feConfig map[string]interface{}
	if address == "" {
		if dcr.Spec.FeSpec != nil {
			//if fe exist, get fe config.
			var err error
			feConfig, err = cn.getFeConfig(context.Background(), &dcr.Spec.FeSpec.BaseSpec, dcr.Namespace)
			if err != nil {
				return corev1.Container{}, err
			}
		}

		address = v1.GenerateExternalServiceName(dcr, v1.Component_FE)
	}
	feQueryPort := strconv.FormatInt(int64(resource.GetPort(feConfig, resource.QUERY_PORT)), 10)
	if port != -1 {
		feQueryPort = strconv.FormatInt(int64(port), 10)
	}

	ports := resource.GetContainerPorts(cnConfig, v1.Component_CN)
	container.Name = "cn"
	container.Ports = append(container.Ports, ports...)
	container.Env = append(container.Env, corev1.EnvVar{
		Name:  resource.ENV_FE_ADDR,
		Value: address,
	}, corev1.EnvVar{
		Name:  resource.ENV_FE_PORT,
		Value: feQueryPort,
	}, corev1.EnvVar{
		Name:  resource.COMPONENT_TYPE,
		Value: "COMPUTE",
	})
	// CN uses the BE entrypoint. Non-root CN replaces this with the CPU helper.
	if dcr.Spec.CnSpec.EnableWorkloadGroup {
		container.Env = append(container.Env, corev1.EnvVar{Name: resource.ENABLE_WORKLOAD_GROUP, Value: "true"})
	}
	return container, nil
}
