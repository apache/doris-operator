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

func TestFQDNModeValue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]interface{}
		value  string
		set    bool
		ddcIP  bool
	}{
		{"no fe.conf", map[string]interface{}{}, "", false, false},
		{"key left out", map[string]interface{}{"http_port": "8030"}, "", false, false},
		{"true", map[string]interface{}{"enable_fqdn_mode": "true"}, "true", true, false},
		{"false", map[string]interface{}{"enable_fqdn_mode": " false "}, "false", true, true},
		// The disaggregated FE image keeps only an exact false.
		{"other case", map[string]interface{}{"enable_fqdn_mode": "False"}, "False", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, set := FQDNModeValue(tc.config)
			if value != tc.value || set != tc.set {
				t.Fatalf("FQDNModeValue = %q, %v; want %q, %v", value, set, tc.value, tc.set)
			}
			if got := IsDisaggregatedFEIPMode(tc.config); got != tc.ddcIP {
				t.Fatalf("IsDisaggregatedFEIPMode = %v, want %v", got, tc.ddcIP)
			}
		})
	}
}

func TestHostTypeIP(t *testing.T) {
	env := func(pairs ...string) []corev1.EnvVar {
		var envs []corev1.EnvVar
		for i := 0; i < len(pairs); i += 2 {
			envs = append(envs, corev1.EnvVar{Name: pairs[i], Value: pairs[i+1]})
		}
		return envs
	}
	for _, tc := range []struct {
		name string
		envs []corev1.EnvVar
		want bool
	}{
		{"unset", env("TZ", "UTC"), false},
		{"IP", env("HOST_TYPE", "IP"), true},
		{"FQDN", env("HOST_TYPE", "FQDN"), false},
		// The images compare the value exactly.
		{"lower case", env("HOST_TYPE", "ip"), false},
		{"last value wins", env("HOST_TYPE", "IP", "HOST_TYPE", "FQDN"), false},
		{"last value IP", env("HOST_TYPE", "FQDN", "HOST_TYPE", "IP"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HostTypeIP(tc.envs); got != tc.want {
				t.Fatalf("HostTypeIP = %v, want %v", got, tc.want)
			}
		})
	}
}
