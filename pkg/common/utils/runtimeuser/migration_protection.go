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
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const migrationProtection = "doris.apache.org/volume-migration-protection"

type protectedClaim struct {
	ConfigMap   string    `json:"configMap"`
	StatefulSet string    `json:"statefulSet"`
	Token       string    `json:"token"`
	UID         types.UID `json:"uid"`
	Ordinal     int32     `json:"ordinal"`
}

// Protect the observed PVC from name reuse before publishing a repair command.
// The kubelet mounts a claim by name and does not pass the API UID to the init.
func protectRepairClaims(ctx context.Context, c client.Client, cm *corev1.ConfigMap, st *appsv1.StatefulSet, state volumeMigration, inventory migrationInventory) error {
	for _, a := range inventory.claims {
		r := state.Volumes[a.key()]
		if !r.Repair || r.Attempt != state.Attempt.ID || r.Phase == "Verified" || !inventory.active(r.Ordinal) {
			continue
		}
		var pvc corev1.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKeyFromObject(a.claim), &pvc); err != nil {
			return err
		}
		if r.UID != pvc.UID || !pvc.DeletionTimestamp.IsZero() || !a.exclusive {
			return fmt.Errorf("PVC %s at ordinal %d is no longer the exclusive PVC selected for repair", r.Claim, r.Ordinal)
		}
		lock := protectedClaim{ConfigMap: cm.Name, StatefulSet: st.Name, Token: r.Attempt, UID: r.UID, Ordinal: r.Ordinal}
		raw, _ := json.Marshal(lock)
		if pvc.Annotations[migrationProtection] == string(raw) && controllerutil.ContainsFinalizer(&pvc, migrationProtection) {
			continue
		}
		if existing := pvc.Annotations[migrationProtection]; existing != "" {
			var previous protectedClaim
			if err := json.Unmarshal([]byte(existing), &previous); err != nil || previous.ConfigMap != lock.ConfigMap || previous.UID != lock.UID {
				return fmt.Errorf("PVC %s is protected by another repair; verify the old migration before continuing", r.Claim)
			}
			if previous != lock {
				released, err := ReleaseMigrationProtection(ctx, c, c, &pvc)
				if err != nil {
					return err
				}
				if !released {
					return fmt.Errorf("PVC %s is still protected by a previous repair", r.Claim)
				}
			}
		}
		before := pvc.DeepCopy()
		if pvc.Annotations == nil {
			pvc.Annotations = make(map[string]string)
		}
		pvc.Annotations[migrationProtection] = string(raw)
		controllerutil.AddFinalizer(&pvc, migrationProtection)
		if err := c.Patch(ctx, &pvc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return nil
}

func HasMigrationProtection(pvc *corev1.PersistentVolumeClaim) bool {
	return controllerutil.ContainsFinalizer(pvc, migrationProtection)
}

// ReleaseMigrationProtection uses a fresh API reader. A claim selected for
// repair cannot disappear while a template or issued Pod can still repair it.
func ReleaseMigrationProtection(ctx context.Context, c client.Client, reader client.Reader, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	var lock protectedClaim
	if err := json.Unmarshal([]byte(pvc.Annotations[migrationProtection]), &lock); err != nil ||
		lock.UID != pvc.UID || lock.Token == "" || lock.ConfigMap == "" || lock.StatefulSet == "" {
		return false, fmt.Errorf("invalid volume migration protection on PVC %s", pvc.Name)
	}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pvc.Namespace, Name: lock.ConfigMap}, &cm); client.IgnoreNotFound(err) != nil {
		return false, err
	} else if err == nil {
		var state volumeMigration
		if err := json.Unmarshal([]byte(cm.Data[volumePlanKey]), &state); err != nil {
			return false, err
		}
		if state.Attempt != nil && state.Attempt.ID == lock.Token {
			for _, r := range state.Volumes {
				if r.Claim == pvc.Name && r.UID == pvc.UID && r.Attempt == lock.Token && r.Repair && r.Phase != "Verified" {
					return false, nil
				}
			}
		}
	}
	var st appsv1.StatefulSet
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pvc.Namespace, Name: lock.StatefulSet}, &st); client.IgnoreNotFound(err) != nil {
		return false, err
	} else if err == nil {
		first, count := statefulOrdinals(&st)
		if oldToken(&st) == lock.Token && lock.Ordinal >= first && lock.Ordinal-first < count {
			return false, nil
		}
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(pvc.Namespace)); err != nil {
		return false, err
	}
	for _, pod := range pods.Items {
		if pod.Annotations[migrationAnnotation] == lock.Token && slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
			return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name
		}) {
			return false, nil
		}
	}
	before := pvc.DeepCopy()
	controllerutil.RemoveFinalizer(pvc, migrationProtection)
	delete(pvc.Annotations, migrationProtection)
	return true, c.Patch(ctx, pvc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
