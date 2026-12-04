// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sub "github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type manifest struct {
	object *unstructured.Unstructured
	maps   []corev1.ConfigMap
}

func readManifest(filename string) (manifest, error) {
	file, err := os.Open(filename)
	if err != nil {
		return manifest{}, err
	}
	defer file.Close()
	return decodeManifest(file)
}

func decodeManifest(input io.Reader) (manifest, error) {
	var result manifest
	decoder := yaml.NewYAMLOrJSONDecoder(input, 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return manifest{}, fmt.Errorf("decode manifest: %w", err)
		}
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var meta metav1.TypeMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			return manifest{}, err
		}
		switch meta.Kind {
		case "DorisCluster", "DorisDisaggregatedCluster":
			if meta.Kind == "DorisCluster" && meta.APIVersion != v1.GroupVersion.String() ||
				meta.Kind == "DorisDisaggregatedCluster" && meta.APIVersion != dv1.GroupVersion.String() {
				return manifest{}, fmt.Errorf("unsupported API version for %s: %s", meta.Kind, meta.APIVersion)
			}
			if result.object != nil {
				return manifest{}, fmt.Errorf("provide exactly one Doris cluster manifest")
			}
			result.object = &unstructured.Unstructured{}
			if err := result.object.UnmarshalJSON(raw); err != nil {
				return manifest{}, err
			}
		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := json.Unmarshal(raw, &cm); err != nil {
				return manifest{}, err
			}
			result.maps = append(result.maps, cm)
		}
	}
	if result.object == nil || result.object.GetName() == "" {
		return manifest{}, fmt.Errorf("provide a named DorisCluster or DorisDisaggregatedCluster")
	}
	return result, nil
}

func (m manifest) configMaps(namespace string) map[client.ObjectKey]*corev1.ConfigMap {
	result := make(map[client.ObjectKey]*corev1.ConfigMap, len(m.maps))
	for _, cm := range m.maps {
		if cm.Namespace == "" {
			cm.Namespace = namespace
		}
		result[client.ObjectKeyFromObject(&cm)] = cm.DeepCopy()
	}
	return result
}

func getConfigMap(ctx context.Context, api client.Reader, maps map[client.ObjectKey]*corev1.ConfigMap, key client.ObjectKey) (*corev1.ConfigMap, error) {
	if cm := maps[key]; cm != nil {
		return cm, nil
	}
	var cm corev1.ConfigMap
	if err := api.Get(ctx, key, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

type component struct {
	name, namespace   string
	be, workloadGroup bool
	systemInit        resource.BESystemInitPolicy
	template          corev1.PodTemplateSpec
	claims            []corev1.PersistentVolumeClaim
}

func (c component) admissionPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		GenerateName: "doris-preflight-", Namespace: c.namespace, Labels: c.template.Labels, Annotations: c.template.Annotations,
	}, Spec: *c.template.Spec.DeepCopy()}
}

func buildComponents(ctx context.Context, api client.Reader, object *unstructured.Unstructured, maps map[client.ObjectKey]*corev1.ConfigMap) ([]component, *dv1.FDB, error) {
	raw, err := object.MarshalJSON()
	if err != nil {
		return nil, nil, err
	}
	if object.GetKind() == "DorisDisaggregatedCluster" {
		var cluster dv1.DorisDisaggregatedCluster
		if err := json.Unmarshal(raw, &cluster); err != nil {
			return nil, nil, err
		}
		return disaggregatedComponents(ctx, api, maps, &cluster)
	}
	var cluster v1.DorisCluster
	if err := json.Unmarshal(raw, &cluster); err != nil {
		return nil, nil, err
	}
	var components []component
	if cluster.Spec.FeSpec == nil {
		return nil, nil, fmt.Errorf("spec.feSpec is required for preflight")
	}
	type integratedItem struct {
		kind                v1.ComponentType
		name                string
		base                *v1.BaseSpec
		mode                *string
		skip, workloadGroup bool
	}
	items := []integratedItem{{v1.Component_FE, "spec.feSpec", &cluster.Spec.FeSpec.BaseSpec, nil, false, false}}
	if spec := cluster.Spec.BeSpec; spec != nil {
		items = append(items, integratedItem{v1.Component_BE, "spec.beSpec", &spec.BaseSpec, spec.SystemInitMode, spec.SkipDefaultSystemInit, spec.EnableWorkloadGroup})
	}
	if spec := cluster.Spec.CnSpec; spec != nil {
		items = append(items, integratedItem{v1.Component_CN, "spec.cnSpec", &spec.BaseSpec, spec.SystemInitMode, spec.SkipDefaultSystemInit, false})
	}
	for _, item := range items {
		var configMaps []*corev1.ConfigMap
		for _, ref := range resource.GetMountConfigMapInfo(item.base.ConfigMapInfo) {
			cm, err := getConfigMap(ctx, api, maps, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.ConfigMapName})
			if err != nil {
				return nil, nil, fmt.Errorf("%s ConfigMap %s: %w", item.name, ref.ConfigMapName, err)
			}
			configMaps = append(configMaps, cm)
		}
		config := make(map[string]interface{})
		if len(configMaps) != 0 {
			var err error
			config, err = resource.ResolveConfigMaps(configMaps, item.kind)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", item.name, err)
			}
		}
		template := resource.NewPodTemplateSpec(&cluster, config, item.kind)
		main := resource.NewBaseMainContainer(&cluster, config, item.kind)
		main.Name = string(item.kind)
		main.SecurityContext = item.base.ContainerSecurityContext.DeepCopy()
		if item.workloadGroup {
			if main.SecurityContext == nil {
				main.SecurityContext = &corev1.SecurityContext{}
			}
			main.SecurityContext.Privileged = ptr.To(true)
		}
		template.Spec.Containers = []corev1.Container{main}
		var policy resource.BESystemInitPolicy
		if item.kind != v1.Component_FE {
			var err error
			policy, err = resource.ApplyBESystemInit(&template.Spec, item.mode, item.skip, config)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", item.name, err)
			}
		}
		if item.kind == v1.Component_BE {
			resource.UseNewDefaultInitContainerImage(&template)
		}
		_, _, sharedPaths := resource.BuildSharedVolumesAndVolumeMounts(cluster.Spec.SharedPersistentVolumeClaims, item.kind)
		volumes, err := resource.GenerateEveryoneMountPathDorisPersistentVolume(item.base, sharedPaths, config, item.kind)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", item.name, err)
		}
		var claims []corev1.PersistentVolumeClaim
		for _, volume := range volumes {
			claims = append(claims, corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: volume.Name, Annotations: volume.Annotations}, Spec: volume.PersistentVolumeClaimSpec})
		}
		components = append(components, component{item.name, cluster.Namespace, item.kind != v1.Component_FE,
			item.workloadGroup, policy, template, claims})
	}
	return components, nil, nil
}

