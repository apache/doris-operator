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
	"sync"
	"testing"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// This file gives the tests of package computegroups_test, which run the whole
// Operator, access to what they simulate.

type (
	ConnectFunc = func(mysql.DBConfig, *mysql.TLSConfig, *corev1.Secret) (*mysql.DB, error)
	ExecFunc    = func(ctx context.Context, config *rest.Config, namespace, pod, container string, command []string, timeout time.Duration) (string, string, error)
)

// Simulate replaces the connections to FE and the commands in Pods during a test.
func Simulate(t *testing.T, connect ConnectFunc, exec ExecFunc) {
	oldSQL, oldMaster, oldExec, oldSave := connectDoris, connectDorisMaster, execInPod, sc.ExecInPod
	t.Cleanup(func() {
		connectDoris, connectDorisMaster, execInPod, sc.ExecInPod = oldSQL, oldMaster, oldExec, oldSave
	})
	connectDoris, connectDorisMaster, execInPod, sc.ExecInPod = connect, connect, exec, exec
}

// NewSimulated returns the controller that New returns for a manager.
func NewSimulated(c client.Client, recorder record.EventRecorder) *DisaggregatedComputeGroupsController {
	return &DisaggregatedComputeGroupsController{
		dropped: &sync.Map{}, nextLook: &sync.Map{},
		DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
			K8sclient: c, APIReader: c, K8srecorder: recorder, ControllerName: disaggregatedComputeGroupsController, RestConfig: &rest.Config{},
		},
	}
}

const DecommissionAnnotation = decommissionActionAnnotation
