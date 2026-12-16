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

package v1

import (
	"context"
	"testing"
)

func TestDorisClusterRejectsAdminManagementUser(t *testing.T) {
	validator := &DorisCluster{}
	cluster := &DorisCluster{
		Spec: DorisClusterSpec{
			AdminUser: &AdminUser{Name: "admin"},
		},
	}

	if _, err := validator.ValidateCreate(context.Background(), cluster); err == nil {
		t.Fatal("expected admin management user to be rejected on create")
	}

	replicas := int32(3)
	cluster.Spec.FeSpec = &FeSpec{BaseSpec: BaseSpec{Replicas: &replicas}}
	if _, err := validator.ValidateUpdate(context.Background(), cluster, cluster); err == nil {
		t.Fatal("expected admin management user to be rejected on update")
	}
}

func TestDorisClusterAllowsNonAdminManagementUser(t *testing.T) {
	validator := &DorisCluster{}
	cluster := &DorisCluster{
		Spec: DorisClusterSpec{
			AdminUser: &AdminUser{Name: "doris_operator"},
		},
	}

	if _, err := validator.ValidateCreate(context.Background(), cluster); err != nil {
		t.Fatalf("expected non-admin management user to be allowed on create: %v", err)
	}

	replicas := int32(3)
	cluster.Spec.FeSpec = &FeSpec{BaseSpec: BaseSpec{Replicas: &replicas}}
	if _, err := validator.ValidateUpdate(context.Background(), cluster, cluster); err != nil {
		t.Fatalf("expected non-admin management user to be allowed on update: %v", err)
	}
}

func TestValidateUpdateWithoutManagedFE(t *testing.T) {
	ctx := context.Background()
	replicas := int32(3)
	old := &DorisCluster{Spec: DorisClusterSpec{FeSpec: &FeSpec{BaseSpec: BaseSpec{Replicas: &replicas}}}}
	next := &DorisCluster{}
	if warnings, err := old.ValidateUpdate(ctx, old, next); err != nil || len(warnings) != 1 {
		t.Fatalf("removing FE should warn: warnings=%v err=%v", warnings, err)
	}
	if warnings, err := old.ValidateUpdate(ctx, next, next); err != nil || len(warnings) != 0 {
		t.Fatalf("external FE: warnings=%v err=%v", warnings, err)
	}
	next.Spec.AdminUser = &AdminUser{Name: "admin"}
	if _, err := old.ValidateUpdate(ctx, old, next); err == nil {
		t.Fatal("removing FE bypassed management user validation")
	}
	next = old.DeepCopy()
	*next.Spec.FeSpec.Replicas = 1
	if _, err := old.ValidateUpdate(ctx, old, next); err == nil {
		t.Fatal("expected the FE election number check to remain active")
	}
}
