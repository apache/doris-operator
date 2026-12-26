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
	_ "embed"
	"encoding/json"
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
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const initResourcesAnnotation = "doris.apache.org/default-system-init-resources"
const userAnnotation = "doris.apache.org/runtime-user"
const identityRequestAnnotation = "doris.apache.org/runtime-user-request"
const requestedImageAnnotation = "doris.apache.org/requested-image"
const migrationAnnotation = "doris.apache.org/root-volume-migration"

//go:embed permissions.sh
var permissionScript string

func mainIndex(p *corev1.PodSpec) int {
	for i, c := range p.Containers {
		switch c.Name {
		case "fe", "be", "compute", "metaservice", "cn", "broker":
			return i
		}
	}
	return -1
}

// IdentityEvidence describes the numeric identity and how preparation obtained it.
type IdentityEvidence struct {
	UID    int64  `json:"uid"`
	GID    int64  `json:"gid"`
	Origin string `json:"origin"`
}

// IdentityObserver receives the account evidence when rendering a preview.
type IdentityObserver interface {
	ObserveIdentities(source, target *IdentityEvidence)
}

// ReminderObserver receives the reminders when rendering a preview.
type ReminderObserver interface {
	ObserveReminder(message string)
}

type BackendPolicy struct {
	DefaultSystemInitResources *corev1.ResourceRequirements
	SystemInitMode             *string
	SkipDefaultSystemInit      bool
	// WorkloadGroup requests Workload Group CPU control. The resolved identity
	// selects the mechanism: a privileged main container for root, or the CPU
	// helper sidecar for a non-root process.
	WorkloadGroup bool
	// IgnorePrivileged lets a non-root main container request privileged: true,
	// which it does not get. Earlier Operators wrote it into the compute groups
	// of the custom resource that enabled Workload Group.
	IgnorePrivileged     bool
	SystemInitialization *dorisv1.SystemInitialization
	Config               map[string]interface{}
	// Recorder receives reminders about settings that the template follows
	// only after a later change. It can be nil.
	Recorder record.EventRecorder
}

// MatchesRequestedImage also recognizes a tag retained in the template
// annotation when its running image was pinned for PVC migration.
func MatchesRequestedImage(st *appsv1.StatefulSet, actual, requested string) bool {
	return actual == requested ||
		(requested != "" && pullableImage(actual) != "" && st.Spec.Template.Annotations[requestedImageAnnotation] == requested)
}

// Apply the budget after selecting or adopting the initializer, before migration
// admission. Legacy adoption copies the live container, so remember which budgets
// we set. Removing the field must not erase an unmanaged legacy budget.
func setDefaultInitResources(st, old *appsv1.StatefulSet, resources *corev1.ResourceRequirements) {
	managed := old.Spec.Template.Annotations[initResourcesAnnotation] == "true"
	if resources == nil && !managed {
		return
	}
	template := &st.Spec.Template
	for i := range template.Spec.InitContainers {
		init := &template.Spec.InitContainers[i]
		if init.Name != resource.DefaultSystemInitContainerName {
			continue
		}
		template.Annotations = maps.Clone(template.Annotations)
		if template.Annotations == nil {
			template.Annotations = make(map[string]string)
		}
		// Updates preserve omitted annotation keys, so clear the marker explicitly.
		template.Annotations[initResourcesAnnotation] = strconv.FormatBool(resources != nil)
		init.Resources = corev1.ResourceRequirements{}
		if resources != nil {
			resources.DeepCopyInto(&init.Resources)
		}
		return
	}
}

// Prepare resolves the workload identity before constructing the migration inits.
func Prepare(ctx context.Context, c client.Client, recorder record.EventRecorder, owner client.Object, st *appsv1.StatefulSet, init *dorisv1.SystemInitialization, migration *dorisv1.VolumePermissionMigration) error {
	return prepare(ctx, c, recorder, owner, st, nil, init, migration)
}

func PrepareBackend(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet, policy BackendPolicy, migration *dorisv1.VolumePermissionMigration) error {
	return prepare(ctx, c, policy.Recorder, owner, st, &policy, policy.SystemInitialization, migration)
}

