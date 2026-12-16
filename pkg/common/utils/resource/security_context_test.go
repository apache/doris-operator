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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestUnprivilegedInitSecurityContext(t *testing.T) {
	restricted := &corev1.SecurityContext{
		RunAsUser:                ptr.To(int64(10001)),
		RunAsGroup:               ptr.To(int64(10001)),
		RunAsNonRoot:             ptr.To(true),
		Privileged:               ptr.To(false),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		SELinuxOptions:           &corev1.SELinuxOptions{Level: "s0:c123,c456"},
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}

	tests := []struct {
		name string
		in   *corev1.SecurityContext
		want *corev1.SecurityContext
	}{
		{
			name: "nil returns nil",
			in:   nil,
			want: nil,
		},
		{
			name: "empty returns nil",
			in:   &corev1.SecurityContext{},
			want: nil,
		},
		{
			name: "privileged true only becomes nil",
			in:   &corev1.SecurityContext{Privileged: ptr.To(true)},
			want: nil,
		},
		{
			name: "privileged true and capabilities add only becomes nil",
			in: &corev1.SecurityContext{
				Privileged:   ptr.To(true),
				Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN", "NET_ADMIN"}},
			},
			want: nil,
		},
		{
			name: "capabilities add with empty drop slice becomes nil",
			in: &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add:  []corev1.Capability{"SYS_PTRACE"},
					Drop: []corev1.Capability{},
				},
			},
			want: nil,
		},
		{
			name: "root with privileged true and capabilities add keeps root identity only",
			in: &corev1.SecurityContext{
				RunAsUser:    ptr.To(int64(0)),
				RunAsGroup:   ptr.To(int64(0)),
				Privileged:   ptr.To(true),
				Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}},
			},
			want: &corev1.SecurityContext{
				RunAsUser:  ptr.To(int64(0)),
				RunAsGroup: ptr.To(int64(0)),
			},
		},
		{
			name: "capabilities add stripped while drop preserved",
			in: &corev1.SecurityContext{
				Privileged: ptr.To(true),
				Capabilities: &corev1.Capabilities{
					Add:  []corev1.Capability{"SYS_NICE"},
					Drop: []corev1.Capability{"ALL"},
				},
			},
			want: &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
				},
			},
		},
		{
			name: "restricted PSA security context preserved verbatim",
			in:   restricted,
			want: restricted.DeepCopy(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := UnprivilegedInitSecurityContext(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UnprivilegedInitSecurityContext() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestUnprivilegedInitSecurityContextDeepCopy(t *testing.T) {
	src := &corev1.SecurityContext{
		RunAsUser:                ptr.To(int64(10001)),
		RunAsGroup:               ptr.To(int64(10001)),
		RunAsNonRoot:             ptr.To(true),
		Privileged:               ptr.To(false),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		SELinuxOptions:           &corev1.SELinuxOptions{Level: "s0:c123,c456"},
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	want := src.DeepCopy()

	got := UnprivilegedInitSecurityContext(src)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	// Mutate every field on src after cloning to ensure deep-copy isolation.
	*src.RunAsUser = 0
	*src.RunAsGroup = 0
	*src.RunAsNonRoot = false
	*src.Privileged = true
	*src.AllowPrivilegeEscalation = true
	*src.ReadOnlyRootFilesystem = false
	src.SeccompProfile.Type = corev1.SeccompProfileTypeUnconfined
	src.SELinuxOptions.Level = "s0:c999"
	src.Capabilities.Drop[0] = "NET_RAW"
	src.Capabilities.Add = []corev1.Capability{"SYS_ADMIN"}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mutating source SecurityContext mutated cloned init SecurityContext: got %#v, want %#v", got, want)
	}
}
