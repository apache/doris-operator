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
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// legacyBackend is a BE StatefulSet that an earlier Operator created, together
// with the template that this release renders for the same component.
type legacyBackend struct {
	t     *testing.T
	owner *dv1.DorisCluster
	base  *appsv1.StatefulSet
	api   client.Client
}

// newLegacyBackend creates the live StatefulSet with the edits that make it
// differ from the rendered one.
func newLegacyBackend(t *testing.T, uid int64, workloadGroup bool, edit func(live *corev1.PodSpec)) *legacyBackend {
	owner, base, api := fixture(t, uid)
	b := &legacyBackend{t: t, owner: owner, base: base, api: api}
	if workloadGroup {
		setEnv(&base.Spec.Template.Spec.Containers[0], resource.ENABLE_WORKLOAD_GROUP, "true")
	}
	live := b.render("be:old", nil)
	if workloadGroup {
		enableLegacyWorkloadGroup(&live.Spec.Template.Spec.Containers[0])
	}
	if edit != nil {
		edit(&live.Spec.Template.Spec)
	}
	live.UID, live.Status.UpdateRevision = "live-statefulset", "old"
	if err := api.Create(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	createMountedClaim(t, api, live, "data", 0, "claim-0")
	return b
}

func (b *legacyBackend) render(image string, init *dv1.SystemInitialization) *appsv1.StatefulSet {
	st := b.base.DeepCopy()
	st.Spec.Template.Spec.Containers[0].Image = image
	b.owner.Spec.BeSpec = &dv1.BeSpec{BaseSpec: dv1.BaseSpec{Image: image, SystemInitialization: init}}
	st.Spec.Template.Spec.InitContainers = resource.NewPodTemplateSpec(b.owner, nil, dv1.Component_BE).Spec.InitContainers
	return st
}

// apply reconciles the component and returns its new template and the reasons
// of the recorded events.
func (b *legacyBackend) apply(image string, policy BackendPolicy) (*corev1.PodSpec, []string, error) {
	b.t.Helper()
	ctx := context.Background()
	recorder := record.NewFakeRecorder(10)
	policy.Recorder = recorder
	st := b.render(image, policy.SystemInitialization)
	if policy.SkipDefaultSystemInit {
		st.Spec.Template.Spec.InitContainers = slices.DeleteFunc(st.Spec.Template.Spec.InitContainers, func(c corev1.Container) bool {
			return c.Name == resource.DefaultSystemInitContainerName
		})
	}
	err := PrepareBackend(ctx, b.api, b.owner, st, policy, nil)
	if err == nil {
		err = AttachHelper(st, policy.WorkloadGroup)
	}
	close(recorder.Events)
	var reasons []string
	for event := range recorder.Events {
		reasons = append(reasons, strings.Fields(event)[1])
	}
	if err != nil {
		return nil, reasons, err
	}
	live := b.live()
	live.Spec.Template = *st.Spec.Template.DeepCopy()
	if err := b.api.Update(ctx, live); err != nil {
		b.t.Fatal(err)
	}
	return &st.Spec.Template.Spec, reasons, nil
}

func (b *legacyBackend) live() *appsv1.StatefulSet {
	b.t.Helper()
	var live appsv1.StatefulSet
	if err := b.api.Get(context.Background(), client.ObjectKeyFromObject(b.base), &live); err != nil {
		b.t.Fatal(err)
	}
	return &live
}

// Earlier Operators ran the initialization in LegacyInitImage unless the
// cluster named an image. An upgrade must not restart Pods for another
// default, and a command may use tools that only the old image has.
func TestLegacyInitImageWaitsForImageChange(t *testing.T) {
	command := &dv1.SystemInitialization{Command: []string{"apk", "add", "curl"}}
	named := &dv1.SystemInitialization{Command: command.Command, InitImage: "tools:1"}
	type step struct {
		name, image       string
		init              *dv1.SystemInitialization
		defaultInit, want string
		reminder          bool
	}
	const alpine = resource.LegacyInitImage
	for _, tc := range []struct {
		name  string
		live  *dv1.SystemInitialization
		steps []step
	}{
		{"command", command, []step{
			{"upgrade", "be:old", command, alpine, alpine, true},
			{"edit the command", "be:old", &dv1.SystemInitialization{Command: []string{"true"}}, alpine, alpine, true},
			{"change the image", "be:new", command, "be:new", "be:new", false},
			{"next reconcile", "be:new", command, "be:new", "be:new", false},
		}},
		{"image named and removed", command, []step{
			{"name an image", "be:old", named, "tools:1", "tools:1", false},
			{"remove the name", "be:old", command, "be:old", "be:old", false},
		}},
		{"default-init image named", nil, []step{
			{"upgrade", "be:old", nil, alpine, "", false},
			{"name the component image", "be:old", &dv1.SystemInitialization{InitImage: "be:old"}, "be:old", "", false},
			{"change the image", "be:new", &dv1.SystemInitialization{InitImage: "be:old"}, "be:old", "", false},
		}},
		{"empty block", &dv1.SystemInitialization{}, []step{
			{"upgrade", "be:old", &dv1.SystemInitialization{}, alpine, alpine, false},
			{"change the image", "be:new", &dv1.SystemInitialization{}, "be:new", "", false},
		}},
		{"block removed", command, []step{
			{"remove the block", "be:old", nil, alpine, "", false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLegacyBackend(t, 0, false, func(live *corev1.PodSpec) {
				live.InitContainers[0].Image = alpine
				if tc.live != nil {
					live.InitContainers = append(live.InitContainers, corev1.Container{Name: resource.SystemInitContainerName,
						Image: alpine, ImagePullPolicy: corev1.PullIfNotPresent, Command: tc.live.Command, SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}})
				}
			})
			for _, step := range tc.steps {
				pod, reasons, err := b.apply(step.image, BackendPolicy{SystemInitialization: step.init})
				if err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				image := func(name string) string {
					if c := findInit(pod, name); c != nil {
						return c.Image
					}
					return ""
				}
				if image(resource.DefaultSystemInitContainerName) != step.defaultInit || image(resource.SystemInitContainerName) != step.want {
					t.Fatalf("%s: default-init runs %q and init %q, want %q and %q", step.name,
						image(resource.DefaultSystemInitContainerName), image(resource.SystemInitContainerName), step.defaultInit, step.want)
				}
				if step.want != "" && !slices.Equal(findInit(pod, resource.SystemInitContainerName).Command, step.init.Command) {
					t.Fatalf("%s: init did not follow the command", step.name)
				}
				if slices.Contains(reasons, "InitImageChangePending") != step.reminder {
					t.Fatalf("%s: events %q, want a reminder: %t", step.name, reasons, step.reminder)
				}
			}
		})
	}
}

// Earlier Operators made the main container privileged for enableWorkloadGroup,
// which does not limit the CPU of a non-root process. The helper that does
// needs Kubernetes 1.29, so an upgrade must not add it.
func TestLegacyWorkloadGroupWaitsForImageChange(t *testing.T) {
	b := newLegacyBackend(t, 10001, true, nil)
	before := b.live().Spec.Template
	for _, replicas := range []int32{1, 2} {
		b.base.Spec.Replicas = ptr.To(replicas)
		if _, reasons, err := b.apply("be:old", BackendPolicy{WorkloadGroup: true}); err != nil || !slices.Equal(reasons, []string{"WorkloadGroupPending"}) {
			t.Fatalf("%d replicas: events %q, %v", replicas, reasons, err)
		}
		if after := b.live().Spec.Template; !equality.Semantic.DeepEqual(before, after) {
			t.Fatalf("%d replicas changed the running template: %+v", replicas, after.Spec)
		}
	}
	for _, want := range [][]string{{"DefaultInitKept"}, nil} {
		pod, reasons, err := b.apply("be:new", BackendPolicy{WorkloadGroup: true})
		if err != nil || !slices.Equal(reasons, want) {
			t.Fatalf("events %q, want %q, %v", reasons, want, err)
		}
		if findHelper(pod) == nil || ptr.Deref(pod.Containers[0].SecurityContext.Privileged, false) {
			t.Fatalf("the image change did not switch the CPU limit on: %+v", pod)
		}
	}
}

func TestLegacyWorkloadGroupSwitchedOff(t *testing.T) {
	b := newLegacyBackend(t, 10001, true, nil)
	setEnv(&b.base.Spec.Template.Spec.Containers[0], resource.ENABLE_WORKLOAD_GROUP, "false")
	for _, image := range []string{"be:old", "be:new"} {
		pod, reasons, err := b.apply(image, BackendPolicy{})
		if err != nil || slices.Contains(reasons, "WorkloadGroupPending") {
			t.Fatalf("%s: events %q, %v", image, reasons, err)
		}
		if findHelper(pod) != nil || ptr.Deref(pod.Containers[0].SecurityContext.Privileged, false) {
			t.Fatalf("%s: enableWorkloadGroup: false left privileges: %+v", image, pod)
		}
	}
}

// Earlier Operators wrote privileged: true into a compute group that enabled
// Workload Group, and left it there when the group turned it off again. In an
// integrated cluster only the user can have written it.
func TestPrivilegedNonRootContainer(t *testing.T) {
	for _, workloadGroup := range []bool{true, false} {
		for _, computeGroup := range []bool{true, false} {
			b := newLegacyBackend(t, 10001, workloadGroup, func(live *corev1.PodSpec) {
				live.Containers[0].SecurityContext.Privileged = ptr.To(true)
			})
			b.base.Spec.Template.Spec.Containers[0].SecurityContext.Privileged = ptr.To(true)
			policy := BackendPolicy{WorkloadGroup: workloadGroup, IgnorePrivileged: computeGroup}
			before := b.live().Spec.Template
			if _, _, err := b.apply("be:old", policy); err != nil || !equality.Semantic.DeepEqual(before, b.live().Spec.Template) {
				t.Fatalf("the upgrade changed the running template: %v", err)
			}
			pod, reasons, err := b.apply("be:new", policy)
			if !computeGroup {
				if classified, blocked := condition.From(err); !blocked || classified.Reason != condition.ReasonInvalidConfiguration {
					t.Fatalf("accepted a privileged non-root main container: %v", err)
				}
				continue
			}
			if err != nil || !slices.Contains(reasons, "PrivilegedIgnored") {
				t.Fatalf("events %q, %v", reasons, err)
			}
			if ptr.Deref(pod.Containers[0].SecurityContext.Privileged, false) || (findHelper(pod) != nil) != workloadGroup {
				t.Fatalf("the non-root compute group kept its privileges: %+v", pod)
			}
		}
	}
}

// The nodes of an existing component can depend on default-init, and nothing
// in the cluster shows whether they keep the settings after a reboot. Only the
// user removes it.
func TestNonRootKeepsDefaultInitUntilNodesArePrepared(t *testing.T) {
	operator, prepared := ptr.To(resource.SystemInitOperator), ptr.To(resource.SystemInitNodePrepared)
	for _, tc := range []struct {
		name               string
		uid                int64
		skipChecks         bool
		policy             BackendPolicy
		wantInit, reminder bool
		wantErr            string
	}{
		{name: "root to non-root", uid: 0, wantInit: true, reminder: true},
		{name: "non-root", uid: 10001, wantInit: true, reminder: true},
		{name: "startup checks skipped", uid: 10001, skipChecks: true, wantInit: true, reminder: true},
		{name: "Operator", uid: 10001, policy: BackendPolicy{SystemInitMode: operator}, wantInit: true},
		{name: "Operator with startup checks skipped", uid: 10001, skipChecks: true, policy: BackendPolicy{SystemInitMode: operator}, wantErr: "SKIP_CHECK_ULIMIT"},
		{name: "NodePrepared", uid: 10001, policy: BackendPolicy{SystemInitMode: prepared}},
		{name: "skipDefaultSystemInit", uid: 10001, skipChecks: true, policy: BackendPolicy{SkipDefaultSystemInit: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLegacyBackend(t, tc.uid, false, func(live *corev1.PodSpec) {
				if tc.skipChecks {
					setEnv(&live.Containers[0], "SKIP_CHECK_ULIMIT", "true")
				}
			})
			main := &b.base.Spec.Template.Spec.Containers[0]
			main.SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001))}
			if tc.skipChecks {
				setEnv(main, "SKIP_CHECK_ULIMIT", "true")
			}
			for i := 0; i < 2; i++ {
				pod, reasons, err := b.apply("be:new", tc.policy)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("want an error about %s, got %v", tc.wantErr, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := findInit(pod, resource.DefaultSystemInitContainerName) != nil; got != tc.wantInit {
					t.Fatalf("default-init=%t, want %t", got, tc.wantInit)
				}
				// The reminder belongs to the switch and is not repeated.
				if got := slices.Contains(reasons, "DefaultInitKept"); got != (tc.reminder && i == 0) {
					t.Fatalf("reconcile %d: events %q", i, reasons)
				}
			}
			if !tc.wantInit {
				return
			}
			pod, _, err := b.apply("be:new", BackendPolicy{SystemInitMode: prepared, SkipDefaultSystemInit: false})
			if tc.skipChecks {
				if err == nil {
					t.Fatal("NodePrepared accepted skipped startup checks")
				}
			} else if err != nil || findInit(pod, resource.DefaultSystemInitContainerName) != nil {
				t.Fatalf("NodePrepared did not remove default-init: %v", err)
			}
		})
	}
}
