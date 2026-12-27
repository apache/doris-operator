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

package resource

import (
	"slices"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/doris"
	"github.com/apache/doris-operator/pkg/common/utils/hash"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

const (
	// PVCExpansionOwner marks the StatefulSets of the releases that expand volumes.
	// It can hold the UID of an earlier cluster.
	PVCExpansionOwner          = "doris.apache.org/pvc-expansion-owner"
	PVCCreatedForCluster       = "doris.apache.org/pvc-created-for-cluster"
	PVCFinalizerLegacy         = "selectdb.doris.com/pvc-finalizer"
	PVCManagerAnnotationLegacy = "selectdb.doris.com/pvc-manager"
	PVCFinalizerApache         = "apache.doris.org/pvc-finalizer"
	PVCManagerAnnotationApache = "apache.doris.org/pvc-manager"
)

// ManagedPVCFinalizers returns only our own finalizers whose corresponding
// management annotation identifies an operator-provisioned claim. This remains
// usable after the parent Doris CR has been deleted.
func ManagedPVCFinalizers(pvc *corev1.PersistentVolumeClaim) []string {
	var result []string
	for _, finalizer := range pvc.Finalizers {
		if (finalizer == PVCFinalizerLegacy && pvc.Annotations[PVCManagerAnnotationLegacy] == "operator") ||
			(finalizer == PVCFinalizerApache && pvc.Annotations[PVCManagerAnnotationApache] == "operator") {
			result = append(result, finalizer)
		}
	}
	return result
}

func BuildPVCName(stsName, ordinal, volumeName string) string {
	pvcName := stsName + "-" + ordinal
	if volumeName != "" {
		pvcName = volumeName + "-" + pvcName
	}
	return pvcName
}

// ClaimNames returns the sorted names of claims or claim templates.
func ClaimNames(claims []corev1.PersistentVolumeClaim) []string {
	names := make([]string, 0, len(claims))
	for i := range claims {
		names = append(names, claims[i].Name)
	}
	slices.Sort(names)
	return names
}

func BuildPVC(volume dorisv1.PersistentVolume, labels map[string]string, namespace, stsName, ordinal string) corev1.PersistentVolumeClaim {
	annotations := buildPVCAnnotations(volume)

	pvc := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        BuildPVCName(stsName, ordinal, volume.Name),
			Namespace:   namespace,
			Labels:      labels,
			Annotations: annotations,
			Finalizers:  []string{PVCFinalizerLegacy},
		},
		Spec: volume.PersistentVolumeClaimSpec,
	}
	return pvc
}

func BuildDisaggregatedPVC(
	pvcTemplate corev1.PersistentVolumeClaim,
	labels map[string]string,
	namespace, stsName, ordinal string) corev1.PersistentVolumeClaim {

	pvc := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        BuildPVCName(stsName, ordinal, pvcTemplate.Name),
			Namespace:   namespace,
			Labels:      labels,
			Annotations: pvcTemplate.Annotations,
			Finalizers:  []string{PVCFinalizerApache},
		},
		Spec: pvcTemplate.Spec,
	}
	return pvc
}

// Management and identity markers must come from the provisioning path.
// User annotations must not silently turn a native claim into a managed one.
func claimAnnotations(user map[string]string) Annotations {
	annotations := NewAnnotations(user)
	delete(annotations, PVCManagerAnnotationLegacy)
	delete(annotations, PVCManagerAnnotationApache)
	delete(annotations, PVCCreatedForCluster)
	return annotations
}

func buildPVCAnnotations(volume dorisv1.PersistentVolume) Annotations {
	annotations := claimAnnotations(volume.Annotations)
	if volume.PVCProvisioner == dorisv1.PVCProvisionerOperator {
		annotations.Add(PVCManagerAnnotationLegacy, "operator")
		annotations.Add(dorisv1.ComponentResourceHash, hash.HashObject(volume.PersistentVolumeClaimSpec))
	}

	return annotations
}

// BuildDisaggregatedPVCAnnotations finalAnnotations is a combination of user annotations and operator default annotations
func BuildDisaggregatedPVCAnnotations(volume dv1.PersistentVolume) Annotations {
	annotations := claimAnnotations(volume.Annotations)
	if volume.PVCProvisioner == dv1.PVCProvisionerOperator {
		annotations.Add(PVCManagerAnnotationApache, "operator")
		annotations.Add(dorisv1.ComponentResourceHash, hash.HashObject(volume.PersistentVolumeClaimSpec))
	}

	return annotations
}

func getDefaultDorisHome(componentType dorisv1.ComponentType) string {
	switch componentType {
	case dorisv1.Component_FE:
		return DEFAULT_ROOT_PATH + "/fe"
	case dorisv1.Component_BE, dorisv1.Component_CN:
		return DEFAULT_ROOT_PATH + "/be"
	case dorisv1.Component_Broker:
		return DEFAULT_ROOT_PATH + "/apache_hdfs_broker"
	default:
		klog.Infof("the componentType: %s have not default DORIS_HOME", componentType)
	}
	return ""
}

// DataDirectories keeps the FE single-path setting separate from BE's
// semicolon-separated list. An explicitly empty BE list denotes a compute node.
func DataDirectories(config map[string]interface{}, component dorisv1.ComponentType) []string {
	switch component {
	case dorisv1.Component_FE:
		if dir, _ := config["meta_dir"].(string); strings.TrimSpace(dir) != "" {
			// One slash only, like doris.ResolveStorageRootPath.
			return []string{strings.TrimSuffix(strings.TrimSpace(dir), "/")}
		}
		return []string{fe_meta_path}
	case dorisv1.Component_BE, dorisv1.Component_CN:
		if raw, ok := config["storage_root_path"].(string); ok {
			return doris.ResolveStorageRootPath(raw)
		}
		return []string{be_storage_path}
	}
	return nil
}

// ComponentVolumes expands the last template in addition to explicit volumes.
// Never subtract shared paths here. A conflict must remain visible to validation
// and cannot silently remove a claim from the StatefulSet or its Pod.
func ComponentVolumes(spec *dorisv1.BaseSpec, config map[string]interface{}, component dorisv1.ComponentType) []dorisv1.PersistentVolume {
	var volumes []dorisv1.PersistentVolume
	var template *dorisv1.PersistentVolume
	for i := range spec.PersistentVolumes {
		v := &spec.PersistentVolumes[i]
		if v.MountPath == "" {
			template = v
		} else {
			volumes = append(volumes, *v)
		}
	}
	if template == nil {
		return volumes
	}
	dirs := DataDirectories(config, component)
	names := doris.GetNameOfEachPath(dirs)
	for i, dir := range dirs {
		v := *template.DeepCopy()
		v.MountPath = dir
		if len(dirs) > 1 {
			// A volume name is a DNS label even when the directory isn't.
			v.Name += "-" + strings.ToLower(strings.ReplaceAll(names[i], ".", "-"))
		}
		volumes = append(volumes, v)
	}
	return volumes
}
