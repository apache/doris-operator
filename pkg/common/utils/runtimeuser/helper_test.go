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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestHelperTemplateMatrix(t *testing.T) {
	ctx := context.Background()
	for _, component := range []string{"be", "cn", "compute"} {
		t.Run(component, func(t *testing.T) {
			for _, uid := range []int64{0, 10001} {
				for _, mode := range []string{"", resource.SystemInitOperator, resource.SystemInitNodePrepared} {
					for _, skip := range []bool{false, true} {
						for _, workloadGroup := range []bool{false, true} {
							for _, migration := range []string{"", migrationAuto, migrationVerifyOnly} {
								name := fmt.Sprintf("uid=%d,mode=%s,skip=%v,workloadGroup=%v,migration=%s", uid, mode, skip, workloadGroup, migration)
								t.Run(name, func(t *testing.T) {
									owner, st, c := fixture(t, uid)
									pod := &st.Spec.Template.Spec
									main := &pod.Containers[0]
									main.Name = component
									pod.InitContainers = append(pod.InitContainers, corev1.Container{Name: "custom-init"})
									policy := BackendPolicy{SkipDefaultSystemInit: skip, WorkloadGroup: workloadGroup}
									if mode != "" {
										policy.SystemInitMode = &mode
									}
									var request *dorisv1.VolumePermissionMigration
									if migration != "" {
										request = &dorisv1.VolumePermissionMigration{Mode: &migration}
									}
									err := PrepareBackend(ctx, c, owner, st, policy, request)
									if skip && mode != "" {
										if err == nil {
											t.Fatal("accepted conflicting startup settings")
										}
										return
									}
									if err != nil {
										t.Fatal(err)
									}
									if err := AttachHelper(st, policy.WorkloadGroup); err != nil {
										t.Fatal(err)
									}
									// The resolved identity, not a separate switch, selects
									// the Workload Group mechanism.
									wantHelper := uid != 0 && workloadGroup
									wantDefaultInit := !skip && (mode == resource.SystemInitOperator || (mode == "" && uid == 0))
									if hasInit(st, helperName) != wantHelper || hasInit(st, "default-init") != wantDefaultInit || !hasInit(st, "custom-init") {
										t.Fatal("workload-group helper changed the node init or custom init policy")
									}
									if ptr.Deref(main.SecurityContext.Privileged, false) != (uid == 0 && workloadGroup) {
										t.Fatal("wrong main container privilege")
									}
									if got := slices.ContainsFunc(main.Env, func(e corev1.EnvVar) bool { return e.Name == "SKIP_CHECK_ULIMIT" && e.Value == "true" }); got != skip {
										t.Fatal("unexpected change to legacy BE startup check")
									}
									if wantHelper {
										if ptr.Deref(findHelper(pod).RestartPolicy, "") != corev1.ContainerRestartPolicyAlways ||
											!ptr.Deref(pod.ShareProcessNamespace, false) ||
											pod.NodeSelector[corev1.LabelOSStable] != string(corev1.Linux) {
											t.Fatal("missing native sidecar or Linux process namespace")
										}
									}
								})
							}
						}
					}
				}
			}
		})
	}
}

