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
	"path"
	"slices"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
)

// CheckSharedPVCs runs for each consumer, including clusters using an external FE.
// A pending WaitForFirstConsumer claim is valid before the Pod is scheduled.
func (d *SubDefaultController) CheckSharedPVCs(ctx context.Context, cluster *v1.DorisCluster, component v1.ComponentType, config map[string]interface{}) error {
	_, mounts, _ := resource.BuildSharedVolumesAndVolumeMounts(cluster.Spec.SharedPersistentVolumeClaims, component)
	if len(mounts) == 0 {
		return nil
	}
	invalid := func(format string, args ...any) error {
		return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.sharedPersistentVolumeClaims: "+format, args...))
	}
	protected := resource.SharedPVCProtectedPaths(cluster, component, config)
	for i, mount := range mounts {
		if len(validation.IsDNS1123Label(mount.Name)) != 0 {
			return invalid("claim name %q must also be a valid Pod volume name", mount.Name)
		}
		if !path.IsAbs(mount.MountPath) || mount.MountPath == "/" {
			return invalid("claim %q requires an absolute mountPath other than /", mount.Name)
		}
		for _, prev := range mounts[:i] {
			if prev.Name == mount.Name || resource.MountPathsOverlap(prev.MountPath, mount.MountPath) {
				return invalid("claim %q at %q conflicts with %q at %q", mount.Name, mount.MountPath, prev.Name, prev.MountPath)
			}
		}
		for _, p := range protected {
			if !resource.MountPathsOverlap(mount.MountPath, p) {
				continue
			}
			// Older versions gave the shared mount precedence. Do not switch an
			// existing workload to a different disk on an Operator upgrade.
			existing, err := d.hasSharedMount(ctx, cluster, component, mount)
			if err != nil {
				return err
			}
			if !existing {
				return invalid("claim %q at %q overlaps managed path %q", mount.Name, mount.MountPath, p)
			}
			d.K8srecorder.Eventf(cluster, string(EventWarning), string(CheckSharePVC), "Existing %s shared PVC %q at %q overlaps %q; migrate to a dedicated directory", component, mount.Name, mount.MountPath, p)
			break
		}
		pvc, err := k8s.GetPVC(ctx, d.K8sclient, mount.Name, cluster.Namespace)
		if apierrors.IsNotFound(err) || (err == nil && !pvc.DeletionTimestamp.IsZero()) {
			return condition.Wait(string(CheckSharePVC), fmt.Errorf("waiting for shared PVC %s/%s", cluster.Namespace, mount.Name))
		}
		if err != nil {
			return fmt.Errorf("read shared PVC %s/%s: %w", cluster.Namespace, mount.Name, err)
		}
		if !slices.Contains(pvc.Spec.AccessModes, corev1.ReadWriteMany) {
			return invalid("PVC %s/%s must support ReadWriteMany", cluster.Namespace, mount.Name)
		}
	}
	return nil
}

func (d *SubDefaultController) hasSharedMount(ctx context.Context, cluster *v1.DorisCluster, component v1.ComponentType, mount corev1.VolumeMount) (bool, error) {
	live, err := k8s.GetStatefulSet(ctx, d.K8sclient, cluster.Namespace, v1.GenerateComponentStatefulSetName(cluster, component))
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := k8s.ValidateResourceOwner(cluster, live); err != nil {
		return false, err
	}
	pod := live.Spec.Template.Spec
	for _, v := range pod.Volumes {
		if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != mount.Name || len(pod.Containers) == 0 {
			continue
		}
		for _, m := range pod.Containers[0].VolumeMounts {
			if m.Name == v.Name && path.Clean(m.MountPath) == mount.MountPath {
				return true, nil
			}
		}
	}
	return false, nil
}
