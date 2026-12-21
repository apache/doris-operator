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
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// migrationCheckName prefixes the name that the API server generates for the
// dry-run Pod of the migration admission check.
const migrationCheckName = "doris-migration-check"

// repairCapabilities are the capabilities that the repair init adds.
var repairCapabilities = []corev1.Capability{"CHOWN", "FOWNER", "DAC_OVERRIDE"}

// admitMigration dry-runs a Pod of a migration revision before the revision
// is published for the first time. Once a Pod of the revision replaces an old
// Pod, only finishing the migration or a reverse VerifyOnly undoes it, and a
// Pod that admission rejects leaves the component one Pod short. A rejection
// therefore keeps the current template, and the migration is neither recorded
// nor protects any PVC.
//
// st is the template that preparation renders, with the Workload Group helper
// that is added later. It lacks the other containers that are added later,
// such as the runtime configuration init, which run as the main container.
func admitMigration(ctx context.Context, c client.Client, owner client.Object, old, st *appsv1.StatefulSet, target identity, plan volumePlan) error {
	pod := admissionCheckPod(c, owner, old, st, migrationCheckName)
	if err := c.Create(ctx, pod, client.DryRunAll); err != nil {
		// Dry-run counts this as one more Pod. A rolling update releases the
		// old Pod's quota before creating its replacement.
		if old != nil && old.UID != "" && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota:") {
			return nil
		}
		err = withoutGeneratedName(err)
		if !rejectedByAPI(err) {
			// Other failures, such as a timeout, can pass on retry.
			return fmt.Errorf("%w for %s: dry-run a Pod of the migration revision: %w", errVolumeMigration, st.Name, err)
		}
		err = fmt.Errorf("%w for %s: the API server rejects the Pods of the migration revision, so the StatefulSet keeps its template: %w",
			errVolumeMigration, st.Name, err)
		if plan.repair {
			err = fmt.Errorf("%w; Auto adds the root init container %s: if admission rejects it, prepare the PVCs for %d:%d and declare volumePermissionMigration mode VerifyOnly with source and target",
				err, permissionRepairName, target.UID, target.GID)
		}
		return condition.Block(condition.ReasonVolumePermissionMigrationBlocked, err)
	}
	if name := changedMigrationInit(&pod.Spec, target, plan); name != "" {
		return condition.Block(condition.ReasonVolumePermissionMigrationBlocked,
			fmt.Errorf("%w for %s: admission changed the security context of the init container %s, so the StatefulSet keeps its template",
				errVolumeMigration, st.Name, name))
	}
	return nil
}

const priorityCheckName = "doris-priority-check"

// AdmitPriorityClass asks admission using the same representative Pod as
// migration checks. No cluster-scoped access to PriorityClasses is required.
func AdmitPriorityClass(ctx context.Context, c client.Client, owner client.Object, old, st *appsv1.StatefulSet) error {
	name := st.Spec.Template.Spec.PriorityClassName
	if name == "" {
		return nil
	}
	pod := admissionCheckPod(c, owner, old, st, priorityCheckName)
	err := c.Create(ctx, pod, client.DryRunAll)
	if err == nil {
		return nil
	}
	// A replacement releases the old Pod's quota before being admitted.
	if old != nil && old.UID != "" && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota:") {
		return nil
	}
	if !rejectedByAPI(err) {
		return err
	}
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("Pod admission failed for %s with priorityClassName %q: %w", st.Name, name, withoutGeneratedName(err)))
}

// admissionCheckPod builds the dry-run Pod of an admission check from the
// template, as the StatefulSet controller builds the Pod of the first ordinal:
// it refers to the ordinal's claims and is controlled by the StatefulSet, or
// by the cluster before the StatefulSet exists. Policies that reject Pods
// without an owner then admit it. The API server generates its name from
// prefix.
func admissionCheckPod(c client.Client, owner client.Object, old, st *appsv1.StatefulSet, prefix string) *corev1.Pod {
	spec := st.Spec.Template.Spec.DeepCopy()
	first, _ := statefulOrdinals(st)
	for _, claim := range st.Spec.VolumeClaimTemplates {
		volume := corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: resource.BuildPVCName(st.Name, strconv.FormatInt(int64(first), 10), claim.Name),
		}}}
		if i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == claim.Name }); i >= 0 {
			spec.Volumes[i] = volume
		} else {
			spec.Volumes = append(spec.Volumes, volume)
		}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: st.Namespace, GenerateName: prefix + "-",
		Labels: st.Spec.Template.Labels, Annotations: st.Spec.Template.Annotations}, Spec: *spec}
	// Without blockOwnerDeletion, setting the reference needs no permission
	// on the owner.
	if old != nil && old.UID != "" {
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: old.Name, UID: old.UID, Controller: ptr.To(true)}}
	} else if gvk, err := apiutil.GVKForObject(owner, c.Scheme()); err == nil && owner.GetUID() != "" {
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind, Name: owner.GetName(), UID: owner.GetUID(), Controller: ptr.To(true)}}
	}
	return pod
}

// changedMigrationInit returns the name of a migration init container whose
// identity or capabilities admission changed, or "". A mutating policy could
// otherwise run the repair without its capabilities, or the check as another
// user than the target.
func changedMigrationInit(spec *corev1.PodSpec, target identity, plan volumePlan) string {
	find := func(name string) *corev1.SecurityContext {
		i := slices.IndexFunc(spec.InitContainers, func(c corev1.Container) bool { return c.Name == name })
		if i < 0 || spec.InitContainers[i].SecurityContext == nil {
			return nil
		}
		return spec.InitContainers[i].SecurityContext
	}
	if plan.repair {
		sc := find(permissionRepairName)
		if sc == nil || ptr.Deref(sc.RunAsUser, -1) != 0 || sc.Capabilities == nil ||
			slices.ContainsFunc(repairCapabilities, func(c corev1.Capability) bool { return !slices.Contains(sc.Capabilities.Add, c) }) {
			return permissionRepairName
		}
	}
	if sc := find(permissionCheckName); sc == nil || ptr.Deref(sc.RunAsUser, -1) != target.UID || ptr.Deref(sc.RunAsGroup, -1) != target.GID {
		return permissionCheckName
	}
	return ""
}