func TestHelperDisableAndAdoptMixedRoot(t *testing.T) {
	ctx := context.Background()
	owner, prepared, c := fixture(t, 10001)
	desired := prepared.DeepCopy()
	userSelector := map[string]string{"pool": "data"}
	prepared.Spec.Template.Spec.NodeSelector = userSelector
	if err := PrepareBackend(ctx, c, owner, prepared, BackendPolicy{WorkloadGroup: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := AttachHelper(prepared, true); err != nil {
		t.Fatal(err)
	}
	if _, changed := userSelector[corev1.LabelOSStable]; changed {
		t.Fatal("attaching the helper mutated the CR's node selector")
	}
	if err := c.Create(ctx, prepared); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(ctx, c, owner, desired, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := AttachHelper(desired, false); err != nil {
		t.Fatal(err)
	}
	if err := k8s.ApplyStatefulSet(ctx, c, desired, func(n, o *appsv1.StatefulSet) bool {
		return resource.StatefulSetDeepEqual(n, o, false)
	}); err != nil {
		t.Fatal(err)
	}
	var applied appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), &applied); err != nil {
		t.Fatal(err)
	}
	pod := &applied.Spec.Template.Spec
	if hasInit(&applied, helperName) || hasInit(&applied, configName) ||
		ptr.Deref(pod.ShareProcessNamespace, false) || pod.NodeSelector[corev1.LabelOSStable] != "" ||
		slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return strings.HasPrefix(v.Name, "doris-") }) ||
		!slices.Equal(pod.Containers[0].Command, desired.Spec.Template.Spec.Containers[0].Command) {
		t.Fatal("helper teardown left helper fields on the StatefulSet")
	}

	// Another component with no readable legacy registry image should
	// retain its root WG StatefulSet without an image probe.
	root := desired.DeepCopy()
	root.Name = "old-root-compute"
	root.Spec.Template.Spec.Containers[0].Name = "compute"
	root.Spec.Template.Spec.Containers[0].Image = "private.example/doris:unavailable"
	root.Spec.Template.Spec.Containers[0].SecurityContext = nil
	root.Spec.Template.Spec.SecurityContext = nil
	root.Spec.Template.Annotations = nil
	setEnv(&root.Spec.Template.Spec.Containers[0], resource.ENABLE_WORKLOAD_GROUP, "true")
	old := root.DeepCopy()
	enableLegacyWorkloadGroup(&old.Spec.Template.Spec.Containers[0])
	if err := c.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := PrepareBackend(ctx, c, owner, root, BackendPolicy{WorkloadGroup: true}, nil); err != nil {
		t.Fatalf("legacy root adoption depended on an image probe: %v", err)
	}
	if err := AttachHelper(root, true); err != nil {
		t.Fatal(err)
	}
	if hasInit(root, helperName) || !ptr.Deref(root.Spec.Template.Spec.Containers[0].SecurityContext.Privileged, false) {
		t.Fatal("legacy root WG did not survive the helper on another component")
	}
}

func TestHelperChecksDryRunAdmission(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, want string
		existing   bool
		mutate     func(*corev1.Pod) error
	}{
		{name: "accepted", mutate: func(*corev1.Pod) error { return nil }},
		{name: "feature gate disabled", want: "HelperPlatformUnsupported", mutate: func(pod *corev1.Pod) error {
			findHelper(&pod.Spec).RestartPolicy = nil
			return nil
		}},
		{name: "restricted policy", want: "HelperAdmissionBlocked", mutate: func(*corev1.Pod) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "doris-check", fmt.Errorf("violates PodSecurity"))
		}},
		{name: "admission mutates shared PID namespace", want: "admission changed", mutate: func(pod *corev1.Pod) error {
			pod.Spec.ShareProcessNamespace = ptr.To(false)
			return nil
		}},
		{name: "admission changes main identity", want: "admission changed the Doris identity", mutate: func(pod *corev1.Pod) error {
			pod.Spec.Containers[0].SecurityContext.RunAsGroup = ptr.To(int64(20000))
			return nil
		}},
		{name: "full quota with an old Pod to replace", existing: true, mutate: func(*corev1.Pod) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "doris-check", fmt.Errorf("exceeded quota: test"))
		}},
		{name: "full quota on new deployment", want: "exceeded quota", mutate: func(*corev1.Pod) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "doris-check", fmt.Errorf("exceeded quota: test"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner, st, _ := fixture(t, 10001)
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = appsv1.AddToScheme(scheme)
			var checked bool
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if test.existing {
				old := st.DeepCopy()
				old.UID = "old"
				builder.WithObjects(old)
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				var args client.CreateOptions
				args.ApplyOptions(opts)
				if !slices.Contains(args.DryRun, metav1.DryRunAll) {
					t.Fatal("helper admission created a live Pod")
				}
				pod := obj.(*corev1.Pod)
				if pod.Name != helperCheckPodName(st.Name) || pod.GenerateName != "" {
					t.Fatalf("unexpected dry-run Pod identity: name=%q generateName=%q", pod.Name, pod.GenerateName)
				}
				checked = true
				return test.mutate(pod)
			}}).Build()
			if err := AttachHelper(st, true); err != nil {
				t.Fatal(err)
			}
			recorder := record.NewFakeRecorder(2)
			err := AdmitHelper(ctx, c, recorder, owner, st)
			if !checked || test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("checked=%v, want %q, got %v", checked, test.want, err)
			}
			want := "Normal WorkloadGroupHelperAttached "
			if test.want != "" {
				want = "Warning WorkloadGroupHelperBlocked "
			}
			if len(recorder.Events) != 1 || !strings.HasPrefix(<-recorder.Events, want) {
				t.Fatalf("want one %q event", want)
			}
		})
	}
}

