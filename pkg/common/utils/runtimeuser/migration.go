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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	migrationAuto        = "Auto"
	migrationVerifyOnly  = "VerifyOnly"
	volumePlanKey        = "progress.json"
	repairPlanKey        = "repair"
	volumePlanMount      = "/var/run/doris-volume-migration"
	volumePlanVolume     = "doris-volume-migration"
	permissionCheckName  = "check-volume-permissions"
	permissionRepairName = "migrate-volume-permissions"
)

var errVolumeMigration = errors.New("PVC permission migration")

// migrationError reports a PVC permission migration that rejects the change
// until the cluster or its configuration changes. An API error keeps its own
// classification, so that a retry can resolve a transient failure.
func migrationError(st *appsv1.StatefulSet, err error) error {
	if _, classified := condition.From(err); classified {
		return err
	}
	err = fmt.Errorf("%w for %s: %w", errVolumeMigration, st.Name, err)
	var status apierrors.APIStatus
	if errors.As(err, &status) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return condition.Block(condition.ReasonVolumePermissionMigrationBlocked, err)
}

type migrationRequest struct {
	mode   string
	source *identity
	target *identity
}

func readMigrationRequest(spec *dorisv1.VolumePermissionMigration) (migrationRequest, error) {
	request := migrationRequest{mode: migrationAuto}
	if spec == nil {
		return request, nil
	}
	request.mode = ptr.Deref(spec.Mode, migrationAuto)
	if request.mode != migrationAuto && request.mode != migrationVerifyOnly {
		return request, fmt.Errorf("volumePermissionMigration.mode %q must be Auto or VerifyOnly", request.mode)
	}
	if spec.Source == nil && spec.Target == nil {
		return request, nil
	}
	if request.mode != migrationVerifyOnly || spec.Source == nil || spec.Target == nil {
		return request, fmt.Errorf("volumePermissionMigration requires both source and target in VerifyOnly mode")
	}
	if spec.Source.UID < 0 || spec.Source.GID < 0 || spec.Target.UID < 0 || spec.Target.GID < 0 {
		return request, fmt.Errorf("volumePermissionMigration UID and GID must be non-negative")
	}
	request.source = &identity{spec.Source.UID, spec.Source.GID}
	request.target = &identity{spec.Target.UID, spec.Target.GID}
	return request, nil
}

type volumeMigration struct {
	Attempt   *migrationAttempt       `json:"attempt,omitempty"`
	Volumes   map[string]volumeRecord `json:"volumes,omitempty"`
	Bootstrap *volumeBootstrap        `json:"bootstrap,omitempty"`
	Retired   string                  `json:"retired,omitempty"`
	Canceled  *migrationAttempt       `json:"canceled,omitempty"`
}

// Provisioning can finish before the StatefulSet is admitted. Reserve empty
// slots before asking the existing PVC code to create them.
type volumeBootstrap struct {
	Image    string               `json:"image"`
	Identity identity             `json:"identity"`
	Claims   map[string]types.UID `json:"claims"`
}

type migrationAttempt struct {
	ID          string    `json:"id"`
	Mode        string    `json:"mode"`
	Source      *identity `json:"source,omitempty"`
	Target      identity  `json:"target"`
	SourceImage string    `json:"sourceImage,omitempty"`
	TargetImage string    `json:"targetImage"`
	// Repair is set if the owner of the files on any claim changes. It decides
	// the Pod template, which has to stay the same as Pods finish, claims are
	// replaced and the replica count changes.
	Repair bool `json:"repair,omitempty"`
}

type volumeRecord struct {
	UID         types.UID `json:"uid"`
	Claim       string    `json:"claim"`
	Ordinal     int32     `json:"ordinal"`
	Volume      string    `json:"volume"`
	Identity    *identity `json:"identity,omitempty"`
	Attempt     string    `json:"attempt,omitempty"`
	Phase       string    `json:"phase,omitempty"`
	PreviousPod types.UID `json:"previousPod,omitempty"`
	Revision    string    `json:"revision,omitempty"`
	Repair      bool      `json:"repair,omitempty"`
}

func migrationConfigMap(st *appsv1.StatefulSet) string {
	sum := sha256.Sum256([]byte(st.Name))
	return fmt.Sprintf("doris-volume-migration-%x", sum[:12])
}

func loadVolumeMigration(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet) (*corev1.ConfigMap, volumeMigration, error) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: migrationConfigMap(st), Namespace: st.Namespace}}
	state := volumeMigration{Volumes: make(map[string]volumeRecord)}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cm), cm); apierrors.IsNotFound(err) {
		return cm, state, nil
	} else if err != nil {
		return nil, state, err
	} else {
		// The record loses its owner when only the custom resource is deleted.
		if controller := metav1.GetControllerOf(cm); controller != nil && controller.UID != owner.GetUID() {
			return nil, state, fmt.Errorf("volume migration record %s belongs to another workload", cm.Name)
		}
		if err := json.Unmarshal([]byte(cm.Data[volumePlanKey]), &state); err != nil {
			return nil, state, fmt.Errorf("invalid volume migration record %s: %w", cm.Name, err)
		}
	}
	return cm, state, nil
}

