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

package runtimeuser

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const restrictedRejection = `violates PodSecurity "restricted:latest": unrestricted capabilities (container "migrate-volume-permissions" must not include "CHOWN", "DAC_OVERRIDE", "FOWNER" in securityContext.capabilities.add), runAsNonRoot != true (container "migrate-volume-permissions" must not set securityContext.runAsNonRoot=false), runAsUser=0 (container "migrate-volume-permissions" must not set runAsUser=0)`

func dryRunCreate(opts []client.CreateOption) bool {
	options := client.CreateOptions{}
	options.ApplyOptions(opts)
	return slices.Contains(options.DryRun, metav1.DryRunAll)
}

// admissionClient answers the dry-run Pod creation of the migration
// admission check with admit, and records each checked Pod.
func admissionClient(base client.Client, admit func(*corev1.Pod) error) (client.Client, *[]*corev1.Pod) {
	var checked []*corev1.Pod
	return interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		pod, ok := obj.(*corev1.Pod)
		if !ok || !dryRunCreate(opts) || pod.GenerateName != migrationCheckName+"-" {
			return c.Create(ctx, obj, opts...)
		}
		checked = append(checked, pod.DeepCopy())
		return admit(pod)
	}}), &checked
}

func assertNoMigrationState(t *testing.T, c client.Client, st *appsv1.StatefulSet) {
	t.Helper()
	ctx := context.Background()
	var cm corev1.ConfigMap
	if err := c.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: migrationConfigMap(st)}, &cm); !apierrors.IsNotFound(err) {
		t.Fatalf("recorded a migration that admission rejects: %v %v", err, cm.Data)
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(ctx, &claims); err != nil {
		t.Fatal(err)
	}
	for _, pvc := range claims.Items {
		if HasMigrationProtection(&pvc) || pvc.Annotations[migrationProtection] != "" {
			t.Fatalf("protected PVC %s for a migration that admission rejects", pvc.Name)
		}
	}
}

func protectedClaims(t *testing.T, c client.Client) []string {
	t.Helper()
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(context.Background(), &claims); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, pvc := range claims.Items {
		if HasMigrationProtection(&pvc) {
			names = append(names, pvc.Name)
		}
	}
	slices.Sort(names)
	return names
}

// In a namespace that rejects the root repair init, the first rollout of an
// Auto migration keeps the current template. Nothing is recorded, so the user
// can switch to VerifyOnly or restore the old image without a rollback.
func TestMigrationAdmissionRejectionKeepsTheTemplate(t *testing.T) {
	ctx := context.Background()
	owner, old, desired, base, _ := migrationFixture(t, 2)
	reject := true
	c, checked := admissionClient(base, func(pod *corev1.Pod) error {
		if !reject {
			return nil
		}
		return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.GenerateName+"x7k2p", errors.New(restrictedRejection))
	})
	var messages []string
	for i := 0; i < 2; i++ {
		err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil)
		if reason, waiting := classification(t, err); reason != condition.ReasonVolumePermissionMigrationBlocked || waiting || !apierrors.IsForbidden(err) {
			t.Fatalf("rejection is not a blocked migration: %v", err)
		}
		messages = append(messages, condition.Message(err))
	}
	for _, want := range []string{`pods "doris-migration-check" is forbidden: ` + restrictedRejection, "so the StatefulSet keeps its template",
		"Auto adds the root init container migrate-volume-permissions", "prepare the PVCs for 10001:10001 and declare volumePermissionMigration mode VerifyOnly"} {
		if !strings.Contains(messages[0], want) {
			t.Fatalf("message lacks %q: %s", want, messages[0])
		}
	}
	if messages[0] != messages[1] || strings.Contains(messages[0], "x7k2p") {
		t.Fatalf("the rejection message is not stable: %q", messages)
	}
	assertNoMigrationState(t, c, old)

	// The checked Pod is a Pod of the first ordinal with the repair init.
	pod := (*checked)[0]
	if i := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "data" }); i < 0 ||
		pod.Spec.Volumes[i].PersistentVolumeClaim == nil || pod.Spec.Volumes[i].PersistentVolumeClaim.ClaimName != "data-doris-be-0" {
		t.Fatalf("the checked Pod does not mount the claim of ordinal 0: %+v", pod.Spec.Volumes)
	}
	if pod.Namespace != old.Namespace || pod.Annotations[migrationAnnotation] == "" ||
		!slices.ContainsFunc(pod.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == permissionRepairName }) {
		t.Fatalf("the checked Pod is not a Pod of the migration revision: %+v", pod.ObjectMeta)
	}
	// Policies that reject Pods without an owner admit the Pods of a StatefulSet.
	if ref := metav1.GetControllerOf(pod); ref == nil || ref.Kind != "StatefulSet" || ref.Name != old.Name || ref.UID != old.UID || ref.BlockOwnerDeletion != nil {
		t.Fatalf("the checked Pod is not controlled by the StatefulSet: %+v", pod.OwnerReferences)
	}

	// Once admission allows it, the attempt is recorded and its PVCs protected.
	reject = false
	applied := desired.DeepCopy()
	if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, state := lookupProgress(t, c, owner, old); state.Attempt == nil || state.Attempt.ID != oldToken(applied) {
		t.Fatalf("the admitted attempt was not recorded: %+v", state.Attempt)
	}
	if got := protectedClaims(t, c); !slices.Equal(got, []string{"data-doris-be-0", "data-doris-be-1"}) {
		t.Fatalf("protected claims: %v", got)
	}

	// A published attempt is not checked again.
	applyMigrationTemplate(t, c, old, applied, "target")
	before := len(*checked)
	if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(*checked) != before {
		t.Fatal("checked the admission of a published attempt again")
	}
}