func TestHelperAdmissionSkipsUnchangedHelper(t *testing.T) {
	ctx := context.Background()
	owner, st, _ := fixture(t, 10001)
	if err := AttachHelper(st, true); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(st.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("checked admission again for a helper that is already rolled out")
			return nil
		}}).Build()
	recorder := record.NewFakeRecorder(1)
	if err := AdmitHelper(ctx, c, recorder, owner, st); err != nil || len(recorder.Events) != 0 {
		t.Fatalf("rolled-out helper was reported again: %v, %d events", err, len(recorder.Events))
	}
}

func TestHelperCheckPodName(t *testing.T) {
	longName := strings.Join([]string{
		strings.Repeat("a", 63),
		strings.Repeat("b", 63),
		strings.Repeat("c", 63),
		strings.Repeat("d", 61),
	}, "-")
	names := []string{
		"doris-be",
		"doris-cn",
		"ddc-cg1",
		"ddc-cg2",
		"cluster.with.dots-be",
		"",
		longName,
	}
	seen := make(map[string]string, len(names))
	for _, stName := range names {
		got := helperCheckPodName(stName)
		if !strings.HasPrefix(got, helperCheckPrefix) {
			t.Fatalf("helperCheckPodName(%q) = %q, missing prefix %q", stName, got, helperCheckPrefix)
		}
		if len(got) > 31 {
			t.Fatalf("helperCheckPodName(%q) = %q (len %d), want <= 31", stName, got, len(got))
		}
		if errs := validation.IsDNS1123Label(got); len(errs) != 0 {
			t.Fatalf("helperCheckPodName(%q) = %q is not a valid DNS-1123 label: %v", stName, got, errs)
		}
		suffix := strings.TrimPrefix(got, helperCheckPrefix)
		if suffix == "" {
			t.Fatalf("helperCheckPodName(%q) = %q has empty hash suffix", stName, got)
		}
		for _, ch := range suffix {
			if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
				t.Fatalf("helperCheckPodName(%q) suffix %q contains non-lowercase-alphanumeric rune %q", stName, suffix, ch)
			}
		}
		if again := helperCheckPodName(stName); again != got {
			t.Fatalf("helperCheckPodName(%q) not stable: %q vs %q", stName, got, again)
		}
		if prev, collision := seen[got]; collision {
			t.Fatalf("helperCheckPodName collision between %q and %q: %q", prev, stName, got)
		}
		seen[got] = stName
	}
}

func TestHelperAdmissionRejectionDeduplicatesEvents(t *testing.T) {
	ctx := context.Background()
	owner, st, _ := fixture(t, 10001)
	if err := AttachHelper(st, true); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	blocked := true
	var calls int
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			var args client.CreateOptions
			args.ApplyOptions(opts)
			if !slices.Contains(args.DryRun, metav1.DryRunAll) {
				t.Fatal("helper admission created a live Pod")
			}
			calls++
			pod := obj.(*corev1.Pod)
			name := pod.Name
			if name == "" {
				name = fmt.Sprintf("%srnd%d", pod.GenerateName, calls)
			}
			if blocked {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name, fmt.Errorf(`violates PodSecurity "restricted:latest"`))
			}
			return nil
		},
	}).Build()

	fakeRecorder := record.NewFakeRecorder(10)
	recorder := k8s.NewDedupRecorder(fakeRecorder)

	var firstErr string
	for i := 0; i < 5; i++ {
		err := AdmitHelper(ctx, c, recorder, owner, st)
		if err == nil {
			t.Fatal("expected admission rejection")
		}
		if i == 0 {
			firstErr = err.Error()
		} else if err.Error() != firstErr {
			t.Fatalf("reconcile %d error %q != first error %q", i, err.Error(), firstErr)
		}
	}
	if len(fakeRecorder.Events) != 1 {
		t.Fatalf("expected 1 deduplicated warning event across 5 reconciles, got %d", len(fakeRecorder.Events))
	}
	event := <-fakeRecorder.Events
	wantEvent := "Warning WorkloadGroupHelperBlocked " + firstErr
	if event != wantEvent {
		t.Fatalf("got event %q, want %q", event, wantEvent)
	}

	// Once the cluster admission policy is relaxed, the attached event is still emitted immediately.
	blocked = false
	if err := AdmitHelper(ctx, c, recorder, owner, st); err != nil {
		t.Fatalf("unexpected error once admission passes: %v", err)
	}
	if len(fakeRecorder.Events) != 1 {
		t.Fatalf("expected 1 attached event after recovery, got %d", len(fakeRecorder.Events))
	}
	if got := <-fakeRecorder.Events; !strings.HasPrefix(got, "Normal WorkloadGroupHelperAttached ") {
		t.Fatalf("expected WorkloadGroupHelperAttached event, got %q", got)
	}
}

