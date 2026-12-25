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

package resource

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// The BE builder already appends SKIP_CHECK_ULIMIT=true for
// skipDefaultSystemInit and then appends more variables, for example
// ENABLE_WORKLOAD_GROUP. The legacy opt-out must still appear only once.
func TestLegacySkipAddsStartupCheckOptOutOnce(t *testing.T) {
	for _, uid := range []int64{0, 10001} {
		pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "be", Env: []corev1.EnvVar{
			{Name: skipBEStartupCheckEnv, Value: "true"},
			{Name: ENABLE_WORKLOAD_GROUP, Value: "false"},
		}}}}
		if _, err := ApplyBESystemInitForUser(pod, 0, uid, nil, true, false, nil); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, env := range pod.Containers[0].Env {
			if env.Name == skipBEStartupCheckEnv {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("uid %d: SKIP_CHECK_ULIMIT appears %d times: %v", uid, count, pod.Containers[0].Env)
		}
	}
}
