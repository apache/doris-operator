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
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/tools/record"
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
	name, namespace string
	be              bool
	systemInit      resource.BESystemInitPolicy
	template        corev1.PodTemplateSpec
	claims          []corev1.PersistentVolumeClaim
	statefulSet     *appsv1.StatefulSet
	previous        *appsv1.StatefulSet
	renderErr       error
	migration       *v1.VolumePermissionMigration
	nodeMode        *string
	source, target  *runtimeuser.IdentityEvidence
	progress        []runtimeuser.PVCMigrationProgress
	progressErr     error
	startupChecks   string
	reminders       []string
	// claimErr stops the component because of its existing volume claims.
	// claimSize is a size that the Operator refuses.
	claimErr  error
	claimSize string
}

func (c component) admissionPod() *corev1.Pod {
	spec := c.template.Spec.DeepCopy()
	// The StatefulSet controller appends or replaces claim-template volumes
	// on each Pod. Use the first ordinal's actual claim references.
	ordinal := int32(0)
	if c.statefulSet != nil && c.statefulSet.Spec.Ordinals != nil {
		ordinal = c.statefulSet.Spec.Ordinals.Start
	}
	for _, claim := range c.claims {
		index := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == claim.Name })
		volume := corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: resource.BuildPVCName(c.statefulSet.Name, strconv.FormatInt(int64(ordinal), 10), claim.Name),
		}}}
		if index == -1 {
			spec.Volumes = append(spec.Volumes, volume)
		} else {
			spec.Volumes[index] = volume
		}
	}
	// The dry-run decodes its response into the Pod: copy the template's maps.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		GenerateName: "doris-preflight-", Namespace: c.namespace, Labels: maps.Clone(c.template.Labels), Annotations: maps.Clone(c.template.Annotations),
	}, Spec: *spec}
	// The StatefulSet controls the real Pods, and the cluster controls the
	// StatefulSet. Like the Operator's own admission checks, the dry-run Pod
	// names the same controller, so that a policy that rejects Pods without
	// an owner admits it.
	if c.previous != nil && c.previous.UID != "" {
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: c.previous.Name, UID: c.previous.UID, Controller: ptr.To(true)}}
	} else if c.statefulSet != nil && len(c.statefulSet.OwnerReferences) != 0 && c.statefulSet.OwnerReferences[0].UID != "" {
		owner := c.statefulSet.OwnerReferences[0]
		owner.Controller, owner.BlockOwnerDeletion = ptr.To(true), nil
		pod.OwnerReferences = []metav1.OwnerReference{owner}
	}
	return pod
}