func TestHelperAdmissionAlreadyExistsFallback(t *testing.T) {
	ctx := context.Background()

	newCollidingPod := func(st *appsv1.StatefulSet) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: st.Namespace,
				Name:      helperCheckPodName(st.Name),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "occupant", Image: "busybox"}},
			},
		}
	}

	// controller-runtime's fake client short-circuits DryRunAll before checking
	// existing objects, whereas a real API server returns 409 AlreadyExists on
	// dry-run Create when a Pod with the same name already exists.
	checkDryRunCollision := func(ctx context.Context, ww client.WithWatch, pod *corev1.Pod, opts []client.CreateOption) error {
		var args client.CreateOptions
		args.ApplyOptions(opts)
		if !slices.Contains(args.DryRun, metav1.DryRunAll) {
			t.Fatal("helper admission created a live Pod")
		}
		if pod.Name != "" {
			if err := ww.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}); err == nil {
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, pod.Name)
			}
		}
		return nil
	}

	t.Run("fallback succeeds when admission passes", func(t *testing.T) {
		owner, st, _ := fixture(t, 10001)
		if err := AttachHelper(st, true); err != nil {
			t.Fatal(err)
		}
		fixedName := helperCheckPodName(st.Name)
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		var attempts []metav1.ObjectMeta
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newCollidingPod(st)).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, ww client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				pod := obj.(*corev1.Pod)
				attempts = append(attempts, *pod.ObjectMeta.DeepCopy())
				if err := checkDryRunCollision(ctx, ww, pod, opts); err != nil {
					return err
				}
				return ww.Create(ctx, obj, opts...)
			},
		}).Build()

		recorder := record.NewFakeRecorder(2)
		if err := AdmitHelper(ctx, c, recorder, owner, st); err != nil {
			t.Fatalf("expected 409 fallback to succeed, got %v", err)
		}
		if len(attempts) != 2 {
			t.Fatalf("expected 2 dry-run Create attempts, got %d", len(attempts))
		}
		if attempts[0].Name != fixedName || attempts[0].GenerateName != "" {
			t.Fatalf("first attempt should use fixed Name %q, got name=%q generateName=%q", fixedName, attempts[0].Name, attempts[0].GenerateName)
		}
		if attempts[1].Name != "" || attempts[1].GenerateName != helperCheckPrefix {
			t.Fatalf("second attempt should use GenerateName %q with empty Name, got name=%q generateName=%q", helperCheckPrefix, attempts[1].Name, attempts[1].GenerateName)
		}
		if len(recorder.Events) != 1 || !strings.HasPrefix(<-recorder.Events, "Normal WorkloadGroupHelperAttached ") {
			t.Fatal("expected one WorkloadGroupHelperAttached event")
		}
	})

	t.Run("fallback inspects admitted retryPod spec", func(t *testing.T) {
		owner, st, _ := fixture(t, 10001)
		if err := AttachHelper(st, true); err != nil {
			t.Fatal(err)
		}
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		var calls int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newCollidingPod(st)).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, ww client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				calls++
				pod := obj.(*corev1.Pod)
				if err := checkDryRunCollision(ctx, ww, pod, opts); err != nil {
					return err
				}
				pod.Spec.ShareProcessNamespace = ptr.To(false)
				return nil
			},
		}).Build()

		recorder := record.NewFakeRecorder(2)
		err := AdmitHelper(ctx, c, recorder, owner, st)
		if calls != 2 {
			t.Fatalf("expected 2 dry-run Create attempts, got %d", calls)
		}
		if err == nil || !strings.Contains(err.Error(), "admission changed") {
			t.Fatalf("expected post-admission spec mutation on retryPod to be caught, got %v", err)
		}
	})

	t.Run("fallback normalizes generated pod name and deduplicates across reconciles", func(t *testing.T) {
		owner, st, _ := fixture(t, 10001)
		if err := AttachHelper(st, true); err != nil {
			t.Fatal(err)
		}
		fixedName := helperCheckPodName(st.Name)
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		suffixes := []string{"xjcw9", "56l9f", "9k2m7"}
		var retryIdx int
		var calls int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newCollidingPod(st)).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, ww client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				calls++
				pod := obj.(*corev1.Pod)
				if err := checkDryRunCollision(ctx, ww, pod, opts); err != nil {
					return err
				}
				generated := pod.GenerateName + suffixes[retryIdx%len(suffixes)]
				retryIdx++
				return apierrors.NewForbidden(
					schema.GroupResource{Resource: "pods"},
					generated,
					fmt.Errorf(`webhook rejected pod %s/%s: violates PodSecurity "baseline:latest"`, pod.Namespace, generated),
				)
			},
		}).Build()

		fakeRecorder := record.NewFakeRecorder(10)
		recorder := k8s.NewDedupRecorder(fakeRecorder)
		wantDirectErr := fmt.Sprintf(
			"HelperAdmissionBlocked for %s: %v",
			st.Name,
			apierrors.NewForbidden(
				schema.GroupResource{Resource: "pods"},
				fixedName,
				fmt.Errorf(`webhook rejected pod %s/%s: violates PodSecurity "baseline:latest"`, st.Namespace, fixedName),
			),
		)

		for i, suffix := range suffixes {
			err := AdmitHelper(ctx, c, recorder, owner, st)
			if err == nil {
				t.Fatalf("reconcile %d: expected admission failure", i)
			}
			if !apierrors.IsForbidden(err) {
				t.Fatalf("reconcile %d: expected wrapped error to preserve IsForbidden, got %v", i, err)
			}
			if strings.Contains(err.Error(), suffix) {
				t.Fatalf("reconcile %d: random suffix %q leaked into error %q", i, suffix, err.Error())
			}
			if err.Error() != wantDirectErr {
				t.Fatalf("reconcile %d: got %q, want %q", i, err.Error(), wantDirectErr)
			}
		}
		if calls != len(suffixes)*2 {
			t.Fatalf("expected %d dry-run Create calls, got %d", len(suffixes)*2, calls)
		}
		if len(fakeRecorder.Events) != 1 {
			t.Fatalf("expected 1 deduplicated warning event across %d reconciles, got %d", len(suffixes), len(fakeRecorder.Events))
		}
		if got := <-fakeRecorder.Events; got != "Warning WorkloadGroupHelperBlocked "+wantDirectErr {
			t.Fatalf("unexpected warning event: %q", got)
		}
	})

	t.Run("fallback preserves rolling-update quota bypass", func(t *testing.T) {
		owner, st, _ := fixture(t, 10001)
		old := st.DeepCopy()
		old.UID = "old"
		if err := AttachHelper(st, true); err != nil {
			t.Fatal(err)
		}
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		var calls int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(old, newCollidingPod(st)).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, ww client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				calls++
				pod := obj.(*corev1.Pod)
				if err := checkDryRunCollision(ctx, ww, pod, opts); err != nil {
					return err
				}
				return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, helperCheckPrefix+"xjcw9", fmt.Errorf("exceeded quota: pods"))
			},
		}).Build()

		recorder := record.NewFakeRecorder(2)
		if err := AdmitHelper(ctx, c, recorder, owner, st); err != nil {
			t.Fatalf("expected rolling-update quota error on fallback to pass, got %v", err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 dry-run Create attempts, got %d", calls)
		}
		if len(recorder.Events) != 1 || !strings.HasPrefix(<-recorder.Events, "Normal WorkloadGroupHelperAttached ") {
			t.Fatal("expected WorkloadGroupHelperAttached event")
		}
	})
}

