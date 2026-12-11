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
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// CheckSystemInitialization records a Warning event when the custom
// systemInitialization init container of a rendered StatefulSet runs as a
// non-root user, usually because the image is non-root. The container stays
// privileged, but its non-root process has no capabilities, so commands that
// need root fail or are ignored. backend selects the advice for BE, CN and
// compute groups, which have systemInitMode.
func CheckSystemInitialization(recorder record.EventRecorder, owner runtime.Object, st *appv1.StatefulSet, backend bool) {
	uid, nonRoot := resource.NonRootSystemInitialization(&st.Spec.Template.Spec)
	if recorder == nil || !nonRoot {
		return
	}
	advice := "Prepare the node settings in advance instead."
	if backend {
		advice = "Use systemInitMode for vm.max_map_count and swap, and prepare other node settings in advance."
	}
	recorder.Eventf(owner, string(EventWarning), string(SystemInitializationNonRoot),
		"%s runs its systemInitialization init container as non-root UID %d, so commands that need root, such as sysctl, fail or are ignored. %s",
		st.Name, uid, advice)
}

// CheckCNNodeRole records a Warning event when the be.conf of the CN of a
// DorisCluster does not set be_node_role = computation, for example because
// it reuses the BE ConfigMap or has none. Such a CN registers as a mixed node,
// which can store tablets, by default on an emptyDir, so replacing or scaling
// in a CN Pod can remove data replicas. The Operator does not set the role
// itself, because a running mixed CN may already hold tablets.
func CheckCNNodeRole(recorder record.EventRecorder, dcr *dorisv1.DorisCluster, config map[string]interface{}) {
	if recorder == nil || resource.IsComputationNode(config) {
		return
	}
	recorder.Eventf(dcr, string(EventWarning), string(CNNodeRoleNotComputation),
		"the be.conf of %s does not set be_node_role = computation, so its Pods register as mixed nodes that can store tablets, by default on an emptyDir, and replacing or scaling in a CN Pod, for example with an HPA, can remove data replicas. Set be_node_role = computation in the be.conf of the CN ConfigMap (spec.cnSpec.configMapInfo); for a running CN, first check with SHOW BACKENDS that its TabletNum is 0, because FE stops using the replicas on a computation node.",
		dorisv1.GenerateComponentStatefulSetName(dcr, dorisv1.Component_CN))
}
