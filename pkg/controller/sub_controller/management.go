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
	"fmt"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	core "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManagementCredentials reads the current login on each management operation.
// Never fall back to inline credentials if an explicit source cannot be read.
func ManagementCredentials(ctx context.Context, c client.Client, cluster client.Object) (string, string, error) {
	_, class, err := resource.ManagementClass(cluster)
	if err != nil {
		return "", "", err
	}
	if class != "" {
		return resource.ReadManagementCSI(cluster)
	}
	var name string
	var admin *v1.AdminUser
	switch d := cluster.(type) {
	case *v1.DorisCluster:
		name, admin = d.Spec.AuthSecret, d.Spec.AdminUser
	case *dv1.DorisDisaggregatedCluster:
		name, admin = d.Spec.AuthSecret, (*v1.AdminUser)(d.Spec.AdminUser)
	}
	secret, err := k8s.GetManagementSecret(ctx, c, cluster.GetNamespace(), name)
	if err != nil {
		return "", "", err
	}
	user, password := v1.ManagementLogin(admin, secret)
	return user, password, nil
}

// WarnManagementConflicts keeps existing mixed configurations working. Report
// field names only. Values and references can contain sensitive information.
func WarnManagementConflicts(rec record.EventRecorder, cluster client.Object) {
	var conflicts []string
	check := func(field string, envs []core.EnvVar) {
		for _, env := range envs {
			if env.Name == resource.ADMIN_USER || env.Name == resource.ADMIN_PASSWD {
				conflicts = append(conflicts, field+".envVars["+env.Name+"]")
			}
		}
	}
	var secret string
	var inline bool
	switch d := cluster.(type) {
	case *v1.DorisCluster:
		secret, inline = d.Spec.AuthSecret, d.Spec.AdminUser != nil
		if d.Spec.FeSpec != nil {
			check("spec.feSpec", d.Spec.FeSpec.EnvVars)
		}
		if d.Spec.BeSpec != nil {
			check("spec.beSpec", d.Spec.BeSpec.EnvVars)
		}
		if d.Spec.CnSpec != nil {
			check("spec.cnSpec", d.Spec.CnSpec.EnvVars)
		}
		if d.Spec.BrokerSpec != nil {
			check("spec.brokerSpec", d.Spec.BrokerSpec.EnvVars)
		}
	case *dv1.DorisDisaggregatedCluster:
		secret, inline = d.Spec.AuthSecret, d.Spec.AdminUser != nil
		check("spec.feSpec", d.Spec.FeSpec.EnvVars)
		for i := range d.Spec.ComputeGroups {
			check(fmt.Sprintf("spec.computeGroups[%d]", i), d.Spec.ComputeGroups[i].EnvVars)
		}
	}
	if secret == "" && !inline {
		return
	}
	if secret != "" && inline {
		conflicts = append(conflicts, "spec.adminUser with spec.authSecret")
	}
	if len(conflicts) > 0 && rec != nil {
		rec.Event(cluster, core.EventTypeWarning, "ManagementCredentialConflict", "Multiple sources can give the Operator and nodes different logins. Configure only one management source and remove duplicate settings: "+strings.Join(conflicts, ", "))
	}
}