func TestHelperInvalidTemplateIsUnchanged(t *testing.T) {
	_, st, _ := fixture(t, 10001)
	st.Spec.Template.Spec.Containers[0].SecurityContext.RunAsGroup = nil
	st.Spec.Template.Spec.NodeSelector = map[string]string{"pool": "data"}
	before := st.DeepCopy()
	if err := AttachHelper(st, true); err == nil || !strings.Contains(err.Error(), "HelperConfigInvalid") {
		t.Fatalf("want a configuration error, got %v", err)
	}
	if !reflect.DeepEqual(st, before) {
		t.Fatal("invalid template was mutated before configuration validation")
	}
}

func shellFixture(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func shellCommandForTest(t *testing.T, script string, args ...string) *exec.Cmd {
	t.Helper()
	return exec.Command("bash", append([]string{"-ec", script, "runtime-helper-test"}, args...)...)
}

func TestHelperQuotaAndProcessGeneration(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "pod")
	leaf := filepath.Join(parent, "scope")
	shellFixture(t, filepath.Join(parent, "cpu.max"), "150000 100000\n")
	shellFixture(t, filepath.Join(leaf, "cpu.max"), "max 100000\n")
	shellFixture(t, filepath.Join(dir, "123", "stat"), "123 (some ) name) S "+strings.Repeat("0 ", 18)+"789 0\n")
	functions, ok := strings.CutSuffix(helperScript, "\nrun_helper\n")
	if !ok {
		t.Fatal("cannot isolate helper script functions")
	}
	for _, test := range []struct{ affinity, quota, want string }{
		{"0-3", "max 100000", "2"}, {"6", "max 100000", "1"}, {"0-7", "50000 100000", "1"}, {"0-7", "200000 100000", "2"},
	} {
		shellFixture(t, filepath.Join(leaf, "cpu.max"), test.quota+"\n")
		cmd := shellCommandForTest(t, helperCommon+"\n"+functions+"\n"+`
[[ "$(process_start_time "$1" 123)" == 789 ]]
container_cpu_cores "$2" "$1/pod/scope" "$1"
`, dir, test.affinity)
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != test.want {
			t.Fatalf("%s and %s: %s (%v)", test.affinity, test.quota, out, err)
		}
	}
}