// Remind records a Warning event about a workload. A preview shows it instead.
func Remind(c client.Client, recorder record.EventRecorder, owner client.Object, workload, reason, message string) {
	message = workload + " " + message
	if observer, ok := c.(ReminderObserver); ok {
		observer.ObserveReminder(message)
	}
	if recorder != nil {
		recorder.Event(owner, corev1.EventTypeWarning, reason, message)
	}
}

func prepare(ctx context.Context, c client.Client, recorder record.EventRecorder, owner client.Object, st *appsv1.StatefulSet, backend *BackendPolicy, init *dorisv1.SystemInitialization, migration *dorisv1.VolumePermissionMigration) (result error) {
	remind := func(reason, format string, args ...any) {
		Remind(c, recorder, owner, st.Name, reason, fmt.Sprintf(format, args...))
	}
	request, err := readMigrationRequest(migration)
	if err != nil {
		return migrationError(st, err)
	}
	p := &st.Spec.Template.Spec
	i := mainIndex(p)
	if i < 0 {
		return nil
	}
	main := &p.Containers[i]
	configured := configuredIdentity(p, *main)
	if ptr.Deref(configured.RunAsNonRoot, false) && configured.RunAsUser != nil && *configured.RunAsUser == 0 {
		return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("runAsNonRoot conflicts with UID 0"))
	}
	if backend != nil {
		if err := resource.ValidateBESystemInitMode(backend.SystemInitMode, backend.SkipDefaultSystemInit); err != nil {
			return condition.Block(condition.ReasonInvalidConfiguration, err)
		}
	}
	requestedImage := main.Image
	requestedIdentity := identityRequest(configured)
	var old appsv1.StatefulSet
	err = c.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &old)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	defer func() {
		if result != nil {
			return
		}
		if backend != nil {
			if unknown := resource.UnknownBEShutdownSettings(backend.Config); len(unknown) != 0 {
				remind("ShutdownWaitUnknown", "finds no number for %s in be.conf, for example because an environment variable supplies it, and assumes the default. If BE waits longer, write the number of seconds in be.conf.", strings.Join(unknown, " and "))
			}
		}
		if resource.RolloutPaused(&old) {
			remind("RolloutPaused", "keeps an update that was halted by hand: %d of %d Pods run the new template. The next change of the template replaces all Pods. "+
				"To finish this update instead, set the update strategy of the StatefulSet to RollingUpdate without a partition.", old.Status.UpdatedReplicas, old.Status.Replicas)
		}
		if kept := resource.KeptSettings(&old); len(kept) != 0 {
			remind("PodSettingsKept", "keeps Pod settings of an earlier Operator release that differ from the cluster: %s. The next change of the Pod template updates them.", strings.Join(kept, ", "))
		}
	}()

	// Pod admission checks the referenced class. A StatefulSet update alone
	// can succeed even when none of its replacement Pods can be admitted.
	if p.PriorityClassName != "" && p.PriorityClassName != old.Spec.Template.Spec.PriorityClassName {
		if checkErr := AdmitPriorityClass(ctx, c, owner, &old, st); checkErr != nil {
			return checkErr
		}
	}

	var previous *corev1.Container
	var oldConfig corev1.SecurityContext
	var recorded *identity
	var sameImage, hasDefaultInit bool
	if err == nil {
		if err := k8s.ValidateResourceOwnership(st, &old); err != nil {
			return err
		}
		oldPod := &old.Spec.Template.Spec
		j := mainIndex(oldPod)
		if j < 0 || oldPod.Containers[j].Name != main.Name {
			return fmt.Errorf("cannot identify the previous %s container in StatefulSet %s", main.Name, st.Name)
		}
		previous = &oldPod.Containers[j]
		sameImage = MatchesRequestedImage(&old, previous.Image, requestedImage)
		hasDefaultInit = findInit(oldPod, resource.DefaultSystemInitContainerName) != nil
		if sameImage && keepLegacyInit(p, oldPod, init) {
			remind("InitImageChangePending", "still runs its systemInitialization command in %s, the default image of earlier Operator releases. "+
				"The next image change moves it to the component image. Set systemInitialization.initImage if the command needs another image.", resource.LegacyInitImage)
		}
		oldConfig = configuredIdentity(oldPod, *previous)
		if raw := old.Spec.Template.Annotations[userAnnotation]; raw != "" && oldConfig.RunAsUser != nil && oldConfig.RunAsGroup != nil {
			id, err := parseIdentity(raw)
			if err != nil {
				return fmt.Errorf("invalid recorded runtime identity: %w", err)
			}
			if *oldConfig.RunAsUser != id.UID || *oldConfig.RunAsGroup != id.GID {
				return fmt.Errorf("recorded runtime identity conflicts with the StatefulSet template")
			}
			recorded = &id
		} else if request.mode == migrationAuto && oldToken(&old) == "" && sameImage &&
			requestedIdentity == identityRequest(oldConfig) && adoptLegacy(p, main, oldPod, previous, backend, init) {
			if backend != nil {
				setDefaultInitResources(st, &old, backend.DefaultSystemInitResources)
				if backend.WorkloadGroup && (ptr.Deref(configured.RunAsUser, 0) != 0 || ptr.Deref(configured.RunAsNonRoot, false)) {
					remind("WorkloadGroupPending", "keeps the template of an earlier Operator release, in which enableWorkloadGroup does not limit the CPU of a non-root process. "+
						"The next image change adds the sidecar that applies the limit. %s.", HelperRequirement)
				}
			}
			if len(st.Spec.VolumeClaimTemplates) != 0 {
				sourceImage := previous.Image
				if requested := old.Spec.Template.Annotations[requestedImageAnnotation]; requested != "" {
					sourceImage = requested
				}
				if err := cancelUnstartedMigration(ctx, c, owner, st, &old, main, sourceImage); err != nil {
					return err
				}
				return retireAdoptedBootstrap(ctx, c, owner, &old)
			}
			return nil
		}
	}
	if sameImage && old.Spec.Template.Annotations[requestedImageAnnotation] != "" && pullableImage(previous.Image) != "" {
		main.Image = previous.Image
	}
	var target resolvedIdentity
	targetOrigin := "image probe"
	// If a rollout was halted before its first Pod, the old Pods run another image.
	unstarted := resource.RolloutPaused(&old) && old.Status.UpdatedReplicas == 0
	sameLegacyIdentity := sameImage && !unstarted && recorded == nil && requestedIdentity == identityRequest(oldConfig)
	if sameImage && recorded != nil && old.Spec.Template.Annotations[identityRequestAnnotation] == requestedIdentity {
		target.identity = *recorded
		targetOrigin = "recorded runtime identity"
	} else {
		if configured.RunAsUser != nil && configured.RunAsGroup != nil {
			targetOrigin = "container and Pod security context"
		}
		probeContainer := *main
		if sameLegacyIdentity && request.source == nil && (oldConfig.RunAsUser == nil || oldConfig.RunAsGroup == nil) {
			probeContainer.Image, err = previousImage(ctx, c, &old, *previous)
			if err != nil {
				return fmt.Errorf("existing runtime identity for %s: %w", previous.Image, err)
			}
		}
		target, err = resolve(ctx, c, owner, p, probeContainer)
		if err != nil {
			if rejectedByAPI(err) {
				err = fmt.Errorf("%w; declare runAsUser and runAsGroup to skip the image identity probe, or set Pod-level runAsNonRoot: true for a non-root image", err)
			}
			return fmt.Errorf("target runtime identity for %s: %w", requestedImage, err)
		}
	}

	var source *identity
	var oldState *appsv1.StatefulSet
	var sourceImage, sourceOrigin string
	if previous != nil {
		oldState = &old
		sourceImage = previous.Image
		if requested := old.Spec.Template.Annotations[requestedImageAnnotation]; requested != "" {
			sourceImage = requested
		}
		switch {
		case recorded != nil:
			source = recorded
			sourceOrigin = "recorded StatefulSet identity"
		case oldConfig.RunAsUser != nil && oldConfig.RunAsGroup != nil:
			source = &identity{*oldConfig.RunAsUser, *oldConfig.RunAsGroup}
			sourceOrigin = "existing StatefulSet security context"
		case request.source != nil:
			if ptr.Deref(oldConfig.RunAsUser, request.source.UID) != request.source.UID ||
				ptr.Deref(oldConfig.RunAsGroup, request.source.GID) != request.source.GID ||
				(ptr.Deref(oldConfig.RunAsNonRoot, false) && request.source.UID == 0) {
				return migrationError(st, fmt.Errorf("volumePermissionMigration.source conflicts with the previous StatefulSet runtime identity"))
			}
			source = request.source
			sourceOrigin = "declared migration source"
		case sameLegacyIdentity:
			source = &target.identity
			sourceOrigin = "unchanged image and identity"
		default:
			sourceContainer := *previous
			sourceContainer.Image, err = previousImage(ctx, c, &old, *previous)
			if err != nil {
				return fmt.Errorf("source runtime identity for %s: %w; use VerifyOnly with a confirmed source when the old image cannot be identified", previous.Image, err)
			}
			resolved, err := resolve(ctx, c, owner, &old.Spec.Template.Spec, sourceContainer)
			if err != nil && probeStuck(err) {
				return fmt.Errorf("source runtime identity for %s: %w; use VerifyOnly with a confirmed source when the old image cannot be identified", previous.Image, err)
			} else if err != nil {
				return fmt.Errorf("source runtime identity for %s: %w", previous.Image, err)
			}
			source = &resolved.identity
			sourceOrigin = "existing image digest probe"
		}
	}
	if observer, ok := c.(IdentityObserver); ok {
		var from *IdentityEvidence
		if source != nil {
			from = &IdentityEvidence{source.UID, source.GID, sourceOrigin}
		}
		observer.ObserveIdentities(from, &IdentityEvidence{target.UID, target.GID, targetOrigin})
	}
	if request.mode == migrationAuto && source != nil && source.UID == 0 && target.UID != 0 &&
		(configured.RunAsUser == nil || configured.RunAsGroup == nil) && pullableImage(main.Image) == "" {
		if target.image == "" {
			return migrationError(st, fmt.Errorf("target image %s has no pullable digest for PVC migration", requestedImage))
		}
		main.Image = target.image
	}
	if backend != nil {
		// The node initializer uses the same policy as Preflight. Apply it after
		// image identity resolution, including when only the image supplies a UID.
		if _, err := resource.ApplyBESystemInitForUser(p, i, target.UID, backend.SystemInitMode, backend.SkipDefaultSystemInit, hasDefaultInit, backend.Config); err != nil {
			return condition.Block(condition.ReasonInvalidConfiguration, err)
		}
		if hasDefaultInit && target.UID != 0 && backend.SystemInitMode == nil && !backend.SkipDefaultSystemInit &&
			(recorded == nil || *recorded != target.identity) {
			remind("DefaultInitKept", "runs as non-root UID %d and keeps the privileged %s container, which sets vm.max_map_count and turns swap off on the node. "+
				"To remove it, make both settings permanent on every node and set systemInitMode: NodePrepared.", target.UID, resource.DefaultSystemInitContainerName)
		}
		setDefaultInitResources(st, &old, backend.DefaultSystemInitResources)
		// A non-root process gets Workload Group CPU control from the helper
		// that AttachHelper adds after the configuration initializers.
		if backend.WorkloadGroup && target.UID == 0 {
			enableLegacyWorkloadGroup(main)
		}
	}
	plan, err := planVolumeMigration(ctx, c, owner, st, oldState, main, request, source, target.identity, sourceImage, requestedImage)
	if err != nil {
		return migrationError(st, err)
	}
	// publish completes a rendered template. A plan that publishes its
	// migration attempt for the first time records the attempt and protects
	// its PVCs only after the Pods of the new revision pass admission.
	publish := func(err error) error {
		if err != nil || plan.record == nil {
			return err
		}
		// The Pods of the new revision also carry the Workload Group helper
		// that is attached after preparation.
		revision := st
		if backend != nil && backend.WorkloadGroup {
			revision = st.DeepCopy()
			if attachHelper(revision, true) != nil {
				// AttachHelper reports the configuration error.
				revision = st
			}
		}
		if err := admitMigration(ctx, c, owner, oldState, revision, target.identity, plan); err != nil {
			return err
		}
		if err := plan.record(ctx); err != nil {
			return migrationError(st, err)
		}
		return nil
	}
	if st.Spec.Template.Annotations == nil {
		st.Spec.Template.Annotations = map[string]string{}
	}
	if plan.token != "" || oldToken(oldState) != "" {
		// StatefulSet updates preserve omitted annotation keys.
		st.Spec.Template.Annotations[migrationAnnotation] = plan.token
	}
	if target.UID != 0 || (configured.RunAsUser != nil && configured.RunAsGroup != nil) || plan.verifyOnly {
		raw, _ := json.Marshal(target.identity)
		st.Spec.Template.Annotations[userAnnotation] = string(raw)
		st.Spec.Template.Annotations[identityRequestAnnotation] = requestedIdentity
	}
	if main.Image != requestedImage {
		st.Spec.Template.Annotations[requestedImageAnnotation] = requestedImage
	} else if old.Spec.Template.Annotations[requestedImageAnnotation] != "" {
		st.Spec.Template.Annotations[requestedImageAnnotation] = ""
	}
	if target.UID == 0 && !plan.verifyOnly {
		return publish(nil)
	}
	if target.UID == 0 {
		if main.SecurityContext == nil {
			main.SecurityContext = &corev1.SecurityContext{}
		} else {
			main.SecurityContext = main.SecurityContext.DeepCopy()
		}
		main.SecurityContext.RunAsUser = ptr.To(target.UID)
		main.SecurityContext.RunAsGroup = ptr.To(target.GID)
		return publish(addPermissionContainers(st, main, target.identity, plan))
	}
	if p.SecurityContext == nil {
		p.SecurityContext = &corev1.PodSecurityContext{}
	} else {
		p.SecurityContext = p.SecurityContext.DeepCopy()
	}
	p.SecurityContext.RunAsUser = ptr.To(target.UID)
	p.SecurityContext.RunAsGroup = ptr.To(target.GID)
	p.SecurityContext.RunAsNonRoot = ptr.To(target.UID != 0)
	p.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	externalClaim := false
	for _, volume := range p.Volumes {
		if volume.PersistentVolumeClaim != nil && !templateClaim(st, volume.Name) {
			externalClaim = true
			break
		}
	}
	// Automatic fsGroup must not recursively change group ownership of shared
	// external claims. Explicit user-provided fsGroup remains their choice.
	if !externalClaim && !plan.verifyOnly && !plan.deep && p.SecurityContext.FSGroup == nil {
		p.SecurityContext.FSGroup = ptr.To(target.GID)
		p.SecurityContext.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeOnRootMismatch)
	}
	sc := main.SecurityContext.DeepCopy()
	if sc == nil {
		sc = &corev1.SecurityContext{}
	}
	if ptr.Deref(sc.Privileged, false) {
		if backend == nil || !backend.IgnorePrivileged {
			return condition.Block(condition.ReasonInvalidConfiguration,
				fmt.Errorf("a non-root Doris main container must not be privileged; enableWorkloadGroup provides CPU control through the helper"))
		}
		remind("PrivilegedIgnored", "runs as non-root UID %d, so containerSecurityContext.privileged: true is ignored. "+
			"Earlier Operator releases wrote it into compute groups with enableWorkloadGroup. Remove it from the custom resource.", target.UID)
	}
	sc.RunAsUser = ptr.To(target.UID)
	sc.RunAsGroup = ptr.To(target.GID)
	sc.RunAsNonRoot = ptr.To(target.UID != 0)
	sc.Privileged = ptr.To(false)
	sc.AllowPrivilegeEscalation = ptr.To(false)
	sc.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	main.SecurityContext = sc
	if backend != nil {
		setEnv(main, resource.ENABLE_WORKLOAD_GROUP, "false")
	}
	return publish(addPermissionContainers(st, main, target.identity, plan))
}

