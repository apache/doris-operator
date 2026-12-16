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

package k8s

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

// A controller that waits for FE records the same event on every reconcile.
// Only the first one and later ones after the window may reach the API
// server, so a new reason for the same object still gets recorded.
func TestDedupRecorderDropsRepeatsOnly(t *testing.T) {
	fake := record.NewFakeRecorder(100)
	now := time.Unix(0, 0)
	recorder := NewDedupRecorder(fake).(*dedupRecorder)
	recorder.now = func() time.Time { return now }
	cluster := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "test", UID: "ddc"}}
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "test", UID: "other"}}
	for i := 0; i < 50; i++ {
		recorder.Event(cluster, corev1.EventTypeNormal, "WaitFEAvailable", "wait fe available")
		now = now.Add(time.Second)
	}
	recorder.Eventf(cluster, corev1.EventTypeNormal, "WorkloadGroupHelperAttached", "%s runs as %d", "ddc-cg1", 10001)
	recorder.Event(cluster, corev1.EventTypeWarning, "VolumePermissionMigrationBlocked", "first reason")
	recorder.Event(cluster, corev1.EventTypeWarning, "VolumePermissionMigrationBlocked", "first reason")
	recorder.Event(cluster, corev1.EventTypeWarning, "VolumePermissionMigrationBlocked", "second reason")
	recorder.Event(other, corev1.EventTypeNormal, "WaitFEAvailable", "wait fe available")
	now = now.Add(EventRepeatWindow)
	recorder.Event(cluster, corev1.EventTypeNormal, "WaitFEAvailable", "wait fe available")
	close(fake.Events)
	var got []string
	for event := range fake.Events {
		got = append(got, event)
	}
	want := []string{
		"Normal WaitFEAvailable wait fe available",
		"Normal WorkloadGroupHelperAttached ddc-cg1 runs as 10001",
		"Warning VolumePermissionMigrationBlocked first reason",
		"Warning VolumePermissionMigrationBlocked second reason",
		"Normal WaitFEAvailable wait fe available",
		"Normal WaitFEAvailable wait fe available",
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %d events, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %q, want %q", i, got[i], want[i])
		}
	}
}