func saveVolumeMigration(ctx context.Context, c client.Client, owner client.Object, cm *corev1.ConfigMap, state volumeMigration, inventory migrationInventory) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var repair strings.Builder
	if state.Attempt != nil {
		fmt.Fprintln(&repair, state.Attempt.ID)
		for _, a := range inventory.claims {
			r := state.Volumes[a.key()]
			if r.Attempt == state.Attempt.ID && r.UID == a.claim.UID && r.Repair && r.Phase != "Verified" && inventory.active(r.Ordinal) {
				fmt.Fprintf(&repair, "%d %s %s\n", r.Ordinal, r.Volume, r.UID)
			}
		}
	}
	if cm.Data[volumePlanKey] == string(raw) && cm.Data[repairPlanKey] == repair.String() && metav1.IsControlledBy(cm, owner) {
		return nil
	}
	cm.Data = map[string]string{volumePlanKey: string(raw), repairPlanKey: repair.String()}
	if err := controllerutil.SetControllerReference(owner, cm, c.Scheme()); err != nil {
		return err
	}
	if cm.ResourceVersion == "" {
		return c.Create(ctx, cm)
	}
	return c.Update(ctx, cm)
}

type volumePlan struct {
	verifyOnly bool
	deep       bool
	repair     bool
	token      string
	configMap  string
	// record is set when the plan publishes its attempt for the first time.
	// It protects the PVCs selected for repair and saves the ledger, and
	// preparation calls it once the Pods of the new revision pass admission.
	record func(context.Context) error
}

