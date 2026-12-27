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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// HOST_TYPE is the environment variable that makes the BE, CN and Broker
// images register their Pods by IP instead of by hostname when it is IP.
const HOST_TYPE = "HOST_TYPE"

// FQDNModeValue returns the enable_fqdn_mode value of a parsed fe.conf and
// whether the file sets it.
func FQDNModeValue(config map[string]interface{}) (string, bool) {
	v, ok := config[ENABLE_FQDN]
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return strings.TrimSpace(s), true
}

// IsDisaggregatedFEIPMode reports whether a fe.conf from a ConfigMap starts
// a disaggregated FE in IP mode. The disaggregated FE image adds
// enable_fqdn_mode = true unless the file sets it to false.
func IsDisaggregatedFEIPMode(config map[string]interface{}) bool {
	v, ok := FQDNModeValue(config)
	return ok && v == "false"
}

// FEStartMode returns the mode, START_MODEL_FQDN or START_MODEL_IP, for which
// the Operator built the FE Pod of a DorisCluster. The readiness probe of FQDN
// mode looks up the hostname. Releases before 26.0.0, which did not set
// DNS_READY_TIMEOUT, used the same probe in both modes. Their Pods do not tell
// the mode, and the result is empty.
func FEStartMode(pod *corev1.PodSpec) string {
	for _, c := range pod.Containers {
		if c.Name != "fe" || c.ReadinessProbe == nil {
			continue
		}
		if exec := c.ReadinessProbe.Exec; exec != nil && strings.Contains(strings.Join(exec.Command, " "), "hostname -f") {
			return START_MODEL_FQDN
		}
		if slices.ContainsFunc(c.Env, func(env corev1.EnvVar) bool { return env.Name == DNS_READY_TIMEOUT }) {
			return START_MODEL_IP
		}
	}
	return ""
}

// HostTypeIP reports whether envs set HOST_TYPE=IP. When a name repeats,
// the container gets the last value.
func HostTypeIP(envs []corev1.EnvVar) bool {
	value := ""
	for _, env := range envs {
		if env.Name == HOST_TYPE {
			value = env.Value
		}
	}
	return value == START_MODEL_IP
}