func buildComponents(ctx context.Context, api *templateClient, object *unstructured.Unstructured) ([]component, *dv1.FDB, error) {
	raw, err := object.MarshalJSON()
	if err != nil {
		return nil, nil, err
	}
	if object.GetKind() == "DorisDisaggregatedCluster" {
		var cluster dv1.DorisDisaggregatedCluster
		if err := json.Unmarshal(raw, &cluster); err != nil {
			return nil, nil, err
		}
		return disaggregatedComponents(ctx, api, &cluster)
	}
	var cluster v1.DorisCluster
	if err := json.Unmarshal(raw, &cluster); err != nil {
		return nil, nil, err
	}
	if cluster.Spec.FeSpec == nil {
		return nil, nil, fmt.Errorf("spec.feSpec is required for preflight")
	}
	api.cluster = &cluster
	if err := prepareClusterPolicies(ctx, api, &cluster); err != nil {
		return nil, nil, err
	}
	type item struct {
		kind      v1.ComponentType
		key       string
		base      *v1.BaseSpec
		migration *v1.VolumePermissionMigration
		nodeMode  *string
		render    func(context.Context, *v1.DorisCluster, map[string]interface{}) (*appsv1.StatefulSet, error)
	}
	items := []item{{v1.Component_FE, "spec.feSpec", &cluster.Spec.FeSpec.BaseSpec, cluster.Spec.FeSpec.VolumePermissionMigration, nil,
		fe.New(api, discardEvents).RenderStatefulSet}}
	if spec := cluster.Spec.BeSpec; spec != nil {
		items = append(items, item{v1.Component_BE, "spec.beSpec", &spec.BaseSpec, spec.VolumePermissionMigration, spec.SystemInitMode,
			be.New(api, discardEvents).RenderStatefulSet})
	}
	if spec := cluster.Spec.CnSpec; spec != nil {
		items = append(items, item{v1.Component_CN, "spec.cnSpec", &spec.BaseSpec, spec.VolumePermissionMigration, spec.SystemInitMode,
			cn.New(api, discardEvents).RenderStatefulSet})
	}
	if spec := cluster.Spec.BrokerSpec; spec != nil && (cluster.Spec.AuthSecretProviderClass != "" || !spec.PodExtensions.Empty() || len(spec.PersistentVolumes) != 0 || resource.HasSharedVolume(&cluster, v1.Component_Broker)) {
		items = append(items, item{v1.Component_Broker, "spec.brokerSpec", &spec.BaseSpec, nil, nil, broker.New(api, discardEvents).RenderStatefulSet})
	}
	var components []component
	for _, item := range items {
		c := component{name: item.key, namespace: cluster.Namespace, be: item.kind == v1.Component_BE || item.kind == v1.Component_CN, migration: item.migration, nodeMode: item.nodeMode}
		var configMaps []*corev1.ConfigMap
		for _, ref := range resource.GetMountConfigMapInfo(item.base.ConfigMapInfo) {
			cm, err := getConfigMap(ctx, api, nil, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.ConfigMapName})
			if err != nil {
				c.renderErr = fmt.Errorf("load referenced ConfigMap %s: %w", ref.ConfigMapName, err)
				break
			}
			configMaps = append(configMaps, cm)
		}
		if c.renderErr == nil {
			config := make(map[string]interface{})
			if len(configMaps) != 0 {
				config, _, c.renderErr = resource.ResolveMountedConfigMaps(item.base, configMaps, item.kind)
			}
			if c.renderErr == nil {
				api.source, api.target, api.reminders = nil, nil, nil
				c.statefulSet, c.renderErr = item.render(ctx, &cluster, config)
				c.finish(ctx, api, &cluster, config)
			}
		}
		components = append(components, c)
	}
	return components, nil, nil
}

// Preflight renders templates with the Operator's controllers but must not
// record events. Some render paths record an event before returning an
// error, so the controllers get a recorder that drops events instead of nil.
type discardRecorder struct{}

func (discardRecorder) Event(runtime.Object, string, string, string) {}

func (discardRecorder) Eventf(runtime.Object, string, string, string, ...interface{}) {}

func (discardRecorder) AnnotatedEventf(runtime.Object, map[string]string, string, string, string, ...interface{}) {
}

var discardEvents record.EventRecorder = discardRecorder{}

func prepareClusterPolicies(ctx context.Context, c client.Client, cluster client.Object) error {
	if _, _, err := resource.ManagementClass(cluster); err != nil {
		return err
	}
	if err := feheap.EnsurePolicy(ctx, c, cluster); err != nil {
		return fmt.Errorf("FE heap policy: %w", err)
	}
	if err := runtimeconfig.EnsurePolicy(ctx, c, cluster); err != nil {
		return fmt.Errorf("runtime configuration persistence: %w", err)
	}
	return nil
}

