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
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func forbidden(message string) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 403, Reason: metav1.StatusReasonForbidden,
		Message: `pods "doris-preflight-1" is forbidden: ` + message}}
}

func TestAPIReasonNamesTheCauseOfAForbiddenRequest(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{`violates PodSecurity "restricted:latest": allowPrivilegeEscalation != false (container "probe" must set securityContext.allowPrivilegeEscalation=false), ` +
			`unrestricted capabilities (container "probe" must set securityContext.capabilities.drop=["ALL"]), runAsNonRoot != true (pod or container "probe" must set securityContext.runAsNonRoot=true), ` +
			`seccompProfile (pod or container "probe" must set securityContext.seccompProfile.type to "RuntimeDefault" or "Localhost")`,
			`Forbidden: violates Pod Security "restricted:latest": allowPrivilegeEscalation != false, unrestricted capabilities, runAsNonRoot != true, seccompProfile`},
		// Details can quote values with parentheses and commas.
		{`violates PodSecurity "baseline:v1.31": forbidden AppArmor profile (container.apparmor.security.beta.kubernetes.io/probe="secret(1), \"x\""), host namespaces (hostNetwork=true)`,
			`Forbidden: violates Pod Security "baseline:v1.31": forbidden AppArmor profile, host namespaces`},
		{`exceeded quota: compute, requested: limits.memory=64Gi,requests.cpu=8, used: requests.cpu=40, limited: requests.cpu=44`,
			`Forbidden: exceeded ResourceQuota compute: limits.memory, requests.cpu`},
		{`failed quota: compute: must specify limits.cpu for: a,b; limits.memory for: a,init`,
			`Forbidden: ResourceQuota compute requires limits.cpu, limits.memory`},
		{`failed quota: compute: must specify limits.cpu,limits.memory`, `Forbidden: ResourceQuota compute requires limits.cpu, limits.memory`},
		{`User "alice@example.com" cannot create resource "pods" in API group "" in the namespace "doris"`, `Forbidden: the CLI user cannot create pods`},
		{`sensitive admission detail`, `Forbidden`},
	} {
		got := apiReason(forbidden(tc.message))
		if got != tc.want {
			t.Errorf("apiReason(%q) = %q, want %q", tc.message, got, tc.want)
		}
		for _, value := range []string{"secret", "64Gi", "alice", "probe,", "hostNetwork"} {
			if strings.Contains(got, value) {
				t.Errorf("apiReason(%q) = %q repeats %q", tc.message, got, value)
			}
		}
	}
}

func statusError(code int32, reason metav1.StatusReason, message string) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: code, Reason: reason, Message: message}}
}

