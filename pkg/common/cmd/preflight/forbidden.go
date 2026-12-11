// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
)

// rejectionCause names the cause of a rejected request when the message has
// a known form: an admission webhook or policy, Pod Security, a
// ResourceQuota or RBAC. It keeps names and drops the details, which can
// quote Pod fields, amounts or text that a webhook chose.
func rejectionCause(err error) string {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return ""
	}
	message := status.Status().Message
	// A webhook or policy writes its own message, which can contain the
	// phrases below: name it and stop.
	if match := webhookDenial.FindStringSubmatch(message); match != nil {
		return named("denied by admission webhook %q", match[1])
	}
	if match := policyDenial.FindStringSubmatch(message); match != nil {
		return named("denied by ValidatingAdmissionPolicy %q", match[1])
	}
	if !apierrors.IsForbidden(err) || strings.Contains(message, "admission webhook ") || strings.Contains(message, "ValidatingAdmissionPolicy ") {
		return ""
	}
	if level, controls, ok := podSecurityViolation(message); ok {
		return fmt.Sprintf("violates Pod Security %q: %s", level, strings.Join(controls, ", "))
	}
	if cause := quotaRejection(message); cause != "" {
		return cause
	}
	if match := rbacDenial.FindStringSubmatch(message); match != nil {
		return fmt.Sprintf("the CLI user cannot %s %s", match[1], match[2])
	}
	return ""
}

var (
	webhookDenial      = regexp.MustCompile(`admission webhook "([^"]+)" denied the request`)
	policyDenial       = regexp.MustCompile(`ValidatingAdmissionPolicy '([^']+)' with binding '[^']*' denied request`)
	rbacDenial         = regexp.MustCompile(`cannot ([a-z]+) resource "([a-z0-9./-]+)" in API group "`)
	resourceName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./-]*$`)
	podSecurityLevel   = regexp.MustCompile(`^(privileged|baseline|restricted):(latest|v[0-9]+\.[0-9]+)$`)
	podSecurityControl = regexp.MustCompile(`^[A-Za-z][A-Za-z ]{0,62}( != (true|false)|=0)?$`)
)

// named formats a cause around an object name, or returns "" when the text
// is not a valid object name.
func named(format, name string) string {
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return ""
	}
	return fmt.Sprintf(format, name)
}

// podSecurityViolation returns the level that Pod Security enforces and the
// controls that the Pod violates. The server writes each control with its
// details in parentheses: "runAsNonRoot != true (pod or container "probe"
// must set securityContext.runAsNonRoot=true)".
func podSecurityViolation(message string) (level string, controls []string, ok bool) {
	_, rest, found := strings.Cut(message, `violates PodSecurity "`)
	if !found {
		return "", nil, false
	}
	if level, rest, found = strings.Cut(rest, `": `); !found || !podSecurityLevel.MatchString(level) {
		return "", nil, false
	}
	var names strings.Builder
	depth, quoted, escaped := 0, false, false
	for _, r := range rest {
		if depth == 0 && r != '(' {
			names.WriteRune(r)
			continue
		}
		switch {
		case escaped:
			escaped = false
		case quoted && r == '\\':
			escaped = true
		case r == '"':
			quoted = !quoted
		case quoted:
		case r == '(':
			depth++
		case r == ')':
			depth--
		}
	}
	for _, control := range strings.Split(names.String(), ",") {
		if control = strings.TrimSpace(control); !podSecurityControl.MatchString(control) {
			return "", nil, false
		}
		if !slices.Contains(controls, control) {
			controls = append(controls, control)
		}
	}
	return level, controls, true
}

// quotaRejection names the ResourceQuota and the resources of a quota
// rejection: "exceeded quota: compute, requested: requests.cpu=2, used: ...,
// limited: ..." or "failed quota: compute: must specify limits.cpu for: a,b;
// limits.memory for: a". Earlier servers wrote "must specify
// limits.cpu,limits.memory".
func quotaRejection(message string) string {
	var quota, format string
	var names []string
	if _, rest, found := strings.Cut(message, "exceeded quota: "); found {
		var requested string
		if quota, requested, found = strings.Cut(rest, ", requested: "); !found {
			return ""
		}
		requested, _, _ = strings.Cut(requested, ", used: ")
		for _, item := range strings.Split(requested, ",") {
			name, _, _ := strings.Cut(item, "=")
			names = append(names, name)
		}
		format = "exceeded ResourceQuota %s: %s"
	} else if _, rest, found := strings.Cut(message, "failed quota: "); found {
		var missing string
		if quota, missing, found = strings.Cut(rest, ": must specify "); !found {
			return ""
		}
		for _, part := range strings.Split(missing, ";") {
			list, _, _ := strings.Cut(part, " for:")
			names = append(names, strings.Split(list, ",")...)
		}
		format = "ResourceQuota %s requires %s"
	} else {
		return ""
	}
	resources := resourceNames(names)
	if resources == "" || len(validation.IsDNS1123Subdomain(quota)) != 0 {
		return ""
	}
	return fmt.Sprintf(format, quota, resources)
}

func resourceNames(names []string) string {
	var unique []string
	for _, name := range names {
		if name = strings.TrimSpace(name); resourceName.MatchString(name) && !slices.Contains(unique, name) {
			unique = append(unique, name)
		}
	}
	return strings.Join(unique, ", ")
}

// nonRootConflict is a probe container that the kubelet does not start
// because the Pod requires runAsNonRoot and the image runs as root or names
// a non-numeric user. A Doris Pod with the same image and settings fails the
// same way.
type nonRootConflict string

func (e nonRootConflict) Error() string { return string(e) }

func runAsNonRootConflict(waiting string) error {
	switch {
	case strings.Contains(waiting, "image will run as root"):
		return nonRootConflict("the image runs as root, which runAsNonRoot: true forbids; use an image that runs as a non-root user")
	case strings.Contains(waiting, "image has non-numeric user"):
		return nonRootConflict("the image names a non-numeric user, so the kubelet cannot verify runAsNonRoot: true; declare runAsUser and runAsGroup")
	}
	return nil
}

// apiError prints only its text, which apiReason built, but keeps the API
// error for classification: the server's message can quote supplied values.
type apiError struct {
	text string
	err  error
}

func (e apiError) Error() string { return e.text }

func (e apiError) Unwrap() error { return e.err }
