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

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// LegacyInitImage is the image that Operators before 27.0.0 used for init
// containers when systemInitialization named none.
const LegacyInitImage = "selectdb/alpine:latest"

// SystemInitialization returns the systemInitialization of a DorisCluster
// component, with an empty initImage when the cluster names none. Earlier
// Operators ran the BE image on the BE even when it named LegacyInitImage.
func SystemInitialization(spec *v1.BaseSpec, component v1.ComponentType) *v1.SystemInitialization {
	if component != v1.Component_BE {
		return spec.SystemInitialization
	}
	return withoutLegacyInitImage(spec.SystemInitialization)
}

// DisaggregatedSystemInitialization returns the systemInitialization of a
// DorisDisaggregatedCluster component, with an empty initImage when the
// cluster names none. Earlier Operators then wrote LegacyInitImage into the
// custom resource, so it does not show a choice of the user.
func DisaggregatedSystemInitialization(spec *dv1.CommonSpec) *v1.SystemInitialization {
	return withoutLegacyInitImage((*v1.SystemInitialization)(spec.SystemInitialization))
}

func withoutLegacyInitImage(si *v1.SystemInitialization) *v1.SystemInitialization {
	if si == nil || si.InitImage != LegacyInitImage {
		return si
	}
	omitted := *si
	omitted.InitImage = ""
	return &omitted
}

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
	return applyBESystemInit(pod, 0, nil, mode, skip, false, config)
}

// ApplyBESystemInitForUser applies the same policy using the resolved image
// identity. initialized reports that the live StatefulSet has a default-init.
// A non-root component then keeps it when neither mode nor skip is set: its
// nodes may depend on it, and the Operator cannot tell whether they keep the
// settings after a reboot.
func ApplyBESystemInitForUser(pod *corev1.PodSpec, index int, uid int64, mode *string, skip, initialized bool, config map[string]interface{}) (BESystemInitPolicy, error) {
	return applyBESystemInit(pod, index, &uid, mode, skip, initialized, config)
}

func ValidateBESystemInitMode(mode *string, skip bool) error {
	if mode == nil {
		return nil
	}
	if skip {
		return fmt.Errorf("systemInitMode conflicts with skipDefaultSystemInit: true")
	}
	if *mode != SystemInitOperator && *mode != SystemInitNodePrepared {
		return fmt.Errorf("invalid systemInitMode %q, use Operator or NodePrepared", *mode)
	}
	return nil
}

func applyBESystemInit(pod *corev1.PodSpec, index int, resolvedUID *int64, mode *string, skip, initialized bool, config map[string]interface{}) (BESystemInitPolicy, error) {
	main := &pod.Containers[index]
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
	if resolvedUID != nil {
		uid = resolvedUID
	}
	if uid != nil && *uid == 0 && runAsNonRoot {
		return BESystemInitPolicy{}, fmt.Errorf("runAsNonRoot: true conflicts with runAsUser: 0")
	}
	// A kept default-init leaves the startup checks as they were as well.
	nodePrepared := (runAsNonRoot || ptr.Deref(uid, 0) != 0) && !initialized
	policy := BESystemInitPolicy{Mode: SystemInitOperator, LegacySkip: skip}
	if err := ValidateBESystemInitMode(mode, skip); err != nil {
		return policy, err
	}
	switch {
	case mode != nil:
		policy.Mode = *mode
	case skip || nodePrepared:
		policy.Mode = SystemInitNodePrepared
	default:
		policy.IdentityUnspecified = uid == nil
	}
	policy.RequiresNewOperator = !skip && (mode != nil || nodePrepared)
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
		if !slices.Contains(main.Env, optOut) {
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

// NonRootSystemInitialization returns the UID that the init container of a
// custom systemInitialization runs as when that UID is not 0. The container
// takes the Pod's identity, which is the image's non-root user after the
// Operator resolves it. The container is privileged, but its non-root
// process has no capabilities, so commands such as sysctl fail or are ignored.
func NonRootSystemInitialization(pod *corev1.PodSpec) (int64, bool) {
	i := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == SystemInitContainerName })
	if i < 0 {
		return 0, false
	}
	var uid *int64
	if pod.SecurityContext != nil {
		uid = pod.SecurityContext.RunAsUser
	}
	if sc := pod.InitContainers[i].SecurityContext; sc != nil && sc.RunAsUser != nil {
		uid = sc.RunAsUser
	}
	if uid == nil || *uid == 0 {
		return 0, false
	}
	return *uid, true
}

// BEStartupCheckState describes the effective startup checks in a rendered BE.
func BEStartupCheckState(main *corev1.Container, config map[string]interface{}) string {
	_, value, unknown := beStartupCheckSetting(main, config)
	if unknown {
		return "unverified"
	}
	if value == "true" {
		return "skipped"
	}
	return "enabled"
}
