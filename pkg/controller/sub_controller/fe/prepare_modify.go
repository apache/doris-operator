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
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// prepareScaleIn prepares Doris for a smaller replica count in desired.
func (fc *Controller) prepareScaleIn(ctx context.Context, cluster *v1.DorisCluster, desired *appv1.StatefulSet, config map[string]interface{}) error {
	var live appv1.StatefulSet
	if err := fc.K8sclient.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := k8s.ValidateResourceOwner(cluster, &live); err != nil {
		return err
	}
	return sc.PrepareFrontendScaleIn(ctx, fc.K8sclient, fc.K8sclient, cluster, &live, desired, func() (*mysql.DB, error) {
		return fc.ConnectFE(ctx, cluster, config, mysql.NewDorisMasterSqlDB)
	})
}
