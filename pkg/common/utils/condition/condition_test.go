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

package condition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestClassification(t *testing.T) {
	if Block(ReasonInvalidConfiguration, nil) != nil || Wait(ReasonImageIdentityPending, nil) != nil {
		t.Fatal("classified a nil error")
	}
	inner := errors.New("waiting for image identity probe p")
	err := fmt.Errorf("target runtime identity for doris:test: %w", Wait(ReasonImageIdentityPending, inner))
	classified, ok := From(err)
	if !ok || !classified.Waiting || classified.Reason != ReasonImageIdentityPending || !errors.Is(err, inner) {
		t.Fatalf("lost the classification through wrapping: %+v", classified)
	}
	if err.Error() != "target runtime identity for doris:test: waiting for image identity probe p" {
		t.Fatalf("classification changed the message: %q", err.Error())
	}
	if _, ok := From(errors.New("plain")); ok {
		t.Fatal("classified a plain error")
	}
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "statefulsets"}, "doris-be", errors.New("stale"))
	if !Transient(fmt.Errorf("apply: %w", conflict)) || !Transient(context.Canceled) || Transient(errors.New("plain")) {
		t.Fatal("wrong transient errors")
	}
}

func TestMessageKeepsAdmissionReasonsAndDropsAPIValues(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "doris-helper-check",
		errors.New(`violates PodSecurity "baseline:latest": privileged (container "doris-cgroup-helper" must not set securityContext.privileged=true)`))
	invalid := apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "doris-image-user-1", field.ErrorList{
		field.Invalid(field.NewPath("spec", "containers").Index(0).Child("image"), "registry.example.com/secret-path:tag", "invalid reference format")})
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"admission rejection", Block(ReasonWorkloadGroupHelperBlocked, fmt.Errorf("HelperAdmissionBlocked for doris-be: %w", forbidden)),
			`HelperAdmissionBlocked for doris-be: pods "doris-helper-check" is forbidden: violates PodSecurity "baseline:latest": privileged (container "doris-cgroup-helper" must not set securityContext.privileged=true)`},
		{"invalid object", Block(ReasonImageIdentityBlocked, fmt.Errorf("target runtime identity for doris:test: %w", invalid)),
			"target runtime identity for doris:test: API error Invalid: spec.containers[0].image"},
		{"operator text", Block(ReasonInvalidConfiguration, errors.New(`invalid doris.apache.org/fe-heap-policy value "bogus": expected auto or legacy`)),
			`invalid doris.apache.org/fe-heap-policy value "bogus": expected auto or legacy`},
		{"unclassified API error", fmt.Errorf("apply StatefulSet: %w", invalid), "reconcile failed (API error Invalid: spec.containers[0].image; see the Operator log)"},
		{"unclassified error", errors.New(`properties: line 3: "password=hunter2"`), "reconcile failed (see the Operator log)"},
		{"timeout", fmt.Errorf("list Pods: %w", context.DeadlineExceeded), "reconcile failed (timed out; see the Operator log)"},
	} {
		if got := Message(tc.err); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	if strings.Contains(Message(Block(ReasonImageIdentityBlocked, invalid)), "secret-path") {
		t.Fatal("echoed a manifest value of an API error")
	}
	if got := Message(Block(ReasonInvalidConfiguration, &apierrors.StatusError{ErrStatus: metav1.Status{Message: "no reason"}})); got != "API error Unknown" {
		t.Fatalf("status without a reason: %q", got)
	}
	// A webhook that denies a request without a status code gets 400.
	webhook := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 400,
		Message: `admission webhook "validate.kyverno.svc-fail" denied the request: policy disallow-privileged-containers: privileged containers are not allowed`}}
	if !Rejected(webhook) || !Rejected(forbidden) || Rejected(invalid) {
		t.Fatal("wrong admission rejections")
	}
	if got := Message(Block(ReasonWorkloadGroupHelperBlocked, fmt.Errorf("HelperAdmissionBlocked for doris-be: %w", webhook))); got != "HelperAdmissionBlocked for doris-be: "+webhook.Error() {
		t.Fatalf("lost the policy text of a webhook: %q", got)
	}
	// A ValidatingAdmissionPolicy denies with Invalid by default.
	policy := apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "doris-helper-check", nil)
	policy.ErrStatus.Message = `pods "doris-helper-check" is forbidden: ValidatingAdmissionPolicy 'no-privileged' with binding 'no-privileged' denied request: privileged containers are not allowed`
	if !Rejected(policy) || Message(Block(ReasonWorkloadGroupHelperBlocked, policy)) != policy.ErrStatus.Message {
		t.Fatalf("lost the policy text of a ValidatingAdmissionPolicy: %q", Message(Block(ReasonWorkloadGroupHelperBlocked, policy)))
	}
}

func TestTruncateKeepsCharacters(t *testing.T) {
	short := "short message"
	if Truncate(short) != short {
		t.Fatal("changed a short message")
	}
	long := strings.Repeat("界", MaxMessageLength)
	got := Truncate(long)
	if len(got) > MaxMessageLength || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Fatalf("len=%d valid=%v", len(got), utf8.ValidString(got))
	}
}

func TestNamesStatefulSet(t *testing.T) {
	for _, tc := range []struct {
		message, sts string
		want         bool
	}{
		{"review outstanding requests ... before expanding legacy PVC be-log-ddc-cg2-0 to 12Gi", "ddc-cg2", true},
		{"review outstanding requests ... before expanding legacy PVC be-log-ddc-cg20-0 to 12Gi", "ddc-cg2", false},
		{"StatefulSet ddc-cg2 only supports increasing storage. Restore ...", "ddc-cg2", true},
		{"cannot resolve the PVC selector for StatefulSet ddc-cg2", "ddc-cg2", true},
		{"StatefulSet ddc-cg2x only supports increasing storage", "ddc-cg2", false},
		{"PVC be-storage-dcr-cn-1 requests 6Gi, reported capacity 5Gi", "dcr-cn", true},
		{"PVC be-storage-dcr-cn-1 requests 6Gi, reported capacity 5Gi", "dcr", false},
		{"PVC be-storage-dcr-cn-1 requests 6Gi", "", false},
		{"PVC x-a.b-1", "a.b", false},
	} {
		if got := NamesStatefulSet(tc.message, tc.sts); got != tc.want {
			t.Errorf("NamesStatefulSet(%q, %q) = %v, want %v", tc.message, tc.sts, got, tc.want)
		}
	}
}