// planVolumeMigration runs before the StatefulSet update. Its decisions are
// based on API metadata and Pod status, never on a success file on a PVC.
func planVolumeMigration(ctx context.Context, c client.Client, owner client.Object, st, old *appsv1.StatefulSet, main *corev1.Container,
	request migrationRequest, source *identity, target identity, sourceImage, targetImage string) (volumePlan, error) {
	plan := volumePlan{verifyOnly: request.mode == migrationVerifyOnly}
	if request.target != nil && *request.target != target {
		return plan, fmt.Errorf("volumePermissionMigration.target %v does not match the resolved target %v", *request.target, target)
	}
	mounts := writableVolumeMounts(st, main)
	if len(mounts) == 0 && (old == nil || old.Spec.Template.Annotations[migrationAnnotation] == "") {
		if request.source != nil && source != nil && *request.source != *source {
			return plan, fmt.Errorf("volumePermissionMigration.source %v does not match the previous identity %v", *request.source, *source)
		}
		if request.mode == migrationAuto && source != nil && *source != target && (source.UID != 0 || target.UID == 0) {
			return plan, migrationDirectionError(*source, target)
		}
		return plan, nil
	}
	inventory, err := inventoryVolumes(ctx, c, st, old, mounts)
	if err != nil {
		return plan, err
	}
	cm, state, err := loadVolumeMigration(ctx, c, owner, st)
	if err != nil {
		return plan, err
	}
	if state.Volumes == nil {
		state.Volumes = make(map[string]volumeRecord)
	}
	if state.forget(inventory) {
		// The protection of a deleted claim ends when the saved repair plan no
		// longer lists it. Save this before the plan can stop for another reason.
		if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
			return plan, fmt.Errorf("remove deleted PVCs from the migration record: %w", err)
		}
	}
	for _, a := range inventory.claims {
		if a.claim.DeletionTimestamp.IsZero() || !inventory.active(a.ordinal) {
			continue
		}
		if !a.dedicated {
			return plan, fmt.Errorf("external PVC %s is being deleted", a.claim.Name)
		}
		return plan, k8s.WaitClaimDeletion(ctx, c, a.claim, old, a.ordinal)
	}
	state.observe(inventory, old)
	// release runs once the ledger holds the state in memory, so that its
	// repair plan no longer lists the claims whose protection it removes.
	release := func() { releaseEndedProtection(ctx, c, cm.Name, state, inventory) }
	active := state.Attempt
	staleRoot := false
	if active != nil && active.Mode == migrationAuto && active.Target.UID == 0 {
		// Auto adds no permission check for a root target, so such an attempt
		// can never verify its claims. Earlier releases recorded one for the
		// unknown shared or retained claims of a root component.
		state.Retired, state.Attempt, active, staleRoot = active.ID, nil, nil, true
	}
	if canceled := state.Canceled; active == nil && canceled != nil && oldToken(old) == canceled.ID &&
		request.mode == migrationAuto && canceled.Source != nil && target == *canceled.Source && targetImage == canceled.SourceImage {
		// Root can use the files of any user.
		if target.UID != 0 && !state.unchanged(inventory, canceled.ID) {
			return plan, fmt.Errorf("PVC state changed while cancelling the migration; verify the prepared rollback volumes")
		}
		release()
		return plan, nil
	}
	if active == nil && oldToken(old) != "" && oldToken(old) != state.Retired &&
		(request.mode != migrationVerifyOnly || request.source == nil) {
		return plan, fmt.Errorf("StatefulSet %s has a migration revision without its volume record; verify each PVC and declare a VerifyOnly direction", st.Name)
	}
	continuing := active != nil && active.Target == target && active.TargetImage == targetImage &&
		(request.mode == active.Mode || (request.source == nil && active.Mode == migrationVerifyOnly && !state.incomplete(inventory))) &&
		(request.source == nil || (active.Source != nil && *request.source == *active.Source))
	// An attempt that no Pod can have yet has changed nothing. Plan it again,
	// because claims, Pods and the cluster can change before the StatefulSet gets
	// it, for example while a compute group decommissions BEs first.
	var draft *migrationAttempt
	if active != nil && !state.started(inventory, old) && (active.Mode == migrationAuto || oldToken(old) == "") {
		if continuing {
			draft, state.Canceled, state.Attempt = active, active, nil
		} else {
			state.cancel(old)
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return plan, fmt.Errorf("cancel unstarted PVC migration: %w", err)
			}
			release()
		}
		active, continuing = nil, false
	}
	if continuing {
		if old != nil && state.incomplete(inventory) && !sameMigrationMounts(old, mounts) {
			return plan, fmt.Errorf("finish the existing PVC migration before changing persistent mounts")
		}
		if err := state.resume(inventory, old); err != nil {
			return plan, err
		}
		plan = state.render(cm.Name)
		record := func(ctx context.Context) error {
			if err := protectRepairClaims(ctx, c, cm, st, state, inventory); err != nil {
				return fmt.Errorf("protect PVCs for resumed migration: %w", err)
			}
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return fmt.Errorf("record PVC migration progress: %w", err)
			}
			release()
			return nil
		}
		if oldToken(old) != plan.token {
			// The attempt was recorded, but its revision was not published,
			// for example because a later check stopped the rollout.
			plan.record = record
			return plan, nil
		}
		return plan, record(ctx)
	}

	switchToVerify := active != nil && active.Mode == migrationAuto && active.Target == target &&
		active.TargetImage == targetImage && request.mode == migrationVerifyOnly &&
		request.source != nil && active.Source != nil && *request.source == *active.Source
	if active != nil && (state.incomplete(inventory) || switchToVerify) {
		sourceUnchanged := oldToken(old) != active.ID && sourceImage == active.SourceImage
		cancel := (sourceImage == active.TargetImage || sourceUnchanged) &&
			active.SourceImage == targetImage && active.Source != nil &&
			target == *active.Source && state.unchanged(inventory, active.ID)
		reverse := request.mode == migrationVerifyOnly && request.source != nil && *request.source == active.Target &&
			active.Source != nil && target == *active.Source
		if !cancel && !reverse && !switchToVerify {
			return plan, fmt.Errorf("finish the existing PVC migration before changing image or use reverse VerifyOnly from %v to the original identity", active.Target)
		}
		if cancel && request.mode == migrationAuto {
			// Each old Pod still occupies its ordinal, so the pending
			// revision has not mounted any of the recorded existing PVCs.
			state.cancel(old)
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return plan, fmt.Errorf("cancel unstarted PVC migration: %w", err)
			}
			release()
			return plan, nil
		}
		if reverse || switchToVerify {
			for _, a := range inventory.claims {
				if a.pod != nil && a.pod.Annotations[migrationAnnotation] == active.ID &&
					slices.ContainsFunc(a.pod.Status.InitContainerStatuses, func(s corev1.ContainerStatus) bool {
						return s.Name == permissionRepairName && s.State.Running != nil
					}) {
					return plan, fmt.Errorf("PVC repair is still running in Pod %s; stop it before changing the migration policy", a.pod.Name)
				}
			}
		}
	}
	if switchToVerify {
		source, sourceImage = active.Source, active.SourceImage
	}
	if request.source != nil && source != nil && *request.source != *source {
		return plan, fmt.Errorf("volumePermissionMigration.source %v does not match the previous identity %v", *request.source, *source)
	}
	if source == nil {
		source = request.source
	}
	if request.mode == migrationAuto && source != nil && *source != target && source.UID != 0 && target.UID != 0 {
		return plan, migrationDirectionError(*source, target)
	}
	// While neither the image nor the user changes, the Pod template stays, and a
	// scale-up replaces no Pod. The check in a new Pod decides whether it can use
	// its claims.
	unchanged := old != nil && source != nil && *source == target && sourceImage == targetImage && request.source == nil && oldToken(old) == ""
	inspect := unchanged && inspectsClaims(old)
	fresh, bootstrapChanged := state.reserveBootstrap(owner, old, st, inventory, mounts, targetImage, target, old == nil || unchanged)
	var changing, unknown, recorded bool
	for _, a := range inventory.claims {
		if fresh[a.claim.Name] {
			continue
		}
		r := state.Volumes[a.key()]
		// Nobody has to confirm the files on a dedicated claim in Auto mode. Root
		// can use the files of any user. For another user, the Pod checks each file.
		check := r.Identity == nil && a.dedicated && request.mode == migrationAuto && target.UID != 0
		if !inventory.active(a.ordinal) {
			// This template does not mount the claim. A later scale-up mounts it
			// with the template of a new StatefulSet, so that has to check it.
			inspect = inspect || (check && old == nil)
			continue
		}
		if source != nil && a.used(old) && (r.Identity == nil || *r.Identity != *source) {
			r = a.record(source)
			state.Volumes[a.key()], recorded = r, true
		}
		if unchanged {
			continue
		}
		if r.Identity == nil {
			inspect = inspect || check
			unknown = unknown || request.mode == migrationVerifyOnly || (!a.dedicated && target.UID != 0)
			continue
		}
		if *r.Identity != target {
			changing = true
			if request.mode == migrationAuto && (r.Identity.UID != 0 || target.UID == 0) {
				return plan, fmt.Errorf("PVC %s ordinal %d: %w", a.claim.Name, a.ordinal, migrationDirectionError(*r.Identity, target))
			}
		}
		if request.source != nil && *r.Identity != *request.source &&
			(*r.Identity != target || active == nil || (active.Target != *request.source && !switchToVerify)) {
			return plan, fmt.Errorf("PVC %s ordinal %d was verified as %v, not the declared source %v", a.claim.Name, a.ordinal, *r.Identity, *request.source)
		}
	}
	changing = changing || (source != nil && *source != target && len(inventory.claims) > 0)
	if request.mode == migrationAuto && target.UID == 0 {
		// Auto adds no check for root, so nothing would verify the claims.
		changing = false
	}
	if request.mode == migrationVerifyOnly && (changing || unknown) && request.source == nil {
		return plan, fmt.Errorf("volumePermissionMigration VerifyOnly requires source and target for existing PVCs with changing or unverified identity")
	}

	if !changing && !unknown && (request.mode == migrationAuto || unchanged) {
		// Record claims that a scale-up created and the current revision now
		// mounts, so that a later scale-down and scale-up can reuse them.
		if active != nil || draft != nil || bootstrapChanged || staleRoot || recorded {
			// Preserve per-PVC history after the repair initializer is retired.
			if active != nil {
				state.Retired, state.Attempt = active.ID, nil
			}
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return plan, fmt.Errorf("retire completed PVC repair: %w", err)
			}
		}
		release()
		plan.deep = inspect
		return plan, nil
	}
	if !changing && !unknown && len(inventory.claims) == len(fresh) {
		if bootstrapChanged {
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return plan, fmt.Errorf("record fresh PVC slots: %w", err)
			}
		}
		return plan, nil
	}
	plan.deep = true
	if old != nil && changing && !sameMigrationMounts(old, mounts) {
		return plan, fmt.Errorf("apply persistent mount changes separately from PVC identity migration")
	}
	if active != nil {
		state.Retired = active.ID
	}
	attempt := &migrationAttempt{Mode: request.mode, Source: source, Target: target, SourceImage: sourceImage, TargetImage: targetImage}
	if draft != nil {
		attempt.ID = draft.ID
	} else {
		key := fmt.Sprintf("%s/%s/%s/%s/%v/%v/%s", owner.GetUID(), st.Name, state.Retired, request.mode, source, target, targetImage)
		sum := sha256.Sum256([]byte(key))
		attempt.ID = fmt.Sprintf("%x", sum[:16])
	}
	state.Attempt, state.Canceled = attempt, nil
	for _, a := range inventory.claims {
		state.enroll(a, owner, old, inventory.active(a.ordinal))
	}
	plan = state.render(cm.Name)
	plan.record = func(ctx context.Context) error {
		if err := protectRepairClaims(ctx, c, cm, st, state, inventory); err != nil {
			return fmt.Errorf("protect PVCs for migration: %w", err)
		}
		if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
			return fmt.Errorf("record PVC migration before replacing Pods: %w", err)
		}
		release()
		return nil
	}
	return plan, nil
}

