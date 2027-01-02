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

package sub_controller

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reasonSharedStorageMigration holds a component whose Pods already have an overlap.
const reasonSharedStorageMigration = "SharedStorageMigrationRequired"

// SharedMountsChecker is the sub-controller of a component that can mount shared PVCs.
type SharedMountsChecker interface {
	CheckSharedMounts(ctx context.Context, dc *v1.DorisCluster) error
}

// SharedMountConflict reports a shared PVC that conflicts with a directory or volume of one
// component. All components are checked before one of them changes: an entry of
// sharedPersistentVolumeClaims is often for several, and the others would restart with a
// path that has to be corrected anyway.
//
// What concerns only this component is left to it: a configuration that cannot be read,
// and an overlap that its Pods already have.
func (d *SubDefaultController) SharedMountConflict(ctx context.Context, dc *v1.DorisCluster, spec *v1.BaseSpec, component v1.ComponentType, field string,
	build func(*v1.DorisCluster, map[string]interface{}) (apps.StatefulSet, error)) error {
	if !resource.HasSharedVolume(dc, component) {
		return nil
	}
	config, _, err := k8s.GetConfigWithSource(ctx, d.K8sclient, spec, dc.Namespace, component)
	if err != nil {
		return nil
	}
	// A template shares maps and slices with the cluster that it is built from.
	st, err := build(dc.DeepCopy(), config)
	if err != nil {
		return nil
	}
	plan := resource.PlanSharedStorage(dc, component, config)
	if err := plan.Validate(&st); err != nil {
		err = d.storageConflict(ctx, &st, plan, err)
		if held, ok := condition.From(err); ok && held.Reason == reasonSharedStorageMigration {
			return nil
		}
		return err
	}
	_, conflict := plan.Finish(&st, &spec.PodExtensions, field)
	if conflict == nil {
		return nil
	}
	// The volumes that the user adds to a component can be wrong on their own. Then the
	// error stays without the shared PVCs.
	without := dc.DeepCopy()
	without.Spec.SharedPersistentVolumeClaims = nil
	if st, err = build(without, config); err != nil {
		return nil
	}
	if _, err := resource.WithPodExtensions(&st, &spec.PodExtensions, field); err != nil {
		return nil
	}
	return conflict
}

// CheckStorage runs on the unmodified component template, before any helper
// can select a shared mount as a migration target or config store.
func (d *SubDefaultController) CheckStorage(ctx context.Context, dc *v1.DorisCluster, st *apps.StatefulSet, plan resource.SharedStorage) error {
	if err := plan.Validate(st); err != nil {
		return d.storageConflict(ctx, st, plan, err)
	}
	if err := d.checkDottedTemplate(ctx, dc, st, plan); err != nil {
		return err
	}
	if plan.Nested() {
		d.warnShared(dc, fmt.Sprintf("%s: nested shared mounts can hide files. Move them to separate directories", st.Name))
	}
	for _, m := range plan.Mounts {
		pvc, err := k8s.GetPVC(ctx, d.K8sclient, m.Name, st.Namespace)
		if apierrors.IsNotFound(err) {
			return condition.Wait("WaitSharedPVC", fmt.Errorf("%s: create shared PVC %s/%s or correct sharedPersistentVolumeClaims", st.Name, st.Namespace, m.Name))
		}
		if err != nil {
			return err
		}
		if pvc.Annotations[resource.PVCCreatedForCluster] != "" || (pvc.Labels[v1.OwnerReference] != "" && pvc.Labels[v1.ComponentLabelKey] != "") {
			return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: shared PVC %q is marked as a component claim. Use a separate external claim", st.Name, m.Name))
		}
		if pvc.DeletionTimestamp != nil || pvc.Status.Phase == core.ClaimLost {
			return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: shared PVC %q is terminating or lost. Restore it before updating the workload", st.Name, m.Name))
		}
		if ptr.Deref(pvc.Spec.VolumeMode, core.PersistentVolumeFilesystem) == core.PersistentVolumeBlock {
			return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: shared PVC %q uses Block. Mount a Filesystem claim at %q", st.Name, m.Name, m.MountPath))
		}
		// WaitForFirstConsumer cannot bind until a Pod is scheduled.
		if !slices.Contains(pvc.Spec.AccessModes, core.ReadWriteMany) && !(m.ReadOnly && slices.Contains(pvc.Spec.AccessModes, core.ReadOnlyMany)) {
			d.warnShared(dc, fmt.Sprintf("%s: shared PVC %q lacks ReadWriteMany. Verify mount permissions and node placement before scaling", st.Name, m.Name))
		}
	}
	return nil
}