func addPermissionContainers(st *appsv1.StatefulSet, main *corev1.Container, target identity, plan volumePlan) error {
	p := &st.Spec.Template.Spec
	mounts := writableVolumeMounts(st, main)
	if len(mounts) == 0 {
		return nil
	}
	checkContext := &corev1.SecurityContext{
		RunAsUser: ptr.To(target.UID), RunAsGroup: ptr.To(target.GID), RunAsNonRoot: ptr.To(target.UID != 0),
		Privileged: ptr.To(false), AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	mode := "verify"
	if plan.deep {
		mode = "verify-deep"
	}
	// The termination message of a failed init names the path and its owner
	// in the Pod status.
	check := corev1.Container{Name: permissionCheckName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
		Command:         []string{"/bin/bash", "-ec", shellCommand(permissionScript), "permissions", mode},
		SecurityContext: checkContext, VolumeMounts: mounts, Resources: main.Resources,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError}
	for _, mount := range mounts {
		check.Command = append(check.Command, mount.MountPath)
	}
	init := []corev1.Container{check}
	if plan.repair {
		for _, volume := range p.Volumes {
			if volume.Name == volumePlanVolume {
				return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("volume name %s is reserved for PVC migration", volume.Name))
			}
		}
		p.Volumes = append(p.Volumes, corev1.Volume{Name: volumePlanVolume, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: plan.configMap},
				Items: []corev1.KeyToPath{{Key: repairPlanKey, Path: repairPlanKey}}},
		}})
		repair := corev1.Container{Name: permissionRepairName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
			Command: []string{"/bin/bash", "-ec", shellCommand(permissionScript), "permissions", "repair-planned",
				strconv.FormatInt(target.UID, 10), strconv.FormatInt(target.GID, 10), plan.token, volumePlanMount + "/" + repairPlanKey},
			Env: []corev1.EnvVar{{Name: "DORIS_MIGRATION_POD", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			}}},
			VolumeMounts:             []corev1.VolumeMount{{Name: volumePlanVolume, MountPath: volumePlanMount, ReadOnly: true}},
			Resources:                main.Resources,
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0)),
				RunAsNonRoot: ptr.To(false), Privileged: ptr.To(false), AllowPrivilegeEscalation: ptr.To(false),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"CHOWN", "FOWNER", "DAC_OVERRIDE"}}},
		}
		for _, mount := range mounts {
			if templateClaim(st, mount.Name) && mount.SubPath == "" && mount.SubPathExpr == "" {
				repair.VolumeMounts = append(repair.VolumeMounts, mount)
				repair.Command = append(repair.Command, mount.Name, mount.MountPath)
			}
		}
		init = []corev1.Container{repair, check}
	}
	p.InitContainers = append(init, p.InitContainers...)
	return nil
}

