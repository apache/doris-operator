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
	"fmt"
	"slices"
	"strings"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/hash"
	"github.com/apache/doris-operator/pkg/common/utils/metadata"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	defaultRollingUpdateStartPod int32 = 0
)

// ManagedPodLabelKeys records which extra Pod labels the Operator may remove.
// The annotation lives on the StatefulSet so adopting existing labels does not
// change the Pod template or trigger a rollout.
const ManagedPodLabelKeys = "doris.disaggregated.cluster/managed-pod-label-keys"

func TrackPodLabels(st *appv1.StatefulSet) {
	var keys []string
	for key := range st.Spec.Template.Labels {
		if _, required := st.Spec.Selector.MatchLabels[key]; !required {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		delete(st.Annotations, ManagedPodLabelKeys)
		return
	}
	slices.Sort(keys)
	// Commas are not valid in Kubernetes label keys.
	metav1.SetMetaDataAnnotation(&st.ObjectMeta, ManagedPodLabelKeys, strings.Join(keys, ","))
}

// RemovedPodLabels distinguishes deleted user labels from labels injected by
// other controllers, which are invisible to the normal template comparison.
func RemovedPodLabels(desired, live *appv1.StatefulSet) []string {
	var removed []string
	if keys := live.Annotations[ManagedPodLabelKeys]; keys != "" {
		for _, key := range strings.Split(keys, ",") {
			if _, exists := live.Spec.Template.Labels[key]; !exists {
				continue
			}
			if _, keep := desired.Spec.Template.Labels[key]; !keep {
				removed = append(removed, key)
			}
		}
	}
	return removed
}

// NewStatefulSet construct statefulset.
func NewStatefulSet(dcr *v1.DorisCluster, config map[string]interface{}, componentType v1.ComponentType) appv1.StatefulSet {
	bSpec := getBaseSpecFromCluster(dcr, componentType)
	orf := metav1.OwnerReference{
		APIVersion: dcr.APIVersion,
		Kind:       dcr.Kind,
		Name:       dcr.Name,
		UID:        dcr.UID,
	}

	selector := metav1.LabelSelector{
		MatchLabels: v1.GenerateStatefulSetSelector(dcr, componentType),
	}

	var volumeClaimTemplates []corev1.PersistentVolumeClaim

	_, _, sharedPaths := BuildSharedVolumesAndVolumeMounts(dcr.Spec.SharedPersistentVolumeClaims, componentType)
	dorisPersistentVolumes, _ := GenerateEveryoneMountPathDorisPersistentVolume(bSpec, sharedPaths, config, componentType)
	for _, dorisPersistentVolume := range dorisPersistentVolumes {
		pvc := corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        dorisPersistentVolume.Name,
				Annotations: buildPVCAnnotations(dorisPersistentVolume),
			},
			Spec: dorisPersistentVolume.PersistentVolumeClaimSpec,
		}

		volumeClaimTemplates = append(volumeClaimTemplates, pvc)
	}

	st := appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       dcr.Namespace,
			Name:            v1.GenerateComponentStatefulSetName(dcr, componentType),
			Labels:          v1.GenerateStatefulSetLabels(dcr, componentType),
			OwnerReferences: []metav1.OwnerReference{orf},
		},

		Spec: appv1.StatefulSetSpec{
			Replicas:             bSpec.Replicas,
			Selector:             &selector,
			Template:             NewPodTemplateSpec(dcr, config, componentType),
			VolumeClaimTemplates: volumeClaimTemplates,
			ServiceName:          v1.GenerateInternalCommunicateServiceName(dcr, componentType),
			RevisionHistoryLimit: metadata.GetInt32Pointer(5),
			UpdateStrategy: appv1.StatefulSetUpdateStrategy{
				Type: appv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appv1.RollingUpdateStatefulSetStrategy{
					Partition: metadata.GetInt32Pointer(defaultRollingUpdateStartPod),
				},
			},

			PodManagementPolicy: appv1.ParallelPodManagement,
		},
	}

	return st
}