// CheckConfigFile names the settings of the configuration file that the
// Operator cannot read, and holds a component whose earlier Operator followed
// another copy of the file, or none, until the volumes are where Doris keeps
// the data.
func (d *SubDefaultController) CheckConfigFile(ctx context.Context, dc *v1.DorisCluster, spec *v1.BaseSpec, component v1.ComponentType, config map[string]interface{}) error {
	refs := resource.GetMountConfigMapInfo(spec.ConfigMapInfo)
	if len(refs) == 0 {
		return nil
	}
	configMaps, err := k8s.GetConfigMaps(ctx, d.K8sclient, dc.Namespace, refs)
	if err != nil {
		return err
	}
	files := resource.ConfigFiles(spec, configMaps, component)
	used := resource.UsedConfigFile(files)
	if used == nil {
		return nil
	}
	name := v1.GenerateComponentStatefulSetName(dc, component)
	if skipped, _ := resource.SkippedMountedSettings(used.ConfigMap, component); len(skipped) != 0 {
		restarts := dc.Spec.EnableRestartWhenConfigChange && component != v1.Component_Broker && used.ConfigMap.Name == resource.CoreConfigMapName(spec.ConfigMapInfo)
		remindSkippedSettings(d.K8sclient, d.K8srecorder, dc, name, resource.GetDefaultResolveKey(component), used.ConfigMap.Name, skipped, restarts)
	}
	var live apps.StatefulSet
	key := client.ObjectKey{Namespace: dc.Namespace, Name: name}
	if err := d.K8sclient.Get(ctx, key, &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := k8s.ValidateResourceOwner(dc, &live); err != nil {
		return err
	}
	return condition.Block("StorageMigrationRequired", resource.CheckConfigCopies(spec, files, config, component, &live))
}

// remindSkippedSettings names the settings that a workload is rendered without.
func remindSkippedSettings(c client.Client, recorder record.EventRecorder, owner client.Object, workload, file, configMap string, skipped []string, restarts bool) {
	message := fmt.Sprintf("is managed without the settings that the Operator cannot read from %s in ConfigMap %q: %s. Check them for %s.",
		file, configMap, strings.Join(skipped, ", "), resource.UnreadableHint)
	if restarts {
		message += " Until you correct them, a change of this file does not restart the Pods."
	}
	runtimeuser.Remind(c, recorder, owner, workload, "ConfigSettingsSkipped", message)
}

func (d *SubDefaultController) warnShared(dc *v1.DorisCluster, msg string) {
	if d.K8srecorder != nil {
		d.K8srecorder.Event(dc, core.EventTypeWarning, string(CheckSharePVC), msg)
	}
}

func (d *SubDefaultController) storageConflict(ctx context.Context, st *apps.StatefulSet, plan resource.SharedStorage, conflict error) error {
	// A shared mount in the old Pod proves nothing about a newly requested
	// data root. Only classify an overlap as legacy if both mounts were
	// actually present. Never roll, scale or discard claims on that evidence.
	var live apps.StatefulSet
	err := d.K8sclient.Get(ctx, client.ObjectKeyFromObject(st), &live)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && k8s.ValidateResourceOwnership(st, &live) == nil && plan.LegacyOverlap(st, &live) {
		return condition.Block(reasonSharedStorageMigration, fmt.Errorf("%s: existing mount conflict: %w. Workload held. Back up the data and migrate shared files to a separate directory before rolling or scaling", st.Name, conflict))
	}
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: %w. %s. No workload changes applied", st.Name, conflict, correction(st, &live, plan, conflict)))
}

// correction names the change that resolves a conflict. Only one of two mounts at
// the same directory can stay, and Kubernetes cannot change the volumes of a
// StatefulSet, so the volumes that live has decide which one.
func correction(desired, live *apps.StatefulSet, plan resource.SharedStorage, conflict error) string {
	const separate = "the previous data paths and ConfigMap and move shared files to a separate directory"
	const general = "Restore " + separate
	var mounts *resource.MountConflict
	if live.Name == "" || !errors.As(conflict, &mounts) {
		return general
	}
	has := func(st *apps.StatefulSet) bool {
		return slices.Contains(resource.ClaimNames(st.Spec.VolumeClaimTemplates), mounts.Volume)
	}
	switch {
	case slices.Contains(plan.Data, mounts.Path):
		if !slices.ContainsFunc(live.Spec.Template.Spec.Containers, func(c core.Container) bool { return slices.Contains(c.VolumeMounts, mounts.Shared) }) {
			return general
		}
		return "If Doris already keeps data on the shared PVC, do not move it: back up the data, create a cluster with a volume for each replica, and restore the data. Otherwise restore " + separate
	case !has(desired) || path.Clean(mounts.Shared.MountPath) != path.Clean(mounts.Path):
		return general
	case has(live):
		return fmt.Sprintf("StatefulSet %s already has volume %q, and Kubernetes cannot remove volumes from a StatefulSet. Mount the shared PVC at another directory", live.Name, mounts.Volume)
	}
	return fmt.Sprintf("StatefulSet %s was created without volume %q, and Kubernetes cannot add volumes to a StatefulSet. Remove this volume from the cluster spec", live.Name, mounts.Volume)
}

// Older releases truncated template paths at the first dot. Updating the
// mount but retaining its claim name would silently change the data location.
func (d *SubDefaultController) checkDottedTemplate(ctx context.Context, dc *v1.DorisCluster, st *apps.StatefulSet, plan resource.SharedStorage) error {
	if !plan.DottedTemplate(dc) {
		return nil
	}
	var old apps.StatefulSet
	if err := d.K8sclient.Get(ctx, client.ObjectKeyFromObject(st), &old); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := k8s.ValidateResourceOwnership(st, &old); err != nil {
		return err
	}
	previous := map[string]string{}
	for _, c := range old.Spec.Template.Spec.Containers {
		if c.Name == string(plan.Component) {
			for _, m := range c.VolumeMounts {
				previous[m.Name] = m.MountPath
			}
		}
	}
	for _, t := range old.Spec.VolumeClaimTemplates {
		mount := previous[t.Name]
		if mount == "" {
			continue
		}
		for _, next := range st.Spec.Template.Spec.Containers[0].VolumeMounts {
			if next.Name != t.Name || !slices.Contains(plan.Data, next.MountPath) {
				continue
			}
			prefix, _, dot := strings.Cut(next.MountPath, ".")
			if dot && strings.TrimSuffix(prefix, "/") == mount {
				return condition.Block("StorageMigrationRequired", fmt.Errorf("%s: existing PVC template %q mounts %q but Doris uses %q. Verify and migrate the data or explicitly preserve the previous mountPath", st.Name, t.Name, mount, next.MountPath))
			}
		}
	}
	return nil
}