func disaggregatedComponents(ctx context.Context, api client.Reader, maps map[client.ObjectKey]*corev1.ConfigMap, cluster *dv1.DorisDisaggregatedCluster) ([]component, *dv1.FDB, error) {
	var components []component
	type item struct {
		kind                           dv1.DisaggregatedComponentType
		key, containerName, configFile string
		spec                           *dv1.CommonSpec
		mode                           *string
		skip, workloadGroup            bool
	}
	items := []item{
		{dv1.DisaggregatedMS, "spec.metaService", resource.DISAGGREGATED_MS_MAIN_CONTAINER_NAME, resource.MS_RESOLVEKEY, &cluster.Spec.MetaService.CommonSpec, nil, false, false},
		{dv1.DisaggregatedFE, "spec.feSpec", resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME, resource.FE_RESOLVEKEY, &cluster.Spec.FeSpec.CommonSpec, nil, false, false},
	}
	for i := range cluster.Spec.ComputeGroups {
		group := &cluster.Spec.ComputeGroups[i]
		items = append(items, item{dv1.DisaggregatedBE, fmt.Sprintf("spec.computeGroups[%s]", group.UniqueId),
			resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME, resource.BE_RESOLVEKEY, &group.CommonSpec,
			group.SystemInitMode, group.SkipDefaultSystemInit, group.EnableWorkloadGroup})
	}
	builder := sub.DisaggregatedSubDefaultController{}
	for _, item := range items {
		var config map[string]interface{}
		for _, ref := range item.spec.ConfigMaps {
			cm, err := getConfigMap(ctx, api, maps, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name})
			if err != nil {
				return nil, nil, fmt.Errorf("%s ConfigMap %s: %w", item.key, ref.Name, err)
			}
			if content, ok := cm.Data[item.configFile]; ok && config == nil {
				home := resource.DEFAULT_ROOT_PATH + "/" + strings.ToLower(string(item.kind))
				config, err = resource.ParseDorisConfig([]byte(content), home, false)
				if err != nil {
					return nil, nil, fmt.Errorf("%s could not parse %s in ConfigMap %s", item.key, item.configFile, ref.Name)
				}
			}
		}
		template := resource.NewPodTemplateSpecWithCommonSpec(item.skip, item.spec, item.kind)
		main := resource.NewContainerWithCommonSpec(item.spec)
		main.Name = item.containerName
		main.Env = item.spec.EnvVars
		if item.workloadGroup {
			main.SecurityContext = main.SecurityContext.DeepCopy()
			if main.SecurityContext == nil {
				main.SecurityContext = &corev1.SecurityContext{}
			}
			main.SecurityContext.Privileged = ptr.To(true)
		}
		volumes, mounts, claims := builder.BuildVolumesVolumeMountsAndPVCs(config, item.kind, item.spec)
		configVolumes, configMounts := builder.BuildDefaultConfigMapVolumesVolumeMounts(item.spec.ConfigMaps)
		template.Spec.Volumes = append(template.Spec.Volumes, volumes...)
		template.Spec.Volumes = append(template.Spec.Volumes, configVolumes...)
		main.VolumeMounts = append(main.VolumeMounts, mounts...)
		main.VolumeMounts = append(main.VolumeMounts, configMounts...)
		template.Spec.Containers = []corev1.Container{main}
		var policy resource.BESystemInitPolicy
		if item.kind == dv1.DisaggregatedBE {
			var err error
			policy, err = resource.ApplyBESystemInit(&template.Spec, item.mode, item.skip, config)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", item.key, err)
			}
			resource.UseNewDefaultInitContainerImage(&template)
		}
		components = append(components, component{item.key, cluster.Namespace, item.kind == dv1.DisaggregatedBE,
			item.workloadGroup, policy, template, claims})
	}
	return components, &cluster.Spec.MetaService.FDB, nil
}