func (m *volumeMigration) reserveBootstrap(owner client.Object, old, st *appsv1.StatefulSet, inventory migrationInventory,
	mounts []corev1.VolumeMount, image string, target identity, allowed bool) (map[string]bool, bool) {
	fresh := make(map[string]bool)
	if !allowed || owner.GetUID() == "" || m.Attempt != nil {
		return fresh, false
	}
	changed := false
	if m.Bootstrap != nil && (m.Bootstrap.Image != image || m.Bootstrap.Identity != target) {
		m.Bootstrap = nil
		changed = true
	}
	present := make(map[string]*corev1.PersistentVolumeClaim)
	for _, a := range inventory.claims {
		present[a.claim.Name] = a.claim
	}
	oldFirst, oldCount := int32(0), int32(0)
	if old != nil {
		oldFirst, oldCount = statefulOrdinals(old)
	}
	for _, claim := range st.Spec.VolumeClaimTemplates {
		if !slices.ContainsFunc(mounts, func(mount corev1.VolumeMount) bool { return mount.Name == claim.Name }) ||
			(claim.Annotations[resource.PVCManagerAnnotationApache] != "operator" &&
				claim.Annotations[resource.PVCManagerAnnotationLegacy] != "operator") {
			continue
		}
		for i := int32(0); i < inventory.count; i++ {
			ordinal := inventory.first + i
			name := resource.BuildPVCName(st.Name, strconv.FormatInt(int64(ordinal), 10), claim.Name)
			if old != nil && ordinal >= oldFirst && ordinal-oldFirst < oldCount {
				if m.Bootstrap != nil {
					if _, exists := m.Bootstrap.Claims[name]; exists {
						delete(m.Bootstrap.Claims, name)
						changed = true
					}
				}
				continue
			}
			if pvc := present[name]; pvc != nil {
				if m.Bootstrap != nil && pvc.UID != "" && pvc.DeletionTimestamp.IsZero() &&
					pvc.Annotations[resource.PVCCreatedForCluster] == string(owner.GetUID()) {
					if reserved, exists := m.Bootstrap.Claims[name]; exists && (reserved == "" || reserved == pvc.UID) {
						fresh[name] = true
						if reserved == "" {
							m.Bootstrap.Claims[name] = pvc.UID
							changed = true
						}
					}
				}
				continue
			}
			if m.Bootstrap == nil {
				m.Bootstrap = &volumeBootstrap{Image: image, Identity: target, Claims: make(map[string]types.UID)}
			}
			if _, reserved := m.Bootstrap.Claims[name]; !reserved {
				m.Bootstrap.Claims[name] = ""
				changed = true
			}
		}
	}
	if m.Bootstrap != nil && len(m.Bootstrap.Claims) == 0 {
		m.Bootstrap = nil
	}
	return fresh, changed
}