// adoptLegacy preserves the old runtime fields while normal StatefulSet
// reconciliation still applies changes such as scaling and ConfigMaps.
func adoptLegacy(p *corev1.PodSpec, main *corev1.Container, oldPod *corev1.PodSpec, previous *corev1.Container, backend *BackendPolicy, init *dorisv1.SystemInitialization) bool {
	if backend == nil {
		return true
	}
	if backend.SystemInitMode != nil ||
		!sameEnvSetting(main, previous, resource.ENABLE_WORKLOAD_GROUP) ||
		!sameEnvSetting(main, previous, "SKIP_CHECK_ULIMIT") {
		return false
	}
	// Earlier Operators made the main container privileged for Workload Group
	// whether or not its process is root. Keep that until the image changes: a
	// non-root process gets the helper with the next template. A main container
	// without the privilege takes the managed path, which attaches the helper.
	wantPrivileged := backend.WorkloadGroup
	if main.SecurityContext != nil {
		wantPrivileged = wantPrivileged || ptr.Deref(main.SecurityContext.Privileged, false)
	}
	havePrivileged := previous.SecurityContext != nil && ptr.Deref(previous.SecurityContext.Privileged, false)
	if wantPrivileged != havePrivileged {
		return false
	}
	if backend.WorkloadGroup {
		enableLegacyWorkloadGroup(main)
	}
	if rendered := findInit(p, resource.DefaultSystemInitContainerName); rendered != nil {
		live := findInit(oldPod, resource.DefaultSystemInitContainerName)
		if live == nil {
			p.InitContainers = slices.DeleteFunc(p.InitContainers, func(c corev1.Container) bool { return c.Name == resource.DefaultSystemInitContainerName })
			return true
		}
		live = live.DeepCopy()
		// The user names another image when the nodes cannot pull the live one,
		// and removes the name to return to the default.
		if live.Image != resource.LegacyInitImage || namesInitImage(init) {
			live.Image, live.ImagePullPolicy = rendered.Image, rendered.ImagePullPolicy
		}
		*rendered = *live
	}
	return true
}

