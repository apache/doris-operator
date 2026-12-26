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

package preflight

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The address of FoundationDB can also be in envVars, so the Operator accepts a
// cluster without it. Preflight renders with the same controller: it must not
// block, names the missing address, and leaves the connection to the user.
func TestPreflightReportsUnconfiguredFoundationDB(t *testing.T) {
	for env, reminders := range map[string]int{"": 1, `
    envVars:
    - name: FDB_ENDPOINT
      value: "fdb:id@192.0.2.9:4500"`: 0} {
		m, err := decodeManifest(strings.NewReader(`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata:
  name: disaggregated
  namespace: doris
spec:
  metaService:
    image: doris:ms
    containerSecurityContext: {runAsUser: 0, runAsGroup: 0}
    fdb: {}` + env + `
  feSpec:
    image: doris:fe
  computeGroups:
  - uniqueId: compute-1
    image: doris:be
`))
		if err != nil {
			t.Fatal(err)
		}
		components, fdb, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
		if err != nil {
			t.Fatal(err)
		}
		if len(components) == 0 || components[0].renderErr != nil || fdb == nil {
			t.Fatalf("a cluster without a FoundationDB address does not render: %+v", components)
		}
		if got := components[0].reminders; len(got) != reminders || reminders != 0 && !strings.Contains(got[0], "spec.metaService.fdb.address") {
			t.Errorf("got the reminders %q, want %d about the missing address", got, reminders)
		}
		var results report
		results.checkDependencies(context.Background(), probeRunner{}, components[0], fdb, nil, "", false)
		if !slices.ContainsFunc(results, func(f finding) bool {
			return f.Check == "FoundationDB" && f.Status == pending && f.Message == "verify the configured connection string and coordinator reachability"
		}) {
			t.Errorf("missing the pending FoundationDB result: %v", results)
		}
	}
}