// cancelUnstartedMigration handles a restored original image and identity on
// a component that the Operator adopts without a recorded identity. Adoption
// returns before migration planning, which cancels an attempt that has not
// started for components with a recorded identity.
func cancelUnstartedMigration(ctx context.Context, c client.Client, owner client.Object, st, old *appsv1.StatefulSet, main *corev1.Container) error {
	cm, state, err := loadVolumeMigration(ctx, c, owner, st)
	if err != nil || state.Attempt == nil {
		return err
	}
	inventory, err := inventoryVolumes(ctx, c, st, old, writableVolumeMounts(st, main))
	if err != nil || state.started(inventory, old) {
		return err
	}
	state.cancel(old)
	if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
		return fmt.Errorf("cancel unstarted PVC migration: %w", err)
	}
	releaseEndedProtection(ctx, c, cm.Name, state, inventory)
	return nil
}

func retireAdoptedBootstrap(ctx context.Context, c client.Client, owner client.Object, old *appsv1.StatefulSet) error {
	cm, state, err := loadVolumeMigration(ctx, c, owner, old)
	if err != nil || state.Bootstrap == nil {
		return err
	}
	first, count := statefulOrdinals(old)
	changed := false
	for _, claim := range old.Spec.VolumeClaimTemplates {
		for i := int32(0); i < count; i++ {
			name := resource.BuildPVCName(old.Name, strconv.FormatInt(int64(first+i), 10), claim.Name)
			if _, exists := state.Bootstrap.Claims[name]; exists {
				delete(state.Bootstrap.Claims, name)
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	if len(state.Bootstrap.Claims) == 0 {
		state.Bootstrap = nil
	}
	return saveVolumeMigration(ctx, c, owner, cm, state, migrationInventory{})
}

func sameMigrationMounts(old *appsv1.StatefulSet, desired []corev1.VolumeMount) bool {
	i := mainIndex(&old.Spec.Template.Spec)
	if i < 0 {
		return false
	}
	actual := writableVolumeMounts(old, &old.Spec.Template.Spec.Containers[i])
	if len(actual) != len(desired) {
		return false
	}
	for _, mount := range desired {
		if !slices.ContainsFunc(actual, func(other corev1.VolumeMount) bool {
			return other.Name == mount.Name && other.MountPath == mount.MountPath &&
				other.SubPath == mount.SubPath && other.SubPathExpr == mount.SubPathExpr
		}) {
			return false
		}
	}
	return true
}

func migrationDirectionError(source, target identity) error {
	return fmt.Errorf("UID/GID change from %v to %v requires an explicit storage migration using VerifyOnly", source, target)
}

// inspectsClaims reports whether the Pods of a StatefulSet check every file on
// their claims.
func inspectsClaims(st *appsv1.StatefulSet) bool {
	check := findInit(&st.Spec.Template.Spec, permissionCheckName)
	return check != nil && slices.Contains(check.Command, "verify-deep")
}

func oldToken(old *appsv1.StatefulSet) string {
	if old == nil {
		return ""
	}
	return old.Spec.Template.Annotations[migrationAnnotation]
}

// forget drops the records of deleted claims, and reports whether there were any.
// A new claim with the same name has another history. A claim that is being
// deleted keeps its record while the Pod that mounts it can still need the repair.
func (m *volumeMigration) forget(inventory migrationInventory) bool {
	if inventory.all == nil {
		return false
	}
	before := len(m.Volumes)
	maps.DeleteFunc(m.Volumes, func(_ string, r volumeRecord) bool {
		pvc := inventory.all[r.Claim]
		return pvc == nil || pvc.UID != r.UID
	})
	for _, a := range inventory.claims {
		if !a.claim.DeletionTimestamp.IsZero() && !a.scheduled() {
			delete(m.Volumes, a.key())
		}
	}
	return len(m.Volumes) != before
}

// started reports whether the StatefulSet or one of its Pods has the revision of
// the attempt.
func (m *volumeMigration) started(inventory migrationInventory, old *appsv1.StatefulSet) bool {
	return oldToken(old) == m.Attempt.ID || slices.ContainsFunc(inventory.claims, func(a claimAttachment) bool {
		return a.pod != nil && a.pod.Annotations[migrationAnnotation] == m.Attempt.ID
	})
}

// cancel ends an attempt before any of its Pods used a claim. The StatefulSet can
// still have the revision of an earlier attempt, which stays the retired one.
func (m *volumeMigration) cancel(old *appsv1.StatefulSet) {
	if token := oldToken(old); token == "" || token == m.Attempt.ID {
		m.Retired = m.Attempt.ID
	}
	m.Canceled, m.Attempt = m.Attempt, nil
}

// ended reports whether the record knows that an attempt is over.
func (m *volumeMigration) ended(token string) bool {
	return token != "" && (token == m.Retired || (m.Canceled != nil && token == m.Canceled.ID))
}

// enroll adds a claim to the attempt, and decides whether its Pod changes the
// owner of the files. That is for claims whose files the component wrote as root:
// a Pod uses the claim, or the claim was made for this StatefulSet and lost its
// Pod in a scale-down.
func (m *volumeMigration) enroll(a claimAttachment, owner client.Object, old *appsv1.StatefulSet, active bool) {
	if !a.claim.DeletionTimestamp.IsZero() {
		return
	}
	r, found := m.Volumes[a.key()]
	if !found {
		r = a.record(nil)
	}
	r.Repair = false
	if m.Attempt.Mode == migrationAuto && m.Attempt.Target.UID != 0 && a.exclusive {
		if source := m.Attempt.Source; r.Identity == nil && source != nil && source.UID == 0 && a.createdFor(owner, old) {
			r.Identity = source
		}
		r.Repair = r.Identity != nil && r.Identity.UID == 0
	}
	if !active && !r.Repair {
		// The check in the Pod decides when a scale-up mounts the claim.
		return
	}
	r.Attempt, r.Phase, r.Revision, r.PreviousPod = m.Attempt.ID, "Prepared", "", ""
	if a.mountedByPod() {
		r.PreviousPod = a.pod.UID
	}
	m.Attempt.Repair = m.Attempt.Repair || r.Repair
	m.Volumes[a.key()] = r
}

func (m *volumeMigration) observe(inventory migrationInventory, old *appsv1.StatefulSet) {
	if m.Attempt == nil {
		return
	}
	for _, a := range inventory.claims {
		r := m.Volumes[a.key()]
		if r.UID != a.claim.UID || r.Attempt != m.Attempt.ID || r.Phase == "Verified" {
			continue
		}
		if a.verified(r.Attempt, old) {
			r.Phase, r.Revision, r.Identity = "Verified", a.pod.Labels[appsv1.StatefulSetRevisionLabel], &m.Attempt.Target
		} else if a.scheduled() && a.pod.Annotations[migrationAnnotation] == r.Attempt {
			// Kubelet or CSI might already have changed permissions even
			// if the repair init has not appeared in Pod status yet.
			r.Phase = "Scheduled"
		}
		m.Volumes[a.key()] = r
	}
}

func (m *volumeMigration) incomplete(inventory migrationInventory) bool {
	for _, record := range m.Volumes {
		if record.Attempt == m.Attempt.ID && inventory.active(record.Ordinal) && record.Phase != "Verified" {
			return true
		}
	}
	return false
}

func (m *volumeMigration) unchanged(inventory migrationInventory, attempt string) bool {
	current := make(map[string]claimAttachment, len(inventory.claims))
	for _, a := range inventory.claims {
		current[a.key()] = a
	}
	for key, r := range m.Volumes {
		if r.Attempt != attempt || !inventory.active(r.Ordinal) {
			continue
		}
		a, found := current[key]
		if !found || r.UID != a.claim.UID || r.Phase != "Prepared" || r.PreviousPod == "" ||
			!a.mountedByPod() || a.pod.UID != r.PreviousPod || !a.pod.DeletionTimestamp.IsZero() {
			return false
		}
	}
	return true
}

// resume records the claims that joined the attempt after it started: those of a
// scale-up, and those that replaced a deleted one. The Pod has checked them.
func (m *volumeMigration) resume(inventory migrationInventory, old *appsv1.StatefulSet) error {
	for _, a := range inventory.claims {
		r := m.Volumes[a.key()]
		if r.Attempt == m.Attempt.ID {
			if r.Repair && !a.exclusive && r.Phase != "Verified" && inventory.active(a.ordinal) {
				return fmt.Errorf("PVC %s at ordinal %d is also used by a Pod of another workload. Delete that Pod, so that the owner of the files can change", a.claim.Name, a.ordinal)
			}
		} else if a.verified(m.Attempt.ID, old) {
			r = a.record(&m.Attempt.Target)
			r.Attempt, r.Phase, r.Revision = m.Attempt.ID, "Verified", a.pod.Labels[appsv1.StatefulSetRevisionLabel]
			m.Volumes[a.key()] = r
		}
	}
	return nil
}

func (m *volumeMigration) render(cm string) volumePlan {
	return volumePlan{verifyOnly: m.Attempt.Mode == migrationVerifyOnly, deep: true, repair: m.Attempt.Repair, token: m.Attempt.ID, configMap: cm}
}

// PVCMigrationProgress describes observed per-claim migration progress.
type PVCMigrationProgress struct {
	Claim    string    `json:"claim"`
	UID      types.UID `json:"uid"`
	Ordinal  int32     `json:"ordinal"`
	Phase    string    `json:"phase,omitempty"`
	Revision string    `json:"revision,omitempty"`
	Repair   bool      `json:"repair"`
}

// ReadMigrationProgress reads the proposed or existing operator ledger through
// the supplied client. It never reads or mounts PVC contents.
func ReadMigrationProgress(ctx context.Context, c client.Client, cluster client.Object, st *appsv1.StatefulSet) ([]PVCMigrationProgress, error) {
	_, state, err := loadVolumeMigration(ctx, c, cluster, st)
	if err != nil {
		return nil, err
	}
	var result []PVCMigrationProgress
	for _, record := range state.Volumes {
		result = append(result, PVCMigrationProgress{record.Claim, record.UID, record.Ordinal, record.Phase, record.Revision, record.Repair})
	}
	slices.SortFunc(result, func(a, b PVCMigrationProgress) int {
		if a.Ordinal != b.Ordinal {
			if a.Ordinal < b.Ordinal {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Claim, b.Claim)
	})
	return result, nil
}

// MigrationStatus summarizes a PVC permission migration in progress, or the
// Pods that cannot use their claims without one.
type MigrationStatus struct {
	// Migrating is false when no migration is in progress.
	Migrating bool
	// Claims and Verified count the claims of the current attempt within the
	// StatefulSet's ordinals, and those already verified.
	Claims, Verified int
	// Waiting describes the Pods of the migration revision that wait for
	// something that does not resolve by itself, such as an image pull.
	Waiting []string
}

// maxWaitingPods bounds the Pods that a MigrationStatus describes.
const maxWaitingPods = 3

// ReadMigrationStatus reports the migration of the named StatefulSet of the
// cluster. It returns nil when the StatefulSet has neither a migration in
// progress nor a Pod that failed the permission check. It reads only API
// metadata and Pod status, never PVC contents.
func ReadMigrationStatus(ctx context.Context, c client.Client, cluster client.Object, name string) (*MigrationStatus, error) {
	var st appsv1.StatefulSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: cluster.GetNamespace(), Name: name}, &st); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	token := oldToken(&st)
	first, count := statefulOrdinals(&st)
	if count == 0 || (token == "" && findInit(&st.Spec.Template.Spec, permissionCheckName) == nil) ||
		!slices.ContainsFunc(st.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == cluster.GetUID() }) {
		return nil, nil
	}
	status := &MigrationStatus{Migrating: token != ""}
	var state volumeMigration
	if status.Migrating {
		var err error
		if _, state, err = loadVolumeMigration(ctx, c, cluster, &st); err != nil {
			return nil, err
		}
	}
	for _, r := range state.Volumes {
		if r.Attempt == token && r.Ordinal >= first && r.Ordinal-first < count {
			status.Claims++
			if r.Phase == "Verified" {
				status.Verified++
			}
		}
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(st.Namespace)); err != nil {
		return nil, err
	}
	pods.Items = slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return !metav1.IsControlledBy(&pod, &st) || pod.Annotations[migrationAnnotation] != token
	})
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	passed := slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool { return permissionChecked(&pod) })
	stuck, hinted := 0, false
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !status.Migrating && !permissionCheckFailed(pod) {
			continue
		}
		if reason := StuckPodReason(pod); reason != "" {
			if stuck++; stuck <= maxWaitingPods {
				// The first Pod with a failed check says how to resolve it.
				if hint := checkFailureHint(pod, state.Attempt, token, passed); hint != "" && !hinted {
					reason, hinted = reason+hint, true
				}
				status.Waiting = append(status.Waiting, "Pod "+pod.Name+" "+reason)
			}
		}
	}
	if stuck > maxWaitingPods {
		status.Waiting = append(status.Waiting, fmt.Sprintf("%d more Pods", stuck-maxWaitingPods))
	}
	if !status.Migrating && stuck == 0 {
		return nil, nil
	}
	return status, nil
}