func namesInitImage(init *dorisv1.SystemInitialization) bool {
	return init != nil && init.InitImage != ""
}

// keepLegacyInit leaves a custom initialization that names no image in the
// default image of earlier Operators, because its command may need it. Callers
// use it until the component image changes. It reports whether a command stays
// in that image.
func keepLegacyInit(p, oldPod *corev1.PodSpec, init *dorisv1.SystemInitialization) bool {
	live := findInit(oldPod, resource.SystemInitContainerName)
	if init == nil || namesInitImage(init) || live == nil || live.Image != resource.LegacyInitImage {
		return false
	}
	if rendered := findInit(p, resource.SystemInitContainerName); rendered != nil {
		rendered.Image, rendered.ImagePullPolicy = live.Image, live.ImagePullPolicy
		return true
	}
	if len(live.Command) == 0 && len(live.Args) == 0 {
		// Earlier Operators ran the image for an empty block as well.
		p.InitContainers = append(p.InitContainers, *live.DeepCopy())
	}
	return false
}

func findInit(p *corev1.PodSpec, name string) *corev1.Container {
	i := slices.IndexFunc(p.InitContainers, func(c corev1.Container) bool { return c.Name == name })
	if i < 0 {
		return nil
	}
	return &p.InitContainers[i]
}