// StatefulSetDeepEqual preserves compatible DCR pod templates across operator upgrades.
func StatefulSetDeepEqual(new, old *appv1.StatefulSet, excludeReplicas bool) bool {
	if StatefulsetDeepEqualWithKey(new, old, v1.ComponentResourceHash, excludeReplicas) {
		return true
	}
	candidate := new.DeepCopy()
	changed := false
	for i := range candidate.Spec.Template.Spec.Containers {
		container := &candidate.Spec.Template.Spec.Containers[i]
		switch v1.ComponentType(container.Name) {
		case v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker:
		default:
			continue
		}
		for j := range old.Spec.Template.Spec.Containers {
			previous := &old.Spec.Template.Spec.Containers[j]
			if previous.Name != container.Name {
				continue
			}
			if preserveLegacyConfigEnv(container, previous) {
				changed = true
			}
			if preserveLegacyReadinessCommand(container.ReadinessProbe, previous.ReadinessProbe) {
				changed = true
			}
			break
		}
	}
	// Check both exceptions together. Scaling can reuse the live pod template,
	// while any other managed difference keeps the desired template intact.
	if !changed || !StatefulsetDeepEqualWithKey(candidate, old, v1.ComponentResourceHash, true) {
		return false
	}
	new.Spec.Template.Spec.Containers = candidate.Spec.Template.Spec.Containers
	return StatefulsetDeepEqualWithKey(new, old, v1.ComponentResourceHash, excludeReplicas)
}

func preserveLegacyConfigEnv(container, previous *corev1.Container) bool {
	// Only surplus copies of the operator's literal mount path are compatible.
	mount := corev1.EnvVar{Name: config_env_name, Value: config_env_path}
	var other []corev1.EnvVar
	count := 0
	for _, env := range container.Env {
		if env.Name != config_env_name {
			other = append(other, env)
			continue
		}
		if env != mount {
			return false
		}
		count++
	}
	var compatible []corev1.EnvVar
	liveCount := 0
	for _, env := range previous.Env {
		if env.Name == config_env_name {
			if env != mount {
				return false
			}
			compatible = append(compatible, mount)
			liveCount++
		} else {
			if len(other) == 0 {
				return false
			}
			compatible = append(compatible, other[0])
			other = other[1:]
		}
	}
	if len(other) != 0 || liveCount < 2 || liveCount <= count {
		return false
	}
	container.Env = compatible
	return true
}

func preserveLegacyReadinessCommand(desired, live *corev1.Probe) bool {
	if desired == nil || live == nil || desired.Exec == nil || live.Exec == nil {
		return false
	}
	cmd := desired.Exec.Command
	const dns = `host=$(hostname -f); (getent hosts "$host" >/dev/null 2>&1 || nslookup "$host" >/dev/null 2>&1) && `
	const curl = "curl --fail --silent --output /dev/null "
	var script string
	switch {
	case len(cmd) == 6 && slices.Equal(cmd[:4], []string{"bash", "-c", fqdnReadinessScript, "doris-readiness-probe"}):
		script = dns + curl + "http://$host:" + cmd[4] + cmd[5]
	case len(cmd) == 9 && slices.Equal(cmd[:4], []string{"bash", "-c", fqdnTLSReadinessScript, "doris-readiness-probe"}):
		script = fmt.Sprintf(dns+curl+"--cacert %s --cert %s --key %s https://$host:%s%s", cmd[4], cmd[5], cmd[6], cmd[7], cmd[8])
	case len(cmd) == 12 && slices.Equal(cmd[:6], []string{"curl", "--fail", "--silent", "--output", "/dev/null", "--cacert"}) &&
		cmd[7] == "--cert" && cmd[9] == "--key" && strings.HasPrefix(cmd[11], "https://localhost:"):
		script = strings.Join(cmd, " ")
	default:
		return false
	}
	// Never install a generated shell command. Retain only the exact live argv.
	if !slices.Equal(live.Exec.Command, []string{"bash", "-c", script}) {
		return false
	}
	desired.Exec.Command = slices.Clone(live.Exec.Command)
	return true
}

