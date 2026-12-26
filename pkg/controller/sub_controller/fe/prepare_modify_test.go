// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_safeScaleDown(t *testing.T) {
	fc, _ := newFeController(t)

	dcrs := []*dorisv1.DorisCluster{
		{
			Spec: dorisv1.DorisClusterSpec{
				FeSpec: &dorisv1.FeSpec{
					BaseSpec: dorisv1.BaseSpec{
						Replicas: resource.GetInt32Pointer(3),
					},
				},
			},
		},
		{
			Spec: dorisv1.DorisClusterSpec{
				FeSpec: &dorisv1.FeSpec{
					BaseSpec: dorisv1.BaseSpec{
						Replicas: resource.GetInt32Pointer(2),
					},
				},
			},
		},
		{
			Spec: dorisv1.DorisClusterSpec{
				FeSpec: &dorisv1.FeSpec{
					BaseSpec: dorisv1.BaseSpec{
						Replicas: resource.GetInt32Pointer(4),
					},
				},
			},
		},
		{
			Spec: dorisv1.DorisClusterSpec{
				FeSpec: &dorisv1.FeSpec{
					BaseSpec: dorisv1.BaseSpec{
						Replicas: resource.GetInt32Pointer(1),
					},
				},
			},
		},
	}

	osts := []*appv1.StatefulSet{
		{
			Spec: appv1.StatefulSetSpec{
				Replicas: resource.GetInt32Pointer(3),
			},
		},
		{
			Spec: appv1.StatefulSetSpec{
				Replicas: resource.GetInt32Pointer(3),
			},
		},
		{
			Spec: appv1.StatefulSetSpec{
				Replicas: resource.GetInt32Pointer(5),
			},
		},
		{
			Spec: appv1.StatefulSetSpec{
				Replicas: resource.GetInt32Pointer(2),
			},
		},
	}

	res := []int32{3, 3, 4, 2}
	for i := 0; i < len(dcrs); i++ {
		fc.safeScaleDown(dcrs[i], osts[i])
		if *dcrs[i].Spec.FeSpec.Replicas != res[i] {
			t.Errorf("Test_safeScaleDown failed, cluster fe replicas %d, expect result %d", *dcrs[i].Spec.FeSpec.Replicas, res[i])
		}
	}
}

func TestObserverScaleDownRequiresConfiguredSecret(t *testing.T) {
	cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test"}}
	cluster.Spec.FeSpec = &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: resource.GetInt32Pointer(3)}}
	cluster.Spec.AuthSecret = "management"
	st := &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_FE)},
		Spec:       appv1.StatefulSetSpec{Replicas: resource.GetInt32Pointer(4)},
	}
	fc, _ := newFeController(t, st)
	for _, legacy := range []*dorisv1.AdminUser{nil, {Name: "legacy", Password: "legacy-password"}} {
		cluster.Spec.AdminUser = legacy
		err := fc.prepareStatefulsetApply(context.Background(), cluster)
		if !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), "test/management") || strings.Contains(err.Error(), "legacy-password") {
			t.Fatalf("expected the missing management Secret to stop scale-down, got %v", err)
		}
	}
}

func TestObserverScaleDownRequiresManagementBinding(t *testing.T) {
	cluster := rootTestCluster()
	cluster.Spec.AuthSecretProviderClass = "unbound"
	fc, _ := newFeController(t)
	err := fc.dropObserverBySqlClient(context.Background(), fc.K8sclient, cluster)
	if err == nil || !strings.Contains(err.Error(), "management CSI binding") {
		t.Fatalf("expected missing CSI binding to stop observer removal, got %v", err)
	}
}

func TestObserverScaleDownRequiresConfiguration(t *testing.T) {
	cluster := rootTestCluster()
	cluster.Spec.FeSpec.ConfigMapInfo.ConfigMapName = "missing-config"
	fc, _ := newFeController(t)
	err := fc.dropObserverBySqlClient(context.Background(), fc.K8sclient, cluster)
	if err == nil || !strings.Contains(err.Error(), "missing-config") {
		t.Fatalf("expected the missing ConfigMap to stop observer removal, got %v", err)
	}
}