// A rejected VerifyOnly migration has no repair init, so the message does not
// suggest VerifyOnly.
func TestMigrationAdmissionRejectsVerifyOnly(t *testing.T) {
	ctx := context.Background()
	owner, old, desired, base, _ := migrationFixture(t, 1)
	c, _ := admissionClient(base, func(pod *corev1.Pod) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.GenerateName+"q2w3e",
			errors.New(`violates PodSecurity "restricted:latest": seccompProfile (pod or container "be" must set securityContext.seccompProfile.type)`))
	})
	err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, direction(0, 10001))
	if reason, _ := classification(t, err); reason != condition.ReasonVolumePermissionMigrationBlocked {
		t.Fatalf("reason %s: %v", reason, err)
	}
	if strings.Contains(err.Error(), "Auto adds") {
		t.Fatalf("suggested VerifyOnly for a VerifyOnly migration: %v", err)
	}
	assertNoMigrationState(t, c, old)
}

func TestMigrationAdmissionQuotaAndRetries(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		err      error
		admitted bool
	}{
		// Dry-run counts one more Pod. A rolling update releases the old
		// Pod's quota before it creates the replacement.
		{"quota", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "doris-migration-check-abcde",
			errors.New("exceeded quota: pods, requested: pods=1, used: pods=2, limited: pods=2")), true},
		{"timeout", apierrors.NewTimeoutError("request did not complete within the allowed duration", 0), false},
		{"canceled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, old, desired, base, _ := migrationFixture(t, 1)
			c, _ := admissionClient(base, func(*corev1.Pod) error { return tc.err })
			err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil)
			if tc.admitted {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if _, classified := condition.From(err); err == nil || classified {
				t.Fatalf("a failure that a retry can resolve blocks the migration: %v", err)
			}
			assertNoMigrationState(t, c, old)
		})
	}
}

// A mutating policy could run the repair without its capabilities or the
// check as another user. The migration then keeps the current template.
func TestMigrationAdmissionDetectsChangedInits(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		container string
		mutate    func(*corev1.SecurityContext)
	}{
		{permissionRepairName, func(sc *corev1.SecurityContext) { sc.RunAsUser = ptr.To(int64(1000)) }},
		{permissionRepairName, func(sc *corev1.SecurityContext) { sc.Capabilities.Add = []corev1.Capability{"CHOWN"} }},
		{permissionCheckName, func(sc *corev1.SecurityContext) { sc.RunAsGroup = ptr.To(int64(0)) }},
	} {
		t.Run(tc.container, func(t *testing.T) {
			owner, old, desired, base, _ := migrationFixture(t, 1)
			c, _ := admissionClient(base, func(pod *corev1.Pod) error {
				for i := range pod.Spec.InitContainers {
					if pod.Spec.InitContainers[i].Name == tc.container {
						tc.mutate(pod.Spec.InitContainers[i].SecurityContext)
					}
				}
				return nil
			})
			err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil)
			if reason, _ := classification(t, err); reason != condition.ReasonVolumePermissionMigrationBlocked ||
				!strings.Contains(err.Error(), fmt.Sprintf("admission changed the security context of the init container %s", tc.container)) {
				t.Fatalf("reason %s: %v", reason, err)
			}
			assertNoMigrationState(t, c, old)
		})
	}
}

