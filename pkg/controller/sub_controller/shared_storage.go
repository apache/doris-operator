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
	"fmt"
	"slices"
	"strings"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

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
		if pvc.Annotations[resource.PVCCreatedForCluster] != "" || pvc.Annotations[resource.PVCExpansionOwner] != "" || (pvc.Labels[v1.OwnerReference] != "" && pvc.Labels[v1.ComponentLabelKey] != "") {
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

// CheckConfigCopies holds a component that has several copies of its
// configuration file until the volumes are where Doris keeps the data.
func (d *SubDefaultController) CheckConfigCopies(ctx context.Context, dc *v1.DorisCluster, spec *v1.BaseSpec, component v1.ComponentType, config map[string]interface{}) error {
	refs := resource.GetMountConfigMapInfo(spec.ConfigMapInfo)
	if len(refs) < 2 {
		return nil
	}
	configMaps, err := k8s.GetConfigMaps(ctx, d.K8sclient, dc.Namespace, refs)
	if err != nil {
		return err
	}
	files := resource.ConfigFiles(spec, configMaps, component)
	if len(files) < 2 {
		return nil
	}
	var live apps.StatefulSet
	key := client.ObjectKey{Namespace: dc.Namespace, Name: v1.GenerateComponentStatefulSetName(dc, component)}
	if err := d.K8sclient.Get(ctx, key, &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := k8s.ValidateResourceOwner(dc, &live); err != nil {
		return err
	}
	return condition.Block("StorageMigrationRequired", resource.CheckConfigCopies(spec, files, config, component, &live))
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
		return condition.Block("SharedStorageMigrationRequired", fmt.Errorf("%s: existing mount conflict: %w. Workload held. Back up the data and migrate shared files to a separate directory before rolling or scaling", st.Name, conflict))
	}
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s: %w. Restore the previous data paths and ConfigMap and move shared files to a separate directory. No workload changes applied", st.Name, conflict))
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
