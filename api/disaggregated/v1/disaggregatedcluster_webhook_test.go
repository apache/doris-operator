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
	"strings"
	"testing"
)

func TestDorisDisaggregatedClusterRejectsAdminManagementUser(t *testing.T) {
	validator := &DorisDisaggregatedCluster{}
	cluster := &DorisDisaggregatedCluster{
		Spec: DorisDisaggregatedClusterSpec{
			AdminUser: &AdminUser{Name: "admin"},
		},
	}

	if _, err := validator.ValidateCreate(context.Background(), cluster); err == nil {
		t.Fatal("expected admin management user to be rejected on create")
	}

	if _, err := validator.ValidateUpdate(context.Background(), cluster, cluster); err == nil {
		t.Fatal("expected admin management user to be rejected on update")
	}
}

func TestDorisDisaggregatedClusterAllowsNonAdminManagementUser(t *testing.T) {
	validator := &DorisDisaggregatedCluster{}
	cluster := &DorisDisaggregatedCluster{
		Spec: DorisDisaggregatedClusterSpec{
			AdminUser: &AdminUser{Name: "doris_operator"},
		},
	}

	if _, err := validator.ValidateCreate(context.Background(), cluster); err != nil {
		t.Fatalf("expected non-admin management user to be allowed on create: %v", err)
	}

	if _, err := validator.ValidateUpdate(context.Background(), cluster, cluster); err != nil {
		t.Fatalf("expected non-admin management user to be allowed on update: %v", err)
	}
}

func TestDorisDisaggregatedClusterValidateFEReplicas(t *testing.T) {
	validator := &DorisDisaggregatedCluster{}
	replicas := int32(1)
	electionNumber := int32(2)
	ddc := &DorisDisaggregatedCluster{
		Spec: DorisDisaggregatedClusterSpec{
			FeSpec: FeSpec{
				ElectionNumber: &electionNumber,
				CommonSpec: CommonSpec{
					Replicas: &replicas,
				},
			},
		},
	}

	if _, err := validator.ValidateCreate(context.Background(), ddc); err == nil {
		t.Fatal("expected create validation to reject replicas smaller than electionNumber")
	}
	if _, err := validator.ValidateUpdate(context.Background(), ddc, ddc); err == nil {
		t.Fatal("expected update validation to reject replicas smaller than electionNumber")
	}

	replicas = 2
	if _, err := validator.ValidateCreate(context.Background(), ddc); err != nil {
		t.Fatalf("expected valid create to pass, got %v", err)
	}
	if _, err := validator.ValidateUpdate(context.Background(), ddc, ddc); err != nil {
		t.Fatalf("expected valid update to pass, got %v", err)
	}
}

func TestServiceNamesOnCreateAndUpgrade(t *testing.T) {
	ctx := context.Background()
	cluster := func(ids ...string) *DorisDisaggregatedCluster {
		d := &DorisDisaggregatedCluster{}
		d.Name = "demo"
		for _, id := range ids {
			d.Spec.ComputeGroups = append(d.Spec.ComputeGroups, ComputeGroup{UniqueId: id})
		}
		return d
	}
	validator := cluster()
	for _, ids := range [][]string{{"cg1", "cg1_external"}, {"cg1-external", "cg1"}, {"a_b", "a-b"}, {"fe"}, {"fe_internal"}, {"ms"}, {"cg1", "cg1"}} {
		if _, err := validator.ValidateCreate(ctx, cluster(ids...)); err == nil || !strings.Contains(err.Error(), "demo-") {
			t.Errorf("accepted colliding names %v: %v", ids, err)
		}
	}
	// Neither a hyphen nor the suffix is intrinsically invalid.
	valid := cluster("test-cg", "solo_external", "cg1")
	if _, err := validator.ValidateCreate(ctx, valid); err != nil {
		t.Fatal(err)
	}
	old := cluster("cg1", "cg1_external", "cg2", "cg2_external")
	if _, err := validator.ValidateUpdate(ctx, valid, old); err == nil {
		t.Fatal("allowed new conflicts")
	}
	reordered := cluster("cg2_external", "cg2", "cg1_external", "cg1")
	reordered.Spec.ComputeGroups[3].Image = "doris:updated"
	for _, next := range []*DorisDisaggregatedCluster{reordered, cluster("cg1", "cg1_external", "cg2"), valid} {
		if _, err := validator.ValidateUpdate(ctx, old, next); err != nil {
			t.Fatalf("unrelated edit or repair rejected: %v", err)
		}
	}
	// Same Service name, but a different owner due to underscore normalization.
	if _, err := validator.ValidateUpdate(ctx, old, cluster("cg1", "cg1-external")); err == nil {
		t.Fatal("accepted changed owner at a colliding name")
	}
}
