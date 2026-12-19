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

package charts_test

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestOperatorLeaderElection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values string
		want   []string
	}{
		{name: "default", want: []string{"--leader-elect"}},
		{
			name:   "all",
			values: "dorisOperator:\n  leaderElection: {leaseDuration: 170s, renewDeadline: 100s, retryPeriod: 5s}",
			want: []string{"--leader-elect", "--leader-election-lease-duration=170s",
				"--leader-election-renew-deadline=100s", "--leader-election-retry-period=5s"},
		},
		{
			name:   "one",
			values: "dorisOperator:\n  leaderElection: {retryPeriod: 10s}",
			want:   []string{"--leader-elect", "--leader-election-retry-period=10s"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderTemplate(t, "doris-operator", "templates/deployment.yaml", tc.values)
			var deployment appsv1.Deployment
			if err := yaml.UnmarshalStrict(out, &deployment); err != nil {
				t.Fatal(err)
			}
			pod := deployment.Spec.Template.Spec
			if got := pod.Containers[0].Args; !slices.Equal(got, tc.want) {
				t.Errorf("args = %q, want %q", got, tc.want)
			}
			// The Pod must outlive the manager's 30s graceful shutdown to release the lease.
			if got := pod.TerminationGracePeriodSeconds; got == nil || *got <= 30 {
				t.Errorf("terminationGracePeriodSeconds = %v, want more than 30", got)
			}
		})
	}
}
