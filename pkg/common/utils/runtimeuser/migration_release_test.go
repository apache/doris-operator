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
	"encoding/json"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The protection guards a PVC only while the saved repair plan can still
// repair it. It ends when the claim is verified or the attempt is canceled.
func TestMigrationProtectionEndsWithTheRepair(t *testing.T) {
	ctx := context.Background()
	both := []string{"data-doris-be-0", "data-doris-be-1"}
	t.Run("verified", func(t *testing.T) {
		owner, old, desired, c, pods := migrationFixture(t, 2)
		applied := desired.DeepCopy()
		if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
			t.Fatal(err)
		}
		applyMigrationTemplate(t, c, old, applied, "target")
		if got := protectedClaims(t, c); !slices.Equal(got, both) {
			t.Fatalf("protected claims: %v", got)
		}
		simulateVerifiedPod(t, c, pods[1], old)
		if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
			t.Fatal(err)
		}
		if got := protectedClaims(t, c); !slices.Equal(got, both[:1]) {
			t.Fatalf("protected claims after ordinal 1 was verified: %v", got)
		}
		var pvc corev1.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: both[1]}, &pvc); err != nil || pvc.Annotations[migrationProtection] != "" {
			t.Fatalf("the verified claim keeps its protection annotation: %v %v", err, pvc.Annotations)
		}
		simulateVerifiedPod(t, c, pods[0], old)
		if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, nil); err != nil {
			t.Fatal(err)
		}
		if got := protectedClaims(t, c); len(got) != 0 {
			t.Fatalf("protected claims after the migration was verified: %v", got)
		}
		if cm, _ := lookupProgress(t, c, owner, old); strings.Contains(cm.Data[repairPlanKey], "claim-") {
			t.Fatalf("the repair plan still lists a verified claim: %q", cm.Data[repairPlanKey])
		}
	})
	t.Run("replaced by VerifyOnly", func(t *testing.T) {
		owner, old, desired, c, _ := migrationFixture(t, 2)
		applied := desired.DeepCopy()
		if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
			t.Fatal(err)
		}
		applyMigrationTemplate(t, c, old, applied, "target")
		if err := PrepareBackend(ctx, c, owner, desired.DeepCopy(), BackendPolicy{}, direction(0, 10001)); err != nil {
			t.Fatal(err)
		}
		if _, state := lookupProgress(t, c, owner, old); state.Attempt == nil || state.Attempt.Mode != migrationVerifyOnly {
			t.Fatalf("VerifyOnly did not replace the attempt: %+v", state.Attempt)
		}
		if got := protectedClaims(t, c); len(got) != 0 {
			t.Fatalf("protected claims after VerifyOnly replaced the repair: %v", got)
		}
	})
	for _, published := range []bool{false, true} {
		name := "canceled before the rollout"
		if published {
			name = "canceled before a Pod was replaced"
		}
		t.Run(name, func(t *testing.T) {
			owner, old, desired, c, _ := migrationFixture(t, 2)
			original := old.DeepCopy()
			original.ResourceVersion = ""
			applied := desired.DeepCopy()
			if err := PrepareBackend(ctx, c, owner, applied, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if published {
				applyMigrationTemplate(t, c, old, applied, "target")
			}
			if got := protectedClaims(t, c); !slices.Equal(got, both) {
				t.Fatalf("protected claims: %v", got)
			}
			if err := PrepareBackend(ctx, c, owner, original, BackendPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if _, state := lookupProgress(t, c, owner, old); state.Attempt != nil || state.Canceled == nil {
				t.Fatalf("the restored template did not cancel the attempt: %+v", state)
			}
			if got := protectedClaims(t, c); len(got) != 0 {
				t.Fatalf("protected claims after the attempt was canceled: %v", got)
			}
		})
	}
}

func TestReleaseEndedProtection(t *testing.T) {
	ctx := context.Background()
	lock := func(configMap, token string) string {
		raw, _ := json.Marshal(protectedClaim{ConfigMap: configMap, StatefulSet: "doris-be", Token: token, UID: "claim-0", Ordinal: 0})
		return string(raw)
	}
	repairState := func(running bool) corev1.ContainerState {
		if running {
			return corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		}
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	}
	current := &migrationAttempt{ID: "current"}
	for _, tc := range []struct {
		name      string
		lock      string
		attempt   *migrationAttempt
		canceled  *migrationAttempt
		retired   string
		record    volumeRecord
		running   bool
		protected bool
	}{
		{name: "retired attempt", lock: lock("ledger", "old"), retired: "old"},
		{name: "canceled attempt", lock: lock("ledger", "old"), canceled: &migrationAttempt{ID: "old"}, retired: "older"},
		{name: "replaced attempt", lock: lock("ledger", "old"), attempt: current, retired: "old"},
		{name: "ended attempt, repair init still running", lock: lock("ledger", "old"), retired: "old", running: true, protected: true},
		// A ledger read from a stale cache does not know a newer attempt.
		{name: "attempt that the ledger does not know", lock: lock("ledger", "newer"), attempt: current, retired: "old", protected: true},
		{name: "current attempt repairs the claim", lock: lock("ledger", "current"), attempt: current,
			record: volumeRecord{UID: "claim-0", Attempt: "current", Repair: true, Phase: "Scheduled"}, protected: true},
		{name: "current attempt verified the claim", lock: lock("ledger", "current"), attempt: current,
			record: volumeRecord{UID: "claim-0", Attempt: "current", Repair: true, Phase: "Verified"}},
		{name: "current attempt repairs the claim that a retired attempt locked", lock: lock("ledger", "old"), attempt: current, retired: "old",
			record: volumeRecord{UID: "claim-0", Attempt: "current", Repair: true, Phase: "Prepared"}, protected: true},
		{name: "another ledger", lock: lock("other", "old"), retired: "old", protected: true},
		{name: "invalid lock", lock: "{", retired: "old", protected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st, c := fixture(t, 10001)
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-doris-be-0", Namespace: st.Namespace, UID: "claim-0",
				Annotations: map[string]string{migrationProtection: tc.lock}, Finalizers: []string{migrationProtection}}}
			if err := c.Create(ctx, pvc); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "doris-be-0", Namespace: st.Namespace,
				Annotations: map[string]string{migrationAnnotation: "old"}}, Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{{Name: permissionRepairName, State: repairState(tc.running)}}}}
			a := claimAttachment{claim: pvc, ordinal: 0, mount: corev1.VolumeMount{Name: "data"}, pod: pod, dedicated: true, exclusive: true}
			state := volumeMigration{Attempt: tc.attempt, Canceled: tc.canceled, Retired: tc.retired, Volumes: map[string]volumeRecord{a.key(): tc.record}}
			releaseEndedProtection(ctx, c, "ledger", state, migrationInventory{claims: []claimAttachment{a}, count: 1})
			var got corev1.PersistentVolumeClaim
			if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
				t.Fatal(err)
			}
			if HasMigrationProtection(&got) != tc.protected || (got.Annotations[migrationProtection] != "") != tc.protected {
				t.Fatalf("protected=%v, want %v: %+v", HasMigrationProtection(&got), tc.protected, got.ObjectMeta)
			}
		})
	}
}
