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
	src, err := resource.ManagementSourceFor(cluster)
	if err != nil {
		return "", "", err
	}
	if src.UsesCSI() {
		return src.ReadCSI(cluster)
	}
	secret, err := k8s.GetManagementSecret(ctx, c, cluster.GetNamespace(), src.Secret)
	if err != nil {
		return "", "", err
	}
	user, password := v1.ManagementLogin(src.Inline, secret)
	return user, password, nil
}

// CheckManagementSource preserves the CSI binding requirement. Legacy source
// conflicts and missing Secret keys are advisory during rendering. A real SQL
// operation always reads and validates the Secret again.
func CheckManagementSource(ctx context.Context, c client.Client, rec record.EventRecorder, cluster client.Object) error {
	src, err := resource.ManagementSourceFor(cluster)
	if err != nil {
		return err
	}
	if src.UsesCSI() {
		_, _, err = src.ReadCSI(cluster)
		return err
	}
	if rec == nil || (src.Secret == "" && src.Inline == nil) {
		return nil
	}
	if src.Secret != "" {
		if _, err := k8s.GetManagementSecret(ctx, c, cluster.GetNamespace(), src.Secret); err != nil {
			rec.Event(cluster, core.EventTypeWarning, "ManagementSecretUnavailable", "Cannot read spec.authSecret or its password key. Verify the Secret and access in the cluster namespace before node registration or management SQL.")
		}
	}
	var conflicts []string
	check := func(field string, envs []core.EnvVar) {
		for _, env := range envs {
			if env.Name == resource.ADMIN_USER || env.Name == resource.ADMIN_PASSWD {
				conflicts = append(conflicts, field+".envVars["+env.Name+"]")
			}
		}
	}
	switch d := cluster.(type) {
	case *v1.DorisCluster:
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
		check("spec.feSpec", d.Spec.FeSpec.EnvVars)
		for i := range d.Spec.ComputeGroups {
			check(fmt.Sprintf("spec.computeGroups[%d]", i), d.Spec.ComputeGroups[i].EnvVars)
		}
	}
	if src.Secret != "" && src.Inline != nil {
		conflicts = append(conflicts, "spec.adminUser with spec.authSecret")
	}
	if len(conflicts) > 0 {
		advice := "Use one management source."
		if src.Secret != "" {
			advice = "First set the intended username and password in spec.authSecret and verify the login. Without username, management SQL defaults to root while a node can retain USER. Then remove duplicate settings."
		}
		rec.Event(cluster, core.EventTypeWarning, "ManagementCredentialConflict", "Conflicting fields: "+strings.Join(conflicts, ", ")+". "+advice)
	}
	return nil
}