func TestHelperMainRestartRecomputesDefaultAndKeepsLastExplicitValue(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  []string
	}{
		{"restart uses the new quota", "num_cores = 5\nnum_cores = 0\n", []string{"2", "4"}},
		{"last explicit value wins", "num_cores = 2\nnum_cores = 7\n", []string{"7", "7"}},
		{"explicit environment override", "num_cores = ${BE_CPU_LIMIT}\n", []string{"27", "27"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			control := t.TempDir()
			config := t.TempDir()
			shellFixture(t, filepath.Join(control, "request", "process"), "")
			shellFixture(t, filepath.Join(config, ".doris-helper-be.conf"), test.input)
			wrapper := strings.ReplaceAll(startScript, "/doris-helper/", control+"/")
			script := helperCommon + "\n" + `
process_start_time() { printf '456\n'; }
mountpoint() { return 0; }
sleep() {
 read -r token < "$TEST_CONTROL/request/process"
 printf '%s %s\n' "$token" "$TEST_CORES" > "$TEST_CONTROL/ready"
}
` + wrapper
			for i, cores := range []string{"2", "4"} {
				shellFixture(t, filepath.Join(control, "ready"), "123:321 99\n")
				cmd := shellCommandForTest(t, script, "bash", "-ec", `
[[ -z "${BE_CPU_LIMIT+x}" ]]
sed -n 's/^num_cores = //p' "$CONFIGMAP_MOUNT_PATH/be.conf"
`)
				cmd.Env = append(os.Environ(), "CONFIGMAP_MOUNT_PATH="+config, "BE_CPU_LIMIT=27", "TEST_CONTROL="+control, "TEST_CORES="+cores)
				if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != test.want[i] {
					t.Fatalf("run %d: want %q, got %s (%v)", i, test.want[i], out, err)
				}
			}
		})
	}
}

