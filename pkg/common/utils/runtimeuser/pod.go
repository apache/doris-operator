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
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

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

type BackendPolicy struct {
	SystemInitMode        *string
	SkipDefaultSystemInit bool
	LegacyWorkloadGroup   bool
	EnableHelper          bool
	Config                map[string]interface{}
}

// MatchesRequestedImage also recognizes a tag retained in the template
// annotation when its running image was pinned for PVC migration.
func MatchesRequestedImage(st *appsv1.StatefulSet, actual, requested string) bool {
	return actual == requested ||
		(requested != "" && pullableImage(actual) != "" && st.Spec.Template.Annotations[requestedImageAnnotation] == requested)
}

// Prepare resolves the workload identity before constructing the migration inits.
func Prepare(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet) error {
	return prepare(ctx, c, owner, st, nil)
}

func PrepareBackend(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet, policy BackendPolicy) error {
	return prepare(ctx, c, owner, st, &policy)
}

func prepare(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet, backend *BackendPolicy) error {
	p := &st.Spec.Template.Spec
	i := mainIndex(p)
	if i < 0 {
		return nil
	}
	main := &p.Containers[i]
	configured := configuredIdentity(p, *main)
	if ptr.Deref(configured.RunAsNonRoot, false) && configured.RunAsUser != nil && *configured.RunAsUser == 0 {
		return fmt.Errorf("runAsNonRoot conflicts with UID 0")
	}
	if backend != nil {
		if err := resource.ValidateBESystemInitMode(backend.SystemInitMode, backend.SkipDefaultSystemInit); err != nil {
			return err
		}
	}
	requestedImage := main.Image
	requestedIdentity := identityRequest(configured)
	var old appsv1.StatefulSet
	err := c.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &old)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	var previous *corev1.Container
	var oldConfig corev1.SecurityContext
	var recorded *identity
	var sameImage bool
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
		} else if sameImage && requestedIdentity == identityRequest(oldConfig) && adoptLegacy(p, main, oldPod, previous, backend) {
			return nil
		}
	}
	if sameImage && old.Spec.Template.Annotations[requestedImageAnnotation] != "" && pullableImage(previous.Image) != "" {
		main.Image = previous.Image
	}
	var target resolvedIdentity
	sameLegacyIdentity := sameImage && recorded == nil && requestedIdentity == identityRequest(oldConfig)
	if sameImage && recorded != nil && old.Spec.Template.Annotations[identityRequestAnnotation] == requestedIdentity {
		target.identity = *recorded
	} else {
		probeContainer := *main
		if sameLegacyIdentity && (oldConfig.RunAsUser == nil || oldConfig.RunAsGroup == nil) {
			probeContainer.Image, err = previousImage(ctx, c, &old, *previous)
			if err != nil {
				return fmt.Errorf("existing runtime identity for %s: %w", previous.Image, err)
			}
		}
		target, err = resolve(ctx, c, owner, p, probeContainer)
		if err != nil {
			return fmt.Errorf("target runtime identity for %s: %w", requestedImage, err)
		}
	}

	migrate := false
	if previous != nil {
		var source identity
		switch {
		case recorded != nil:
			source = *recorded
		case oldConfig.RunAsUser != nil && oldConfig.RunAsGroup != nil:
			source = identity{*oldConfig.RunAsUser, *oldConfig.RunAsGroup}
		case sameLegacyIdentity:
			source = target.identity
		default:
			sourceContainer := *previous
			sourceContainer.Image, err = previousImage(ctx, c, &old, *previous)
			if err != nil {
				return fmt.Errorf("source runtime identity for %s: %w", previous.Image, err)
			}
			resolved, err := resolve(ctx, c, owner, &old.Spec.Template.Spec, sourceContainer)
			if err != nil {
				return fmt.Errorf("source runtime identity for %s: %w", previous.Image, err)
			}
			source = resolved.identity
		}
		if source.UID != 0 && target.identity != source {
			return fmt.Errorf("non-root UID/GID change from %v to %v requires an explicit storage migration", source, target.identity)
		}
		migrate = source.UID == 0 && target.UID != 0
		if active := old.Spec.Template.Annotations[migrationAnnotation]; active != "" {
			if sameImage {
				migrate = migrate || active == requestedImage || active == previous.Image
			} else if old.Spec.Replicas != nil && (old.Status.ObservedGeneration < old.Generation || old.Status.UpdatedReplicas != *old.Spec.Replicas || old.Status.ReadyReplicas != *old.Spec.Replicas || old.Status.CurrentRevision != old.Status.UpdateRevision) {
				return fmt.Errorf("finish the existing PVC migration before changing image again")
			}
		}
	}
	if migrate && (configured.RunAsUser == nil || configured.RunAsGroup == nil) && pullableImage(main.Image) == "" {
		if target.image == "" {
			return fmt.Errorf("target image %s has no pullable digest for PVC migration", requestedImage)
		}
		main.Image = target.image
	}
	if backend != nil {
		// The node initializer uses the same policy as Preflight. Apply it after
		// image identity resolution, including when only the image supplies a UID.
		if _, err := resource.ApplyBESystemInitForUser(p, i, target.UID, backend.SystemInitMode, backend.SkipDefaultSystemInit, backend.Config); err != nil {
			return err
		}
		if backend.LegacyWorkloadGroup {
			if target.UID != 0 {
				return fmt.Errorf("enableWorkloadGroup requires a root Doris image; disable it and use enablePrivilegedHelper for non-root CPU control")
			}
			enableLegacyWorkloadGroup(main)
		}
	}
	if target.UID == 0 && (configured.RunAsUser == nil || configured.RunAsGroup == nil) {
		// The root path leaves missing UID/GID settings to the image. Use
		// the live image digest to resolve this source on a future migration.
		return nil
	}
	if st.Spec.Template.Annotations == nil {
		st.Spec.Template.Annotations = map[string]string{}
	}
	raw, _ := json.Marshal(target.identity)
	st.Spec.Template.Annotations[userAnnotation] = string(raw)
	st.Spec.Template.Annotations[identityRequestAnnotation] = requestedIdentity
	if main.Image != requestedImage {
		st.Spec.Template.Annotations[requestedImageAnnotation] = requestedImage
	} else if old.Spec.Template.Annotations[requestedImageAnnotation] != "" {
		st.Spec.Template.Annotations[requestedImageAnnotation] = ""
	}
	if target.UID == 0 {
		return nil
	}
	if migrate {
		st.Spec.Template.Annotations[migrationAnnotation] = requestedImage
	} else if old.Spec.Template.Annotations[migrationAnnotation] != "" {
		// StatefulSet updates preserve omitted annotation keys.
		st.Spec.Template.Annotations[migrationAnnotation] = ""
	} else {
		delete(st.Spec.Template.Annotations, migrationAnnotation)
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
	if !externalClaim {
		p.SecurityContext.FSGroup = ptr.To(target.GID)
		policy := corev1.FSGroupChangeOnRootMismatch
		if migrate {
			policy = corev1.FSGroupChangeAlways
		}
		p.SecurityContext.FSGroupChangePolicy = &policy
	}
	sc := main.SecurityContext.DeepCopy()
	if sc == nil {
		sc = &corev1.SecurityContext{}
	}
	if sc.Privileged != nil && *sc.Privileged {
		return fmt.Errorf("Doris main container must not be privileged; use enablePrivilegedHelper")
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
	paths := []corev1.VolumeMount{}
	for _, m := range main.VolumeMounts {
		if persistent(st, m.Name) && !m.ReadOnly {
			paths = append(paths, m)
		}
	}
	if len(paths) > 0 {
		check := corev1.Container{Name: "check-volume-permissions", Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
			Command: []string{"/bin/bash", "-ec", shellCommand(permissionScript), "permissions", "verify"}, SecurityContext: sc.DeepCopy(), VolumeMounts: paths, Resources: main.Resources}
		for _, m := range paths {
			check.Command = append(check.Command, m.MountPath)
		}
		if migrate {
			// Shared/external claims may have other writers. Check them as
			// the target user, but never recursively chown another workload's data.
			check.Command[4] = "verify-deep"
			repairPaths := []corev1.VolumeMount{}
			for _, m := range paths {
				if templateClaim(st, m.Name) {
					repairPaths = append(repairPaths, m)
				}
			}
			repair := *check.DeepCopy()
			repair.Name = "migrate-volume-permissions"
			repair.Command = []string{"/bin/bash", "-ec", shellCommand(permissionScript), "permissions", "repair", strconv.FormatInt(target.UID, 10), strconv.FormatInt(target.GID, 10)}
			repair.VolumeMounts = repairPaths
			for _, m := range repairPaths {
				repair.Command = append(repair.Command, m.MountPath)
			}
			repair.SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0)), RunAsNonRoot: ptr.To(false), Privileged: ptr.To(false), AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"CHOWN", "FOWNER", "DAC_OVERRIDE"}}}
			if len(repairPaths) > 0 {
				p.InitContainers = append([]corev1.Container{repair, check}, p.InitContainers...)
			} else {
				p.InitContainers = append([]corev1.Container{check}, p.InitContainers...)
			}
		} else {
			p.InitContainers = append([]corev1.Container{check}, p.InitContainers...)
		}
	}
	return nil
}