func disaggregatedComponents(ctx context.Context, api *templateClient, cluster *dv1.DorisDisaggregatedCluster) ([]component, *dv1.FDB, error) {
	if err := cluster.ServiceNameConflicts(nil).First(); err != nil {
		return nil, nil, err
	}
	api.cluster = cluster
	if err := prepareClusterPolicies(ctx, api, cluster); err != nil {
		return nil, nil, err
	}
	base := sc.DisaggregatedSubDefaultController{K8sclient: api, APIReader: api, K8srecorder: discardEvents}
	ms := &metaservice.DisaggregatedMSController{DisaggregatedSubDefaultController: base}
	fe := &disaggregated_fe.DisaggregatedFEController{DisaggregatedSubDefaultController: base}
	be := &computegroups.DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: base}
	type item struct {
		key, configFile string
		common          *dv1.CommonSpec
		migration       *v1.VolumePermissionMigration
		nodeMode        *string
		render          func(context.Context, *dv1.DorisDisaggregatedCluster, map[string]interface{}) (*appsv1.StatefulSet, error)
	}
	items := []item{
		{"spec.metaService", resource.MS_RESOLVEKEY, &cluster.Spec.MetaService.CommonSpec, cluster.Spec.MetaService.VolumePermissionMigration, nil, ms.RenderStatefulSet},
		{"spec.feSpec", resource.FE_RESOLVEKEY, &cluster.Spec.FeSpec.CommonSpec, cluster.Spec.FeSpec.VolumePermissionMigration, nil, fe.RenderStatefulSet},
	}
	for i := range cluster.Spec.ComputeGroups {
		group := &cluster.Spec.ComputeGroups[i]
		items = append(items, item{fmt.Sprintf("spec.computeGroups[%s]", group.UniqueId), resource.BE_RESOLVEKEY,
			&group.CommonSpec, group.VolumePermissionMigration, group.SystemInitMode,
			func(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster, config map[string]interface{}) (*appsv1.StatefulSet, error) {
				return be.RenderStatefulSet(ctx, cluster, group, config)
			}})
	}
	var components []component
	for _, item := range items {
		c := component{name: item.key, namespace: cluster.Namespace, be: item.configFile == resource.BE_RESOLVEKEY, migration: item.migration, nodeMode: item.nodeMode}
		var values map[string]interface{}
		for _, ref := range item.common.ConfigMaps {
			cm, err := getConfigMap(ctx, api, nil, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name})
			if err != nil {
				c.renderErr = fmt.Errorf("load referenced ConfigMap %s: %w", ref.Name, err)
				break
			}
			if content, present := cm.Data[item.configFile]; present && values == nil {
				home := resource.DEFAULT_ROOT_PATH + "/" + strings.TrimSuffix(item.configFile, ".conf")
				if item.configFile == resource.MS_RESOLVEKEY {
					home = resource.DEFAULT_ROOT_PATH + "/ms"
				}
				values, err = resource.ParseDorisConfig([]byte(content), home, false)
				if err != nil {
					c.renderErr = resource.ConfigFileError(item.configFile, ref.Name, err)
					break
				}
			}
		}
		if c.renderErr == nil {
			api.source, api.target, api.reminders = nil, nil, nil
			c.statefulSet, c.renderErr = item.render(ctx, cluster, values)
			c.finish(ctx, api, cluster, values)
		}
		components = append(components, c)
	}
	return components, &cluster.Spec.MetaService.FDB, nil
}

func (c *component) finish(ctx context.Context, api *templateClient, owner client.Object, config map[string]interface{}) {
	if c.statefulSet == nil || c.renderErr != nil {
		return
	}
	c.template, c.claims = c.statefulSet.Spec.Template, c.statefulSet.Spec.VolumeClaimTemplates
	var old appsv1.StatefulSet
	if err := api.Get(ctx, client.ObjectKeyFromObject(c.statefulSet), &old); err == nil {
		c.previous = &old
	}
	c.source, c.target, c.reminders = api.source, api.target, api.reminders
	c.progress, c.progressErr = runtimeuser.ReadMigrationProgress(ctx, api, owner, c.statefulSet)
	c.claimSize, c.claimErr = sc.PreviewClaims(ctx, api, owner, c.statefulSet)
	uid, _ := configuredRuntimeIDs(c.template.Spec)
	if c.be {
		c.systemInit.Mode = resource.SystemInitNodePrepared
		for _, init := range c.template.Spec.InitContainers {
			if init.Name == resource.DefaultSystemInitContainerName {
				c.systemInit.Mode = resource.SystemInitOperator
				break
			}
		}
		c.startupChecks = resource.BEStartupCheckState(&c.template.Spec.Containers[0], config)
		c.systemInit.StartupCheckUnverified = c.startupChecks == "unverified"
		c.systemInit.LegacySkip = c.startupChecks == "skipped" && c.systemInit.Mode == resource.SystemInitNodePrepared
		c.systemInit.IdentityUnspecified = uid == nil
		c.systemInit.RequiresNewOperator = c.nodeMode != nil ||
			(uid != nil && *uid != 0 && c.systemInit.Mode == resource.SystemInitNodePrepared && !c.systemInit.LegacySkip)
	}
}