// Webhooks and policies write their own messages, and so can anything else
// that rejects a request: only names in the expected forms are printed.
func TestAPIReasonPrintsOnlyWellFormedNames(t *testing.T) {
	const secret = "DB_PASSWORD=hunter2"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{statusError(400, "", `admission webhook "deny.example.com" denied the request: exceeded quota: env `+secret), `HTTP 400: denied by admission webhook "deny.example.com"`},
		{statusError(403, metav1.StatusReasonForbidden, `admission webhook "validate.kyverno.svc-fail" denied the request: violates PodSecurity "restricted:latest": `+secret),
			`Forbidden: denied by admission webhook "validate.kyverno.svc-fail"`},
		{statusError(422, metav1.StatusReasonInvalid, `pods "p" is forbidden: ValidatingAdmissionPolicy 'deny-bare-pods' with binding 'deny-bare-pods' denied request: `+secret),
			`Invalid: denied by ValidatingAdmissionPolicy "deny-bare-pods"`},
		{statusError(400, "", `admission webhook "`+secret+`" denied the request`), "HTTP 400"},
		{statusError(500, "", "etcd "+secret), "HTTP 500"},
		{forbidden("exceeded quota: env " + secret + " is not allowed"), "Forbidden"},
		{forbidden("failed quota: " + secret + ": must specify limits.cpu"), "Forbidden"},
		{forbidden(`violates PodSecurity "` + secret + `": runAsNonRoot != true (pod must set runAsNonRoot)`), "Forbidden"},
		{forbidden(`violates PodSecurity "restricted:latest": ` + secret + ` (pod must not)`), "Forbidden"},
		{forbidden(`violates PodSecurity "restricted:latest": runAsUser=0`), `Forbidden: violates Pod Security "restricted:latest": runAsUser=0`},
	} {
		got := apiReason(tc.err)
		if got != tc.want || strings.Contains(got, "hunter2") || strings.Contains(got, "DB_PASSWORD") {
			t.Errorf("apiReason(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// identityError wraps a probe failure the way ReadImageIdentity and the
// Operator's identity preparation do.
func identityError(previous bool, cause error) error {
	err := fmt.Errorf("%w; declare runAsUser and runAsGroup to skip the image identity probe, or set Pod-level runAsNonRoot: true for a non-root image",
		identityProbeError{cause})
	if previous {
		return fmt.Errorf("source runtime identity for example/be@sha256:%s: %w; use VerifyOnly with a confirmed source when the old image cannot be identified",
			strings.Repeat("a", 64), err)
	}
	return fmt.Errorf("target runtime identity for example/be: %w", err)
}

func TestIdentityProbeFailuresNameTheirCause(t *testing.T) {
	podSecurity := forbidden(`violates PodSecurity "restricted:latest": runAsNonRoot != true (pod or container "identity" must set securityContext.runAsNonRoot=true)`)
	rejected := apiError{"create disposable *v1.Pod (" + apiReason(podSecurity) + ")", podSecurity}
	quota := forbidden("exceeded quota: compute, requested: requests.cpu=1, used: requests.cpu=4, limited: requests.cpu=4")
	for _, tc := range []struct {
		name, status, message string
		err                   error
	}{
		{"Pod Security", blocked, `the image identity probe violates Pod Security "restricted:latest" (runAsNonRoot != true), and so does the Operator's probe; ` +
			"for a non-root image, set Pod-level runAsNonRoot: true or declare runAsUser and runAsGroup; a root image cannot run where Pod Security enforces restricted",
			identityError(false, rejected)},
		{"Pod Security for the previous image", blocked, `the identity probe of the previous image violates Pod Security "restricted:latest" (runAsNonRoot != true), and so does the Operator's probe; ` +
			"declare the previous identity as volumePermissionMigration.source with mode VerifyOnly, or use a less strict Pod Security level",
			identityError(true, rejected)},
		{"root image", blocked, "the image identity probe did not start: the image runs as root, which runAsNonRoot: true forbids; use an image that runs as a non-root user",
			identityError(false, fmt.Errorf("test/doris-preflight-1: %w (CreateContainerConfigError)", runAsNonRootConflict("container has runAsNonRoot and image will run as root")))},
		{"quota", pending, "image runtime identity could not be verified; supply explicit UID/GID or verify the image probe and pull access " +
			"(probe: create disposable *v1.Pod (Forbidden: exceeded ResourceQuota compute: requests.cpu))",
			identityError(false, apiError{"create disposable *v1.Pod (" + apiReason(quota) + ")", quota})},
	} {
		var results report
		results.renderFailure("spec.beSpec template preparation", tc.err)
		if len(results) != 1 || results[0].Status != tc.status || results[0].Message != tc.message {
			t.Errorf("%s: got %+v", tc.name, results)
		}
	}
}

// The kubelet does not start a container that must run as non-root when the
// image runs as root or names its user. The probe stops at once.
func TestProbeStopsWhenTheKubeletRefusesRunAsNonRoot(t *testing.T) {
	for waiting, want := range map[string]string{
		`container has runAsNonRoot and image will run as root (pod: "test/doris-preflight-1_test(1)", container: probe)`:                                             "the image runs as root, which runAsNonRoot: true forbids",
		`container has runAsNonRoot and image has non-numeric user (doris), cannot verify user is non-root (pod: "test/doris-preflight-1_test(1)", container: probe)`: "the image names a non-numeric user",
	} {
		api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				obj.SetUID("probe")
				return c.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if pod, ok := obj.(*corev1.Pod); ok {
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "probe",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: waiting}}}}
				}
				return nil
			},
		}).Build()
		probes := probeRunner{api: api, timeout: 10 * time.Second}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: "example/be"}}}}
		start := time.Now()
		_, _, err := probes.runPod(context.Background(), pod)
		var results report
		results.probeFailure("spec.beSpec node worker", err, false)
		var conflict nonRootConflict
		if elapsed := time.Since(start); elapsed > 5*time.Second || !errors.As(err, &conflict) || len(results) != 1 || results[0].Status != blocked ||
			!strings.Contains(results[0].Message, want) || strings.Contains(results[0].Message, "doris)") {
			t.Fatalf("after %s: %v %+v", elapsed, err, results)
		}
	}
	if runAsNonRootConflict(`secret "doris" not found`) != nil {
		t.Fatal("another configuration error was taken for a runAsNonRoot conflict")
	}
}

func TestCreateKeepsTheAPIErrorWithoutItsMessage(t *testing.T) {
	podSecurity := forbidden(`violates PodSecurity "restricted:latest": runAsUser=0 (pod must not set runAsUser=0)`)
	api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return podSecurity
		},
	}).Build()
	err := (probeRunner{api: api}).create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test"}}, time.Now().Add(time.Minute))
	var status apierrors.APIStatus
	if err == nil || err.Error() != `create disposable *v1.Pod (Forbidden: violates Pod Security "restricted:latest": runAsUser=0)` ||
		!errors.As(err, &status) || !apierrors.IsForbidden(err) {
		t.Fatalf("got %v", err)
	}
	if apiReason(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("sensitive admission detail"))) != "Forbidden" {
		t.Fatal("an unknown Forbidden cause was printed")
	}
}