func sameEnvSetting(a, b *corev1.Container, name string) bool {
	var values [2]corev1.EnvVar
	for i, container := range []*corev1.Container{a, b} {
		for _, env := range container.Env {
			if env.Name == name {
				values[i] = env
			}
		}
	}
	return equality.Semantic.DeepEqual(values[0], values[1])
}

func enableLegacyWorkloadGroup(main *corev1.Container) {
	sc := main.SecurityContext.DeepCopy()
	if sc == nil {
		sc = &corev1.SecurityContext{}
	}
	sc.Privileged = ptr.To(true)
	main.SecurityContext = sc
}

func persistent(st *appsv1.StatefulSet, name string) bool {
	for _, v := range st.Spec.VolumeClaimTemplates {
		if v.Name == name {
			return true
		}
	}
	for _, v := range st.Spec.Template.Spec.Volumes {
		if v.Name == name {
			return v.PersistentVolumeClaim != nil && !v.PersistentVolumeClaim.ReadOnly
		}
	}
	return false
}
func setEnv(c *corev1.Container, name, value string) {
	env := []corev1.EnvVar{}
	for _, v := range c.Env {
		if v.Name != name {
			env = append(env, v)
		}
	}
	c.Env = append(env, corev1.EnvVar{Name: name, Value: value})
}

// Kubelet expands dollar escapes in command/args before invoking the shell.
func shellCommand(script string) string { return strings.ReplaceAll(script, "$", "$$") }

func templateClaim(st *appsv1.StatefulSet, name string) bool {
	for _, claim := range st.Spec.VolumeClaimTemplates {
		if claim.Name == name {
			return true
		}
	}
	return false
}
