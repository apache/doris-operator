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
)

// forbiddenCause names the cause of a Forbidden API error when the message
// has a known form: Pod Security, a ResourceQuota or RBAC. It keeps names
// and drops the details, which can quote Pod fields and amounts.
func forbiddenCause(err error) string {
	var status apierrors.APIStatus
	if !apierrors.IsForbidden(err) || !errors.As(err, &status) {
		return ""
	}
	message := status.Status().Message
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
	rbacDenial   = regexp.MustCompile(`cannot ([a-z]+) resource "([a-z0-9./-]+)"`)
	resourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./-]*$`)
)

// podSecurityViolation returns the level that Pod Security enforces and the
// controls that the Pod violates. The server writes each control with its
// details in parentheses: "runAsNonRoot != true (pod or container "probe"
// must set securityContext.runAsNonRoot=true)".
func podSecurityViolation(message string) (level string, controls []string, ok bool) {
	_, rest, found := strings.Cut(message, `violates PodSecurity "`)
	if !found {
		return "", nil, false
	}
	level, rest, _ = strings.Cut(rest, `": `)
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
		if control = strings.TrimSpace(control); control != "" && !slices.Contains(controls, control) {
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
	var names []string
	if _, rest, found := strings.Cut(message, "exceeded quota: "); found {
		quota, rest, _ := strings.Cut(rest, ", requested: ")
		requested, _, _ := strings.Cut(rest, ", used: ")
		for _, item := range strings.Split(requested, ",") {
			name, _, _ := strings.Cut(item, "=")
			names = append(names, name)
		}
		return fmt.Sprintf("exceeded ResourceQuota %s: %s", quota, resourceNames(names))
	}
	if _, rest, found := strings.Cut(message, "failed quota: "); found {
		quota, rest, _ := strings.Cut(rest, ": must specify ")
		for _, part := range strings.Split(rest, ";") {
			list, _, _ := strings.Cut(part, " for:")
			names = append(names, strings.Split(list, ",")...)
		}
		return fmt.Sprintf("ResourceQuota %s requires %s", quota, resourceNames(names))
	}
	return ""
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
