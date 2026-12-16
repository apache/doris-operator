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
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ServiceNameConflict contains only resource identities for preflight diagnostics.
// +kubebuilder:object:generate=false
type ServiceNameConflict struct {
	Name   string
	Owners []string
}

func (c *ServiceNameConflict) Error() string {
	return fmt.Sprintf("Service %q is shared by %s. Choose compute group IDs that generate distinct Service names", c.Name, strings.Join(c.Owners, ", "))
}

// ServiceConflicts identifies the components that would write each ambiguous Service.
// +kubebuilder:object:generate=false
type ServiceConflicts map[string]error

// ServiceNameConflicts checks final Kubernetes names, including the suffix used
// for client access. Admission passes the previous cluster so that users
// can edit unrelated settings or repair existing conflicts incrementally.
// Reconciliation and preflight pass nil to protect all ambiguous Services.
func (ddc *DorisDisaggregatedCluster) ServiceNameConflicts(previous *DorisDisaggregatedCluster) ServiceConflicts {
	var old map[string][]string
	if previous != nil {
		old = previous.serviceNames()
	}
	conflicts := make(ServiceConflicts)
	for name, owners := range ddc.serviceNames() {
		if len(owners) < 2 || inheritedConflict(owners, old[name]) {
			continue
		}
		slices.Sort(owners)
		conflicts[name] = &ServiceNameConflict{Name: name, Owners: owners}
	}
	return conflicts
}

func (ddc *DorisDisaggregatedCluster) serviceNames() map[string][]string {
	names := map[string][]string{
		ddc.GetFEServiceName():         {"FE access"},
		ddc.GetFEInternalServiceName(): {"FE internal"},
		ddc.GetMSServiceName():         {"MetaService"},
	}
	for i := range ddc.Spec.ComputeGroups {
		group := &ddc.Spec.ComputeGroups[i]
		internal, external := ddc.GetCGServiceName(group), ddc.GetCGExternalServiceName(group)
		names[internal] = append(names[internal], fmt.Sprintf("compute group %q (internal)", group.UniqueId))
		names[external] = append(names[external], fmt.Sprintf("compute group %q (access)", group.UniqueId))
	}
	return names
}

// A change of owner at the same Service name is a new conflict, even if
// the number of owners stayed the same. Group order has no significance.
func inheritedConflict(current, previous []string) bool {
	if len(current) > len(previous) {
		return false
	}
	counts := make(map[string]int)
	for _, v := range previous {
		counts[v]++
	}
	for _, v := range current {
		counts[v]--
		if counts[v] < 0 {
			return false
		}
	}
	return true
}

// First returns a deterministic diagnostic for admission and preflight.
func (conflicts ServiceConflicts) First() error {
	if len(conflicts) == 0 {
		return nil
	}
	return conflicts[slices.Sorted(maps.Keys(conflicts))[0]]
}
