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

package mysql

import "testing"

func TestBuildSeqNumberToFrontendMap(t *testing.T) {
	const tpl = "doriscluster-sample-fe"
	frontends := []*Frontend{
		{Host: "doriscluster-sample-fe-0.doriscluster-sample-fe-internal.doris.svc.cluster.local"},
		{Host: "10.0.0.11"},
		// Registered with the old IP of a recreated Pod in IP mode.
		{Host: "10.0.0.99"},
	}
	ipMap := map[string]string{"10.0.0.11": "doriscluster-sample-fe-1"}
	got, err := BuildSeqNumberToFrontendMap(frontends, ipMap, tpl)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != frontends[0] || got[1] != frontends[1] {
		t.Fatalf("unexpected map %v", got)
	}
	// FQDN mode passes no IP map; an IP host must not panic either.
	got, err = BuildSeqNumberToFrontendMap(frontends, nil, tpl)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != frontends[0] {
		t.Fatalf("unexpected map %v", got)
	}
}
