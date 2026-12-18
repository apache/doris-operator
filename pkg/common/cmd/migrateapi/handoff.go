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

package migrateapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"reflect"

	migration "github.com/apache/doris-operator/pkg/common/apimigration"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const planID = "doris.apache.org/api-migration-id"

func validateSource(old *unstructured.Unstructured) error {
	if old.GetDeletionTimestamp() != nil || len(old.GetFinalizers()) != 0 || len(old.GetOwnerReferences()) != 0 {
		return fmt.Errorf("refusing a deleting, finalized or externally owned cluster")
	}
	a := old.GetAnnotations()
	if a["meta.helm.sh/release-name"] != "" && a["helm.sh/resource-policy"] != "keep" {
		return fmt.Errorf("protect the legacy Helm resource with helm.sh/resource-policy: keep before migration")
	}
	if a[runtimeconfig.MigrationAnnotation] != "" {
		return fmt.Errorf("resolve the UID-bound runtime configuration migration before proceeding")
	}
	if _, exists, _ := unstructured.NestedFieldNoCopy(old.Object, "spec", "cnSpec", "autoScalingPolicy"); exists {
		return fmt.Errorf("disable CN autoscaling before migration")
	}
	conditions, _, _ := unstructured.NestedSlice(old.Object, "status", "conditions")
	for _, v := range conditions {
		c, _ := v.(map[string]any)
		if c["type"] == "VolumePermissionMigration" && c["status"] == "True" || c["type"] == "Reconciled" && c["status"] != "True" {
			return fmt.Errorf("resolve pending cluster condition %v", c["type"])
		}
	}
	for _, component := range []string{"feStatus", "beStatus", "cnStatus", "brokerStatus"} {
		phase, _, _ := unstructured.NestedString(old.Object, "status", component, "componentCondition", "phase")
		if phase != "" && phase != "available" {
			return fmt.Errorf("%s is %s", component, phase)
		}
	}
	return nil
}

func (p *plan) target(old *unstructured.Unstructured) *unstructured.Unstructured {
	next := &unstructured.Unstructured{Object: map[string]any{"spec": old.Object["spec"]}}
	next.SetAPIVersion(migration.Current.GroupVersion().String())
	next.SetKind("DorisCluster")
	next.SetName(p.Name)
	next.SetNamespace(p.Namespace)
	next.SetLabels(old.GetLabels())
	a := old.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	delete(a, "kubectl.kubernetes.io/last-applied-configuration")
	delete(a, "helm.sh/resource-policy")
	a[migration.Source] = string(p.SourceUID)
	a[migration.SourceVersion] = p.SourceVersion
	a[migration.State] = migration.Pending
	a[planID] = p.ID
	next.SetAnnotations(a)
	return next
}

func (s *session) checkSource(ctx context.Context, initial bool) (*unstructured.Unstructured, error) {
	p := s.plan
	old, err := s.api.Resource(migration.Legacy).Namespace(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if initial {
		p.SourceUID, p.SourceVersion = old.GetUID(), old.GetResourceVersion()
	} else if old.GetUID() != p.SourceUID || old.GetResourceVersion() != p.SourceVersion {
		return nil, fmt.Errorf("legacy cluster changed since planning")
	}
	return old, validateSource(old)
}

func (s *session) prepare(ctx context.Context, old *unstructured.Unstructured) error {
	p := s.plan
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	p.ID = hex.EncodeToString(id[:])
	objects, err := s.inventory(ctx)
	if err != nil {
		return err
	}
	if err = s.checkWorkloads(ctx, objects); err != nil {
		return err
	}
	for _, d := range objects {
		p.Children = append(p.Children, d.child)
	}
	// Admission and CRD pruning must not silently change the configuration.
	preview, err := s.api.Resource(migration.Current).Namespace(p.Namespace).Create(ctx, p.target(old), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict})
	if err != nil {
		return fmt.Errorf("check new CRD and destination name: %w", err)
	}
	if !reflect.DeepEqual(preview.Object["spec"], old.Object["spec"]) {
		return fmt.Errorf("destination would change the cluster spec")
	}
	return s.save(true)
}