// adoptLegacy preserves the old runtime fields while normal StatefulSet
// reconciliation still applies changes such as scaling and ConfigMaps.
func adoptLegacy(p *corev1.PodSpec, main *corev1.Container, oldPod *corev1.PodSpec, previous *corev1.Container, backend *BackendPolicy) bool {
	if backend == nil {
		return true
	}
	if backend.SystemInitMode != nil || backend.EnableHelper ||
		!sameEnvSetting(main, previous, resource.ENABLE_WORKLOAD_GROUP) ||
		!sameEnvSetting(main, previous, "SKIP_CHECK_ULIMIT") {
		return false
	}
	wantPrivileged := backend.LegacyWorkloadGroup
	if main.SecurityContext != nil {
		wantPrivileged = wantPrivileged || ptr.Deref(main.SecurityContext.Privileged, false)
	}
	havePrivileged := previous.SecurityContext != nil && ptr.Deref(previous.SecurityContext.Privileged, false)
	if wantPrivileged != havePrivileged {
		return false
	}
	if backend.LegacyWorkloadGroup {
		enableLegacyWorkloadGroup(main)
	}
	inits := p.InitContainers[:0]
	for _, init := range p.InitContainers {
		if init.Name != resource.DefaultSystemInitContainerName {
			inits = append(inits, init)
		}
	}
	p.InitContainers = inits
	for _, init := range oldPod.InitContainers {
		if init.Name == resource.DefaultSystemInitContainerName {
			p.InitContainers = append([]corev1.Container{*init.DeepCopy()}, p.InitContainers...)
			break
		}
	}
	return true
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
