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
	"strings"
	"testing"
)

// The meta service controller records an event before it rejects an empty
// FoundationDB address. Preflight renders with that controller, so it must
// not crash; it reports the missing connection string instead.
func TestPreflightReportsUnconfiguredFoundationDB(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata:
  name: disaggregated
  namespace: doris
spec:
  metaService:
    image: doris:ms
    fdb: {}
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
	if len(components) == 0 || components[0].renderErr == nil || fdb == nil {
		t.Fatalf("expected a meta service render failure for the empty FoundationDB address: %d components", len(components))
	}
	var results report
	results.renderFailure(components[0].name+" template preparation", components[0].renderErr)
	results.checkDependencies(context.Background(), probeRunner{}, components[0], fdb, nil, "", false)
	for _, f := range results {
		if f.Check == "FoundationDB" && f.Status == pending && f.Message == "verify the configured connection string and coordinator reachability" {
			return
		}
	}
	t.Fatalf("missing the pending FoundationDB result: %v", results)
}
