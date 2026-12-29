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
	"context"
	"strconv"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// MetaServiceEndpointEnv has the address of the meta service in the FE Pods.
	MetaServiceEndpointEnv = "MS_ENDPOINT"
	// FormerMetaServicePort is a port of the Service of the meta service. FE and the
	// compute nodes go on using it after brpc_listen_port changed.
	FormerMetaServicePort = "former-brpc-port"
)

// MetaServicePort returns the port at which FE connects to the Service of the meta service.
// FE tells the compute nodes the address, and a node that has another one refuses this FE.
// So they keep the first address, and the Service sends them to the configured port.
func (d *DisaggregatedSubDefaultController) MetaServicePort(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, configured int32) (int32, error) {
	var fe appsv1.StatefulSet
	if err := d.K8sclient.Get(ctx, types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetFEStatefulsetName()}, &fe); apierrors.IsNotFound(err) {
		// The compute nodes of a cluster whose FE is created again still have the address.
		var service corev1.Service
		if err := d.K8sclient.Get(ctx, types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetMSServiceName()}, &service); err != nil {
			return configured, client.IgnoreNotFound(err)
		}
		for _, port := range service.Spec.Ports {
			if port.Name == FormerMetaServicePort {
				return port.Port, nil
			}
		}
		return configured, nil
	} else if err != nil {
		return 0, err
	}
	used := configured
	for _, c := range fe.Spec.Template.Spec.Containers {
		for _, env := range c.Env {
			host, port, _ := strings.Cut(env.Value, ":")
			if number, err := strconv.ParseInt(port, 10, 32); env.Name == MetaServiceEndpointEnv && err == nil && host == ddc.GetMSServiceName()+"."+ddc.Namespace {
				used = int32(number)
			}
		}
	}
	return used, nil
}
