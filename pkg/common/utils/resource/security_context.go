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
	"reflect"

	corev1 "k8s.io/api/core/v1"
)

// UnprivilegedInitSecurityContext clones a container SecurityContext for
// file-preparation initContainers so created files inherit the main
// container's identity and Pod Security hardening without inheriting privilege
// escalation.
//
// Only privilege-granting fields are stripped:
//   - Privileged is cleared when true (explicit false is preserved).
//   - Capabilities.Add is cleared; Capabilities itself is cleared if Drop is empty.
//
// Returns nil when sc is nil or becomes empty after stripping.
func UnprivilegedInitSecurityContext(sc *corev1.SecurityContext) *corev1.SecurityContext {
	if sc == nil {
		return nil
	}
	out := sc.DeepCopy()
	if out.Privileged != nil && *out.Privileged {
		out.Privileged = nil
	}
	if out.Capabilities != nil {
		out.Capabilities.Add = nil
		if len(out.Capabilities.Drop) == 0 {
			out.Capabilities = nil
		}
	}
	if reflect.DeepEqual(*out, corev1.SecurityContext{}) {
		return nil
	}
	return out
}