func (s *session) destination(ctx context.Context, old *unstructured.Unstructured, action string) (*unstructured.Unstructured, error) {
	p := s.plan
	api := s.api.Resource(migration.Current).Namespace(p.Namespace)
	obj, err := api.Get(ctx, p.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && action == "apply" && p.TargetUID == "" {
		obj, err = api.Create(ctx, p.target(old), metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
	}
	if err != nil {
		return nil, err
	}
	a := obj.GetAnnotations()
	if p.ID == "" || a[planID] != p.ID || a[migration.Source] != string(p.SourceUID) || a[migration.SourceVersion] != p.SourceVersion ||
		obj.GetDeletionTimestamp() != nil || !reflect.DeepEqual(obj.Object["spec"], old.Object["spec"]) {
		return nil, fmt.Errorf("destination does not match this migration")
	}
	if p.TargetUID == "" && action != "verify" && a[migration.State] == migration.Pending {
		// Recover a create that succeeded just before the process stopped.
		p.TargetUID = obj.GetUID()
		if err = s.save(false); err != nil {
			return nil, err
		}
	}
	if p.TargetUID != obj.GetUID() {
		return nil, fmt.Errorf("destination UID changed")
	}
	return obj, nil
}

func (s *session) setState(ctx context.Context, obj *unstructured.Unstructured, state string) (*unstructured.Unstructured, error) {
	a := obj.GetAnnotations()
	a[migration.State] = state
	obj.SetAnnotations(a)
	return s.api.Resource(migration.Current).Namespace(s.plan.Namespace).Update(ctx, obj, metav1.UpdateOptions{})
}

func (s *session) verify(ctx context.Context, toNew bool) error {
	if _, err := s.checkSource(ctx, false); err != nil {
		return err
	}
	objects, err := s.inspect(ctx, false)
	if err != nil {
		return err
	}
	for _, d := range objects {
		if d.moved != toNew {
			return fmt.Errorf("unexpected owner of %s/%s", d.Resource, d.Name)
		}
	}
	return nil
}

// The original CR stays intact throughout. A pending destination is never
// reconciled. Record the new UID and each successful patch before continuing.
func (s *session) handoff(ctx context.Context, action string) error {
	p := s.plan
	old, err := s.checkSource(ctx, action == "plan")
	if err != nil {
		return err
	}
	if action == "plan" {
		return s.prepare(ctx, old)
	}
	if action == "apply" && p.TargetUID == "" {
		if _, err = s.inspect(ctx, true); err != nil {
			return err
		}
	}
	next, err := s.destination(ctx, old, action)
	if err != nil {
		return err
	}
	state := next.GetAnnotations()[migration.State]
	if state != migration.Complete && state != migration.Pending && state != migration.Reverted {
		return fmt.Errorf("unknown migration state %q", state)
	}
	toNew := action != "rollback"
	final := migration.Complete
	if !toNew {
		final = migration.Reverted
	}
	if action == "verify" {
		if state == migration.Pending {
			return fmt.Errorf("handoff is incomplete")
		}
		return s.verify(ctx, state == migration.Complete)
	}
	if state == final {
		return s.verify(ctx, toNew)
	}
	objects, err := s.inspect(ctx, true)
	if err != nil {
		return err
	}
	if err = s.checkWorkloads(ctx, objects); err != nil {
		return err
	}
	if state != migration.Pending {
		next, err = s.setState(ctx, next, migration.Pending)
		if err != nil {
			return err
		}
	}
	if toNew {
		status, found, err := unstructured.NestedMap(old.Object, "status")
		if err != nil {
			return err
		}
		if found {
			// Conditions refer to generations of the previous object.
			delete(status, "conditions")
			next.Object["status"] = status
			next, err = s.api.Resource(migration.Current).Namespace(p.Namespace).UpdateStatus(ctx, next, metav1.UpdateOptions{})
			if err != nil {
				return err
			}
		}
	}
	for step := range objects {
		i := step
		if !toNew {
			i = len(objects) - 1 - step
		}
		d := objects[i]
		if d.moved == toNew {
			continue
		}
		p.InFlight = &patchIntent{UID: d.UID, ToNew: toNew}
		if err = s.save(false); err != nil {
			return err
		}
		version, err := s.move(ctx, d, toNew)
		if err != nil {
			return fmt.Errorf("transfer %s/%s: %w", d.Resource, d.Name, err)
		}
		p.InFlight = nil
		p.Children[i].Version = version
		if err = s.save(false); err != nil {
			return err
		}
	}
	if err = s.verify(ctx, toNew); err != nil {
		return err
	}
	if err = s.checkStopped(ctx, false); err != nil {
		return err
	}
	_, err = s.setState(ctx, next, final)
	return err
}