func TestHelperRestartReusesRequestAndPreservesDomainLimits(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(root, "control")
	host := filepath.Join(root, "cgroup")
	uid := "8a0076c1-6d21-4f18-af52-62a56fb5ddb3"
	podSlice := "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + strings.ReplaceAll(uid, "-", "_") + ".slice"
	helperScope := podSlice + "/cri-containerd-" + strings.Repeat("a", 64) + ".scope"
	mainScope := podSlice + "/cri-containerd-" + strings.Repeat("b", 64) + ".scope"
	request := filepath.Join(control, "request", "process")
	shellFixture(t, request, "123:456\n")
	shellFixture(t, filepath.Join(host, "cgroup.controllers"), "cpu memory\n")
	shellFixture(t, filepath.Join(host, podSlice, "cpu.max"), "150000 100000\n")
	for k, v := range map[string]string{
		"cgroup.controllers": "cpu memory", "cgroup.type": "domain threaded",
		"cgroup.procs": "123", "cgroup.threads": "123", "cgroup.subtree_control": "cpu",
		"cpu.max": "max 100000", "memory.max": "8589934592", "doris/cgroup.type": "threaded",
	} {
		shellFixture(t, filepath.Join(host, mainScope, k), v+"\n")
	}
	script := strings.ReplaceAll(strings.ReplaceAll(helperScript, "readonly control=/doris-helper host=/host-cgroup",
		`readonly control="$TEST_CONTROL" host="$TEST_HOST"`), `"/proc/$pid/root/doris-helper/request"`, `"$TEST_CONTROL/request"`)
	script = strings.TrimSuffix(script, "\nrun_helper\n")
	stubs := `
process_start_time() {
 if [[ "$2" == 123 ]]; then printf '456\n'; else printf '999\n'; fi
}
process_cgroup() {
 if [[ "$1" == 123 ]]; then printf '%s\n' "$TEST_MAIN_SCOPE"; else printf '%s\n' "$TEST_HELPER_SCOPE"; fi
}
awk() {
 case "$1" in
  *Uid*|*Gid*) printf '10001\n' ;;
  *Cpus_allowed_list*) printf '0-3\n' ;;
  *) command awk "$@" ;;
 esac
}
stat() {
 case "$2" in
  '%u %a') printf '0 %s\n' "$TEST_LIMIT_MODE" ;;
  '%d:%i') printf '1:1\n' ;;
 esac
}
mountpoint() { return 1; }
mount() { printf '%s %s\n' "$2" "$3"; }
mv() { command mv -f "$2" "$3"; }
chown() { :; }
sleep() { cat "$TEST_CONTROL/ready"; exit 0; }
run_helper
`
	for _, test := range []struct{ scope, mode, failure string }{
		{helperScope, "644", ""},
		{helperScope, "644", ""},
		{strings.ReplaceAll(helperScope, "cri-containerd-", "crio-"), "644", "expected a containerd systemd scope"},
		{helperScope, "666", "CPU or memory limit files are missing, writable"},
	} {
		cmd := shellCommandForTest(t, helperCommon+"\n"+script+"\n"+stubs)
		cmd.Env = append(os.Environ(), "POD_UID="+uid, "TARGET_UID=10001", "TARGET_GID=10001", "TEST_CONTROL="+control,
			"TEST_HOST="+host, "TEST_MAIN_SCOPE="+mainScope, "TEST_HELPER_SCOPE="+test.scope, "TEST_LIMIT_MODE="+test.mode)
		out, err := cmd.CombinedOutput()
		if test.failure != "" {
			if err == nil || !strings.Contains(string(out), "HelperPlatformUnsupported") || !strings.Contains(string(out), test.failure) {
				t.Fatalf("unsupported platform was not diagnosed: %s (%v)", out, err)
			}
			continue
		}
		if err != nil || !strings.Contains(string(out), host+mainScope+" "+control+"/cgroup/query") ||
			!strings.Contains(string(out), "123:456 2") {
			t.Fatalf("helper did not delegate the memory domain with an inherited quota: %s (%v)", out, err)
		}
		for path, want := range map[string]string{request: "123:456\n",
			filepath.Join(host, mainScope, "cpu.max"):    "max 100000\n",
			filepath.Join(host, mainScope, "memory.max"): "8589934592\n"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Fatalf("%s changed on restart: %q (%v)", path, got, err)
			}
		}
	}
}

func TestHelperMainReportsMissingMountPropagation(t *testing.T) {
	control := t.TempDir()
	config := t.TempDir()
	shellFixture(t, filepath.Join(control, "request", "process"), "")
	shellFixture(t, filepath.Join(config, ".doris-helper-be.conf"), "num_cores = 1\n")
	wrapper := strings.ReplaceAll(startScript, "/doris-helper/", control+"/")
	cmd := shellCommandForTest(t, helperCommon+"\n"+`
process_start_time() { printf '456\n'; }
mountpoint() { return 1; }
sleep() {
 read -r token < "$TEST_CONTROL/request/process"
 printf '%s 4\n' "$token" > "$TEST_CONTROL/ready"
}
`+wrapper, "true")
	cmd.Env = append(os.Environ(), "CONFIGMAP_MOUNT_PATH="+config, "TEST_CONTROL="+control)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "HelperHandshakeTimeout") {
		t.Fatalf("start without propagation was not diagnosed: %s (%v)", out, err)
	}
}
