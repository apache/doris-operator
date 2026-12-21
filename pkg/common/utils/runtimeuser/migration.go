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
	"slices"
	"strconv"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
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
		if !metav1.IsControlledBy(cm, owner) {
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
	if cm.Data[volumePlanKey] == string(raw) && cm.Data[repairPlanKey] == repair.String() {
		return nil
	}
	cm.Data = map[string]string{volumePlanKey: string(raw), repairPlanKey: repair.String()}
	if cm.ResourceVersion == "" {
		if err := controllerutil.SetControllerReference(owner, cm, c.Scheme()); err != nil {
			return err
		}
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
	state.observe(inventory, old)
	// release runs once the ledger holds the state in memory, so that its
	// repair plan no longer lists the claims whose protection it removes.
	var replaced string
	release := func() { releaseEndedProtection(ctx, c, cm.Name, state, replaced, inventory) }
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
		if !state.unchanged(inventory, canceled.ID) {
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
	if continuing {
		if old != nil {
			before := inventory
			before.first, before.count = statefulOrdinals(old)
			if state.incomplete(before) && (before.first != inventory.first || before.count != inventory.count ||
				!sameMigrationMounts(old, mounts)) {
				return plan, fmt.Errorf("finish the existing PVC migration before changing replicas or persistent mounts")
			}
		}
		if err := state.resume(inventory, old); err != nil {
			return plan, err
		}
		plan = state.render(cm.Name, inventory)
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
			state.Retired, state.Canceled, state.Attempt = active.ID, active, nil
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
	if request.mode == migrationAuto && source != nil && *source != target && (source.UID != 0 || target.UID == 0) {
		return plan, migrationDirectionError(*source, target)
	}
	unchanged := old != nil && source != nil && *source == target && sourceImage == targetImage && request.mode == migrationAuto
	fresh, bootstrapChanged := state.reserveBootstrap(owner, old, st, inventory, mounts, targetImage, target, old == nil || unchanged)
	var changing, unknown, recorded bool
	for _, a := range inventory.claims {
		r := state.Volumes[a.key()]
		if r.UID != "" && r.UID != a.claim.UID && (active == nil || r.Attempt != active.ID) {
			// The recorded claim was deleted and a new claim took its name
			// outside any migration in progress, so the record is stale.
			r = volumeRecord{}
		}
		if !inventory.active(a.ordinal) && (r.UID != a.claim.UID || r.Identity == nil) {
			// A claim retained after a scale-down is not mounted by this
			// template. It is checked when a scale-up mounts it again.
			continue
		}
		if fresh[a.claim.Name] || (unchanged && r.UID == "" && unboundClaim(a.claim)) {
			continue
		}
		if a.claim.UID == "" || !a.claim.DeletionTimestamp.IsZero() {
			return plan, fmt.Errorf("PVC %s at ordinal %d is terminating or has no UID", a.claim.Name, a.ordinal)
		}
		if r.UID == a.claim.UID && r.Identity != nil {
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
		} else if a.mountedByPod() && a.pod.Spec.NodeName != "" && source != nil && (old.Status.UpdateRevision == "" ||
			a.pod.Labels[appsv1.StatefulSetRevisionLabel] == old.Status.UpdateRevision) && (r.UID == "" || r.UID == a.claim.UID) {
			state.Volumes[a.key()] = volumeRecord{UID: a.claim.UID, Claim: a.claim.Name, Ordinal: a.ordinal, Volume: a.mount.Name, Identity: source}
			changing, recorded = changing || *source != target, true
		} else {
			first, count := int32(0), int32(0)
			if unchanged {
				first, count = statefulOrdinals(old)
			}
			if r.UID == "" && unchanged && a.ordinal >= first && a.ordinal-first < count {
				// A resize or config reconcile of the same workload does
				// not need to infer ownership of a Pod that is still starting.
				continue
			}
			if request.mode == migrationAuto && target.UID == 0 {
				// A root main container keeps its default capabilities and can
				// use files of any owner, and Auto adds no permission check for
				// root, so an unknown claim needs neither repair nor verification.
				continue
			}
			unknown = true
			if a.dedicated && request.mode == migrationAuto {
				return plan, fmt.Errorf("PVC %s UID %s at ordinal %d has no verified history; confirm its contents and use VerifyOnly with source and target", a.claim.Name, a.claim.UID, a.ordinal)
			}
		}
	}
	changing = changing || (source != nil && *source != target && len(inventory.claims) > 0)
	if request.mode == migrationVerifyOnly && (changing || unknown) && request.source == nil {
		return plan, fmt.Errorf("volumePermissionMigration VerifyOnly requires source and target for existing PVCs with changing or unverified identity")
	}

	if !changing && !unknown && request.mode == migrationAuto {
		// Record claims that a scale-up created and the current revision now
		// mounts, so that a later scale-down and scale-up can reuse them.
		if active != nil || bootstrapChanged || staleRoot || recorded {
			// Preserve per-PVC history after the repair initializer is retired.
			if active != nil {
				state.Retired, state.Attempt = active.ID, nil
			}
			if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
				return plan, fmt.Errorf("retire completed PVC repair: %w", err)
			}
		}
		release()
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
	if old != nil && changing && (ptr.Deref(old.Spec.Replicas, 1) != ptr.Deref(st.Spec.Replicas, 1) ||
		!sameMigrationMounts(old, mounts)) {
		return plan, fmt.Errorf("apply replica and persistent mount changes separately from PVC identity migration")
	}
	previousToken := state.Retired
	if active != nil {
		previousToken, replaced = active.ID, active.ID
	}
	key := fmt.Sprintf("%s/%s/%s/%s/%v/%v/%s", owner.GetUID(), st.Name, previousToken, request.mode, source, target, targetImage)
	sum := sha256.Sum256([]byte(key))
	attempt := &migrationAttempt{ID: fmt.Sprintf("%x", sum[:16]), Mode: request.mode, Source: source,
		Target: target, SourceImage: sourceImage, TargetImage: targetImage}
	state.Attempt, state.Canceled = attempt, nil
	for _, a := range inventory.claims {
		r := state.Volumes[a.key()]
		if r.UID != a.claim.UID {
			r = volumeRecord{UID: a.claim.UID, Claim: a.claim.Name, Ordinal: a.ordinal, Volume: a.mount.Name}
		}
		r.Attempt, r.Phase, r.Revision, r.PreviousPod = attempt.ID, "Prepared", "", ""
		if a.mountedByPod() {
			r.PreviousPod = a.pod.UID
		}
		r.Repair = request.mode == migrationAuto && a.exclusive && r.Identity != nil && r.Identity.UID == 0 && target.UID != 0
		if !r.Repair && r.Identity != nil && *r.Identity != target && request.mode == migrationAuto && a.exclusive {
			return plan, fmt.Errorf("PVC %s at ordinal %d has an unsupported automatic repair direction", a.claim.Name, a.ordinal)
		}
		state.Volumes[a.key()] = r
	}
	plan = state.render(cm.Name, inventory)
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
// returns before migration planning, where the same restore cancels an
// unstarted attempt for components with a recorded identity. Repeat that
// check here: the StatefulSet never received the attempt's revision, and each
// affected ordinal still runs the Pod recorded when the attempt was planned,
// so no PVC was mounted by the new revision. Otherwise keep the attempt for an
// explicit reverse VerifyOnly declaration.
func cancelUnstartedMigration(ctx context.Context, c client.Client, owner client.Object, st, old *appsv1.StatefulSet, main *corev1.Container, sourceImage string) error {
	cm, state, err := loadVolumeMigration(ctx, c, owner, st)
	if err != nil || state.Attempt == nil {
		return err
	}
	active := state.Attempt
	if oldToken(old) == active.ID || active.SourceImage != sourceImage {
		return nil
	}
	inventory, err := inventoryVolumes(ctx, c, st, old, writableVolumeMounts(st, main))
	if err != nil {
		return err
	}
	if state.Volumes == nil {
		state.Volumes = make(map[string]volumeRecord)
	}
	state.observe(inventory, old)
	if !state.unchanged(inventory, active.ID) {
		return nil
	}
	state.Retired, state.Canceled, state.Attempt = active.ID, active, nil
	if err := saveVolumeMigration(ctx, c, owner, cm, state, inventory); err != nil {
		return fmt.Errorf("cancel unstarted PVC migration: %w", err)
	}
	releaseEndedProtection(ctx, c, cm.Name, state, "", inventory)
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

func oldToken(old *appsv1.StatefulSet) string {
	if old == nil {
		return ""
	}
	return old.Spec.Template.Annotations[migrationAnnotation]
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
		} else if a.mountedByPod() && a.pod.Annotations[migrationAnnotation] == r.Attempt && a.pod.Spec.NodeName != "" {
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

func (m *volumeMigration) resume(inventory migrationInventory, old *appsv1.StatefulSet) error {
	current := make(map[string]claimAttachment, len(inventory.claims))
	for _, a := range inventory.claims {
		current[a.key()] = a
		r := m.Volumes[a.key()]
		if r.Attempt == m.Attempt.ID && (r.UID != a.claim.UID || !a.claim.DeletionTimestamp.IsZero() || (r.Repair && !a.exclusive)) {
			return fmt.Errorf("PVC %s at ordinal %d was replaced, is terminating, or lost exclusive use; verify its history before continuing", a.claim.Name, a.ordinal)
		}
		if r.UID != "" && r.UID != a.claim.UID {
			return fmt.Errorf("PVC %s at ordinal %d replaced the recorded claim; verify the new PVC before continuing", a.claim.Name, a.ordinal)
		}
		if old != nil && r.UID == "" && a.dedicated && inventory.active(a.ordinal) {
			first, count := statefulOrdinals(old)
			if a.ordinal < first || a.ordinal-first >= count {
				return fmt.Errorf("retained PVC %s at ordinal %d has unknown identity; verify it before scaling up", a.claim.Name, a.ordinal)
			}
		}
		if r.Attempt != m.Attempt.ID && a.verified(m.Attempt.ID, old) {
			m.Volumes[a.key()] = volumeRecord{UID: a.claim.UID, Claim: a.claim.Name, Ordinal: a.ordinal, Volume: a.mount.Name,
				Identity: &m.Attempt.Target, Attempt: m.Attempt.ID, Phase: "Verified", Revision: a.pod.Labels[appsv1.StatefulSetRevisionLabel]}
		}
	}
	for key, r := range m.Volumes {
		if _, found := current[key]; !found && r.Attempt == m.Attempt.ID && inventory.active(r.Ordinal) {
			return fmt.Errorf("PVC %s UID %s at ordinal %d is missing during migration", r.Claim, r.UID, r.Ordinal)
		}
	}
	return nil
}

func (m *volumeMigration) render(cm string, inventory migrationInventory) volumePlan {
	plan := volumePlan{verifyOnly: m.Attempt.Mode == migrationVerifyOnly, deep: true, token: m.Attempt.ID, configMap: cm}
	for _, a := range inventory.claims {
		r := m.Volumes[a.key()]
		// Keep the template stable as Pods finish. The ConfigMap omits
		// completed ordinals from the actual repair instructions.
		if r.Repair && r.Attempt == m.Attempt.ID && inventory.active(r.Ordinal) {
			plan.repair = true
			break
		}
	}
	return plan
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

// MigrationStatus summarizes a PVC permission migration in progress.
type MigrationStatus struct {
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
// cluster. It returns nil when the StatefulSet has no migration in progress.
// It reads only API metadata and Pod status, never PVC contents.
func ReadMigrationStatus(ctx context.Context, c client.Client, cluster client.Object, name string) (*MigrationStatus, error) {
	var st appsv1.StatefulSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: cluster.GetNamespace(), Name: name}, &st); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	token := st.Spec.Template.Annotations[migrationAnnotation]
	if token == "" || !slices.ContainsFunc(st.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == cluster.GetUID() }) {
		return nil, nil
	}
	_, state, err := loadVolumeMigration(ctx, c, cluster, &st)
	if err != nil {
		return nil, err
	}
	status := &MigrationStatus{}
	first, count := statefulOrdinals(&st)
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
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	stuck, hinted := 0, false
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, &st) || pod.Annotations[migrationAnnotation] != token {
			continue
		}
		if reason := stuckPodReason(pod); reason != "" {
			if stuck++; stuck <= maxWaitingPods {
				// The first Pod with a failed check says how to resolve it.
				if hint := checkFailureHint(pod, state.Attempt, token); hint != "" && !hinted {
					reason, hinted = reason+hint, true
				}
				status.Waiting = append(status.Waiting, "Pod "+pod.Name+" "+reason)
			}
		}
	}
	if stuck > maxWaitingPods {
		status.Waiting = append(status.Waiting, fmt.Sprintf("%d more Pods", stuck-maxWaitingPods))
	}
	return status, nil
}

// checkFailureHint tells how to resolve a permission check that failed in a
// Pod of the attempt, or returns "". The check names the path and its owner
// in its log and its termination message.
func checkFailureHint(pod *corev1.Pod, attempt *migrationAttempt, token string) string {
	if attempt == nil || attempt.ID != token || !slices.ContainsFunc(pod.Status.InitContainerStatuses, func(s corev1.ContainerStatus) bool {
		return s.Name == permissionCheckName && s.State.Waiting != nil && s.State.Waiting.Reason == "CrashLoopBackOff"
	}) {
		return ""
	}
	// The condition joins the Pods with semicolons, so the hint uses none.
	user := fmt.Sprintf("%d:%d", attempt.Target.UID, attempt.Target.GID)
	if attempt.Mode == migrationVerifyOnly {
		return fmt.Sprintf(": %s cannot use some files on the PVCs (see the log of %s). Prepare the PVCs again, including the files that the previous Pod wrote after the preparation. The check runs again by itself, or delete the Pod to retry at once",
			user, permissionCheckName)
	}
	return fmt.Sprintf(": %s cannot use some files on the PVCs (see the log of %s). The repair changes only dedicated PVCs, and storage that maps root to another user can refuse it. Grant the access, or prepare the PVCs and declare VerifyOnly. The check runs again by itself",
		user, permissionCheckName)
}

// stuckPodReason describes why a Pod that is not Ready cannot start without a
// change, or returns "" when it is Ready or still starting normally.
func stuckPodReason(pod *corev1.Pod) string {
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
			if w := s.State.Waiting; w != nil && stuckWaiting(w.Reason) {
				return fmt.Sprintf("%s %s is waiting (%s)", statuses.kind, s.Name, w.Reason)
			}
		}
	}
	return ""
}
