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
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

const (
	SystemInitOperator     = "Operator"
	SystemInitNodePrepared = "NodePrepared"
	skipBEStartupCheckEnv  = "SKIP_CHECK_ULIMIT"
)

type BESystemInitPolicy struct {
	Mode                   string
	LegacySkip             bool
	RequiresNewOperator    bool
	IdentityUnspecified    bool
	StartupCheckUnverified bool
}

// ApplyBESystemInit selects the node initialization policy on a BE, CN or Compute
// template after the main container's security context has been set. If neither
// the CR nor an identity resolver supplies a UID, use the legacy default unless
// runAsNonRoot requires a non-root image.
func ApplyBESystemInit(pod *corev1.PodSpec, mode *string, skip bool, config map[string]interface{}) (BESystemInitPolicy, error) {
	main := &pod.Containers[0]
	var uid *int64
	var runAsNonRoot bool
	if sc := pod.SecurityContext; sc != nil {
		uid, runAsNonRoot = sc.RunAsUser, ptr.Deref(sc.RunAsNonRoot, false)
	}
	if sc := main.SecurityContext; sc != nil {
		if sc.RunAsUser != nil {
			uid = sc.RunAsUser
		}
		runAsNonRoot = ptr.Deref(sc.RunAsNonRoot, runAsNonRoot)
	}
	if uid != nil && *uid == 0 && runAsNonRoot {
		return BESystemInitPolicy{}, fmt.Errorf("runAsNonRoot: true conflicts with runAsUser: 0")
	}
	nonRoot := runAsNonRoot || ptr.Deref(uid, 0) != 0
	policy := BESystemInitPolicy{Mode: SystemInitOperator, LegacySkip: skip}
	switch {
	case mode != nil && skip:
		return policy, fmt.Errorf("systemInitMode conflicts with skipDefaultSystemInit: true")
	case mode != nil:
		policy.Mode = *mode
		if policy.Mode != SystemInitOperator && policy.Mode != SystemInitNodePrepared {
			return policy, fmt.Errorf("invalid systemInitMode %q, use Operator or NodePrepared", policy.Mode)
		}
	case skip || nonRoot:
		policy.Mode = SystemInitNodePrepared
	default:
		policy.IdentityUnspecified = uid == nil
	}
	policy.RequiresNewOperator = !skip && (mode != nil || nonRoot)
	if policy.RequiresNewOperator {
		source, value, unknown := beStartupCheckSetting(main, config)
		if value == "true" {
			return policy, fmt.Errorf("%s sets SKIP_CHECK_ULIMIT=true, remove it to keep BE startup checks enabled", source)
		}
		policy.StartupCheckUnverified = unknown
	}
	if policy.Mode == SystemInitNodePrepared {
		pod.InitContainers = slices.DeleteFunc(pod.InitContainers, func(init corev1.Container) bool {
			return init.Name == DefaultSystemInitContainerName
		})
	}
	if skip {
		// The normal builders already append this flag. Some callers, such as
		// Preflight for Compute, assemble the main container from the common spec.
		optOut := corev1.EnvVar{Name: skipBEStartupCheckEnv, Value: "true"}
		if len(main.Env) == 0 || main.Env[len(main.Env)-1] != optOut {
			main.Env = append(main.Env, optOut)
		}
	}
	return policy, nil
}

func beStartupCheckSetting(main *corev1.Container, config map[string]interface{}) (source, value string, unknown bool) {
	// start_be.sh reads and exports uppercase be.conf variables after receiving
	// the Pod environment. Preserve that precedence in the shared policy.
	if value, ok := config[skipBEStartupCheckEnv].(string); ok {
		value = strings.TrimSpace(value)
		fields := strings.Fields(value)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "#") {
			value = fields[0]
		}
		if value == `"true"` || value == "'true'" {
			value = "true"
		}
		return "be.conf", value, strings.ContainsAny(value, "$`\\\"'")
	}
	for i := len(main.Env) - 1; i >= 0; i-- {
		env := main.Env[i]
		if env.Name == skipBEStartupCheckEnv {
			return "envVars", env.Value, env.ValueFrom != nil || strings.Contains(env.Value, "$(")
		}
	}
	return "", "", len(main.EnvFrom) != 0
}