func StatefulsetDeepEqualWithKey(new, old *appv1.StatefulSet, annoKey string, excludeReplicas bool) bool {
	if annoKey == "" {
		annoKey = v1.ComponentResourceHash
	}
	// Avoid an unrequested rollout when upgrading the Operator or scaling.
	// A subsequent change to the Pod template adopts the scoped rules.
	if new.Spec.Template.Spec.Affinity != nil && old.Spec.Template.Spec.Affinity != nil && !equality.Semantic.DeepEqual(new.Spec.Template.Spec.Affinity, old.Spec.Template.Spec.Affinity) {
		candidate := normalizedPodTemplate(new.Spec.Template, new.Spec.Template)
		if legacyAffinity(&candidate) && equality.Semantic.DeepEqual(candidate, normalizedPodTemplate(old.Spec.Template, new.Spec.Template)) {
			new.Spec.Template.Spec.Affinity = old.Spec.Template.Spec.Affinity.DeepCopy()
		}
	}
	annotations := NewAnnotations(Annotations(new.Annotations))
	annotations[annoKey] = hash.HashObject(statefulSetHashObject(new, excludeReplicas))
	new.Annotations = annotations
	if new.Name != old.Name || new.Namespace != old.Namespace {
		return false
	}
	if !excludeReplicas && ptr.Deref(new.Spec.Replicas, int32(1)) != ptr.Deref(old.Spec.Replicas, int32(1)) {
		return false
	}
	if new.Spec.ServiceName != old.Spec.ServiceName || !equality.Semantic.DeepEqual(new.Spec.Selector, old.Spec.Selector) {
		return false
	}
	for key, value := range new.Labels {
		if actual, ok := old.Labels[key]; !ok || actual != value {
			return false
		}
	}
	if len(RemovedPodLabels(new, old)) != 0 || !statefulSetStrategyEqual(new.Spec.UpdateStrategy, old.Spec.UpdateStrategy) {
		return false
	}
	return equality.Semantic.DeepEqual(normalizedPodTemplate(new.Spec.Template, new.Spec.Template), normalizedPodTemplate(old.Spec.Template, new.Spec.Template)) &&
		equality.Semantic.DeepEqual(normalizedClaimTemplates(new.Spec.VolumeClaimTemplates), normalizedClaimTemplates(old.Spec.VolumeClaimTemplates))
}

// hashStatefulsetObject contains the info for hash comparison.
type hashStatefulsetObject struct {
	name                 string
	namespace            string
	labels               map[string]string
	selector             metav1.LabelSelector
	podTemplate          corev1.PodTemplateSpec
	serviceName          string
	volumeClaimTemplates []corev1.PersistentVolumeClaim
	replicas             int32
}

// StatefulsetHashObject construct the hash spec for deep equals to exist statefulset.
func statefulSetHashObject(st *appv1.StatefulSet, excludeReplica bool) hashStatefulsetObject {
	//set -1 for the initial is zero.
	replicas := int32(-1)
	if !excludeReplica {
		if st.Spec.Replicas != nil {
			replicas = *st.Spec.Replicas
		}
	}
	selector := metav1.LabelSelector{}
	if st.Spec.Selector != nil {
		selector = *st.Spec.Selector
	}

	return hashStatefulsetObject{
		name:                 st.Name,
		namespace:            st.Namespace,
		labels:               st.Labels,
		selector:             selector,
		podTemplate:          st.Spec.Template,
		serviceName:          st.Spec.ServiceName,
		volumeClaimTemplates: st.Spec.VolumeClaimTemplates,
		replicas:             replicas,
	}
}

// MergeStatefulSets merge exist statefulset and new statefulset.
func MergeStatefulSets(new *appv1.StatefulSet, old appv1.StatefulSet) {
	MergeMetadata(&new.ObjectMeta, old.ObjectMeta)
}