// A recorded attempt whose revision was never published, for example because
// the helper check stopped the rollout, is checked before its first rollout.
func TestMigrationAdmissionChecksAnUnpublishedAttempt(t *testing.T) {
	ctx := context.Background()
	owner, old, desired, base, _ := migrationFixture(t, 1)
	if err := PrepareBackend(ctx, base, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	_, recorded := lookupProgress(t, base, owner, old)
	c, checked := admissionClient(base, func(pod *corev1.Pod) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.GenerateName+"zz9yy", errors.New(restrictedRejection))
	})
	err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil)
	if reason, _ := classification(t, err); reason != condition.ReasonVolumePermissionMigrationBlocked || len(*checked) != 1 {
		t.Fatalf("reason %s, %d checks: %v", reason, len(*checked), err)
	}
	if _, state := lookupProgress(t, c, owner, old); state.Attempt == nil || state.Attempt.ID != recorded.Attempt.ID {
		t.Fatalf("the rejected rollout changed the recorded attempt: %+v", state.Attempt)
	}
}

func TestMigrationCheckPodUsesTheFirstOrdinal(t *testing.T) {
	owner, _, c := fixture(t, 10001)
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-be", Namespace: "test"}, Spec: appsv1.StatefulSetSpec{
		Ordinals: &appsv1.StatefulSetOrdinals{Start: 3},
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "log"}}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "be"}},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}}},
	}}
	pod := admissionCheckPod(c, owner, nil, st, migrationCheckName)
	claims := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		claims[v.Name] = v.PersistentVolumeClaim.ClaimName
	}
	if claims["data"] != "data-doris-be-3" || claims["log"] != "log-doris-be-3" || len(claims) != 2 {
		t.Fatalf("claims: %v", claims)
	}
	if pod.GenerateName != migrationCheckName+"-" || pod.Labels["app"] != "be" ||
		st.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data" {
		t.Fatalf("pod %+v, template volumes %+v", pod.ObjectMeta, st.Spec.Template.Spec.Volumes)
	}
	// Before the StatefulSet exists, the cluster controls the Pod.
	if ref := metav1.GetControllerOf(pod); ref == nil || ref.Kind != "DorisCluster" || ref.APIVersion != "doris.selectdb.com/v1" ||
		ref.Name != owner.Name || ref.UID != owner.UID || ref.BlockOwnerDeletion != nil {
		t.Fatalf("owner references: %+v", pod.OwnerReferences)
	}
}

// A non-root component with Workload Group also runs the privileged helper.
// If admission rejects it, the migration is not recorded either.
func TestMigrationAdmissionIncludesTheHelper(t *testing.T) {
	ctx := context.Background()
	owner, old, desired, base, _ := migrationFixture(t, 1)
	c, checked := admissionClient(base, func(pod *corev1.Pod) error {
		if slices.ContainsFunc(pod.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == helperName }) {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.GenerateName+"h3lp3",
				errors.New(`violates PodSecurity "baseline:latest": hostPath volumes (volume "doris-host-cgroup"), privileged (container "doris-cgroup-helper" must not set securityContext.privileged=true)`))
		}
		return nil
	})
	err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{WorkloadGroup: true}, nil)
	if reason, _ := classification(t, err); reason != condition.ReasonVolumePermissionMigrationBlocked ||
		!strings.Contains(err.Error(), `container "doris-cgroup-helper"`) || len(*checked) != 1 {
		t.Fatalf("reason %s, %d checks: %v", reason, len(*checked), err)
	}
	assertNoMigrationState(t, c, old)
	// Without Workload Group, the same template passes.
	if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPriorityClassAdmission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		message  string
		blocked  bool
	}{
		{"missing", true, "no PriorityClass with name missing was found", true},
		{"replacement over quota", true, "exceeded quota: cpu", false},
		{"new over quota", false, "exceeded quota: cpu", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var old, st appsv1.StatefulSet
			st.Namespace = "test"
			st.Name = "fe"
			st.Spec.Template.Spec.PriorityClassName = "missing"
			if tc.existing {
				old.UID = "old"
			}
			seen := false
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				pod := obj.(*corev1.Pod)
				seen = true
				if !dryRunCreate(opts) || pod.Spec.PriorityClassName != "missing" {
					t.Fatal("expected dry-run with the target class")
				}
				return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.GenerateName+"abcde", errors.New(tc.message))
			}}).Build()
			err := AdmitPriorityClass(context.Background(), c, &st, &old, &st)
			if !seen || (err != nil) != tc.blocked {
				t.Fatalf("seen=%v error=%v", seen, err)
			}
			if tc.blocked {
				if classified, ok := condition.From(err); !ok || classified.Waiting || strings.Contains(err.Error(), "abcde") {
					t.Fatalf("unexpected priority rejection: %v", err)
				}
			}
		})
	}
}