func permissionCheckFailed(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.InitContainerStatuses, func(s corev1.ContainerStatus) bool {
		return s.Name == permissionCheckName && InBackOff(s)
	})
}

const crashLoopBackOff = "CrashLoopBackOff"

// InBackOff reports whether a container failed and waits for its next start. Since
// Kubernetes 1.35, its state stays Terminated until that start, or for a minute if
// the start is further away, and only then becomes Waiting.
func InBackOff(s corev1.ContainerStatus) bool {
	if w := s.State.Waiting; w != nil {
		return w.Reason == crashLoopBackOff
	}
	t := s.State.Terminated
	return t != nil && t.ExitCode != 0 && s.RestartCount > 0
}

// checkFailureHint tells how to resolve a permission check that failed in a
// Pod, or returns "". The check names the path and its owner in its log and its
// termination message. passed is set if another Pod passed the same check.
func checkFailureHint(pod *corev1.Pod, attempt *migrationAttempt, token string, passed bool) string {
	if !permissionCheckFailed(pod) {
		return ""
	}
	var user identity
	if attempt != nil && attempt.ID == token {
		user = attempt.Target
	} else if sc := pod.Spec.SecurityContext; token == "" && sc != nil {
		user = identity{UID: ptr.Deref(sc.RunAsUser, 0), GID: ptr.Deref(sc.RunAsGroup, 0)}
	} else {
		return ""
	}
	// The condition joins the Pods with semicolons, so the hint uses none.
	hint := fmt.Sprintf(": %d:%d cannot use some files on the PVCs (see the log of %s). ", user.UID, user.GID, permissionCheckName)
	switch {
	case token != "" && attempt.Mode == migrationVerifyOnly:
		return hint + "Prepare the PVCs again, including the files that the previous Pod wrote after the preparation. The check runs again by itself, or delete the Pod to retry at once"
	case token != "":
		hint += "The repair changes only dedicated PVCs that were made for this cluster, and storage that maps root to another user can refuse it. " +
			"Grant the access, or prepare the PVCs and declare VerifyOnly. The check runs again by itself"
	case passed:
		hint += "Grant the access. The check runs again by itself"
	default:
		// No Pod runs, so FE cannot elect a master, and a changed image alone
		// would not replace its Pods.
		return hint + "Grant the access. The check runs again by itself. If an image that runs as root wrote the files, you can instead delete the cluster, " +
			"which keeps the PVCs, create it again with that image, and change the image when all Pods are ready. The Operator then changes the owner of the files"
	}
	if passed {
		hint += ". If you do not need the data on the PVCs of this Pod, you can instead delete these PVCs and then the Pod"
	}
	return hint
}

// StuckPodReason describes why a Pod that is not Ready cannot start without a
// change, or returns "" when it is Ready or still starting normally.
func StuckPodReason(pod *corev1.Pod) string {
	if slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	}) || !pod.DeletionTimestamp.IsZero() {
		return ""
	}
	if message, ok := unschedulable(pod); ok {
		if message == "" {
			return "is unschedulable"
		}
		return "is unschedulable: " + message
	}
	for _, statuses := range []struct {
		kind string
		list []corev1.ContainerStatus
	}{{"init container", pod.Status.InitContainerStatuses}, {"container", pod.Status.ContainerStatuses}} {
		for _, s := range statuses.list {
			reason := ""
			if InBackOff(s) {
				reason = crashLoopBackOff
			} else if s.State.Waiting != nil {
				reason = s.State.Waiting.Reason
			}
			if stuckWaiting(reason) {
				return fmt.Sprintf("%s %s is waiting (%s)", statuses.kind, s.Name, reason)
			}
		}
	}
	return ""
}
