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
	"encoding/json"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/hash"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// TemplateRecordAnnotation holds a templateRecord. It lives on the StatefulSet
// because a change of the Pod template would replace the Pods.
const TemplateRecordAnnotation = "doris.apache.org/template-record"

// These annotations are set while the Operator itself replaces the Pods of a
// disaggregated cluster.
const (
	ComputeGroupActionAnnotation = "doris.disaggregated.cluster/graceful-action"
	FrontendActionAnnotation     = "doris.disaggregated.cluster/fe-graceful-action"
)

// templateRecord notes how the live Pod template differed from the cluster
// when this Operator last wrote the StatefulSet. Without a valid record, an
// earlier Operator wrote it last. That Operator computed another shutdown limit,
// and it patched the template, so a setting that was removed from the cluster
// stayed. The first comparison accepts the limit, and the settings if their
// removal has to wait, instead of replacing the Pods. Later comparisons accept
// only the recorded ones, so new changes and manual edits are not missed.
type templateRecord struct {
	// Writer identifies the last write. After a rollback, an earlier Operator
	// writes the StatefulSet without updating the record, which ends its
	// validity.
	Writer string `json:"writer"`
	// Kept maps each accepted path to the value that the cluster asked for,
	// or null if the cluster did not declare the setting.
	Kept map[string]any `json:"kept,omitempty"`
	// Paused is the update revision of a rollout that was halted by hand
	// before this Operator took over.
	Paused string `json:"paused,omitempty"`
}

// GracefulRuntimeVolume is the volume in which the Operator notes that the BE of a
// compute group shuts down.
const GracefulRuntimeVolume = "doris-graceful-runtime"

// portsPath is the path of the ports of the component container in Kept.
const portsPath = "spec.containers.ports"

// templateHashPrefix distinguishes the component hashes of this Operator from
// those of earlier ones.
const templateHashPrefix = "v2-"

// templateWriter returns the component hash of the last write, which is empty
// after the creation of some StatefulSets. An earlier Operator returns to a
// former hash when a change of the cluster is reverted, while the change can
// leave settings behind. Its writes are therefore identified by the Pod
// template as well.
func templateWriter(st *appsv1.StatefulSet) string {
	writer := st.Annotations[v1.ComponentResourceHash] + st.Annotations[dv1.DisaggregatedSpecHashValueAnnotation]
	if writer != "" && !strings.HasPrefix(writer, templateHashPrefix) {
		writer += "/" + hash.HashObject(st.Spec.Template.Spec)
	}
	return writer
}

func readTemplateRecord(live *appsv1.StatefulSet) *templateRecord {
	record := &templateRecord{}
	raw := live.Annotations[TemplateRecordAnnotation]
	if raw == "" || json.Unmarshal([]byte(raw), record) != nil || record.Writer != templateWriter(live) {
		return nil
	}
	return record
}

// accepts reports whether the live template may keep a setting for which the
// cluster asks for another value.
func (r *templateRecord) accepts(path string, asked any) bool {
	if r == nil {
		return true
	}
	recorded, ok := r.Kept[path]
	return ok && reflect.DeepEqual(recorded, asked)
}

// RecordTemplate updates the record on next, which is about to replace live.
func RecordTemplate(desired, live, next *appsv1.StatefulSet) {
	record := templateRecord{Writer: templateWriter(next)}
	// A write that changes the Pod template also ends a halted rollout.
	if kept, ok := keptSettings(desired, live); ok {
		record.Kept = kept
		if RolloutPaused(live) {
			if rolloutUnknown(live) {
				return
			}
			record.Paused = live.Status.UpdateRevision
		}
	}
	data, _ := json.Marshal(record)
	metav1.SetMetaDataAnnotation(&next.ObjectMeta, TemplateRecordAnnotation, string(data))
}

// KeepsPodTemplate reports whether the live Pod template stays as it is. A
// write of other fields, such as replicas, must then leave it alone.
func KeepsPodTemplate(desired, live *appsv1.StatefulSet) bool {
	_, ok := keptSettings(desired, live)
	return ok
}

// KeptSettings names the recorded settings in which the live Pod template
// differs from the cluster until the next change of the template.
func KeptSettings(live *appsv1.StatefulSet) []string {
	record := readTemplateRecord(live)
	if record == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(record.Kept))
}

// DeclaredPorts returns by name the ports that the component container of a Pod of
// live declares. It leaves out those that are recorded as wrong.
func DeclaredPorts(live *appsv1.StatefulSet, pod *corev1.Pod) map[string]int32 {
	right, declared := map[string]int32{}, map[string]int32{}
	if record := readTemplateRecord(live); record != nil {
		var ports []corev1.ContainerPort
		convertJSON(record.Kept[portsPath], &ports)
		for _, port := range ports {
			right[port.Name] = port.ContainerPort
		}
	}
	for _, container := range pod.Spec.Containers {
		if container.Name != live.Spec.Template.Spec.Containers[0].Name {
			continue
		}
		for _, port := range container.Ports {
			if number, ok := right[port.Name]; !ok || number == port.ContainerPort {
				declared[port.Name] = port.ContainerPort
			}
		}
	}
	return declared
}

// RolloutPaused reports a rollout that an administrator halted with a
// partition or OnDelete before this Operator took over. The rollout stays
// halted until the next change of the Pod template.
func RolloutPaused(live *appsv1.StatefulSet) bool {
	strategy := live.Spec.UpdateStrategy
	if strategy.Type != appsv1.OnDeleteStatefulSetStrategyType &&
		(strategy.RollingUpdate == nil || ptr.Deref(strategy.RollingUpdate.Partition, 0) == 0) {
		return false
	}
	if live.Annotations[ComputeGroupActionAnnotation]+live.Annotations[FrontendActionAnnotation] != "" {
		return false
	}
	if rolloutUnknown(live) {
		return true
	}
	record, status := readTemplateRecord(live), live.Status
	return status.UpdateRevision != "" && status.UpdatedReplicas < status.Replicas &&
		(record == nil || record.Paused == status.UpdateRevision)
}

// rolloutUnknown reports a StatefulSet of an earlier Operator whose status
// does not show yet whether its rollout is halted.
func rolloutUnknown(live *appsv1.StatefulSet) bool {
	return readTemplateRecord(live) == nil && live.Status.ObservedGeneration < live.Generation
}

// losesData reports an FE, BE or CN that can have metadata or data inside its
// Pods, because it has no persistent volume or only one for the logs. A CN
// stores tablets unless its be.conf makes it a computation node.
func losesData(live *appsv1.StatefulSet) bool {
	return statefulContainer(live) != nil && len(dataMounts(live)) == 0
}

func statefulContainer(live *appsv1.StatefulSet) *corev1.Container {
	names := []string{string(v1.Component_FE), string(v1.Component_BE), string(v1.Component_CN)}
	containers := live.Spec.Template.Spec.Containers
	for i := range containers {
		if slices.Contains(names, containers[i].Name) {
			return &containers[i]
		}
	}
	return nil
}

// dataMounts returns the mounts of the persistent volumes of an FE, BE or CN,
// except the one for the logs.
func dataMounts(live *appsv1.StatefulSet) []corev1.VolumeMount {
	container := statefulContainer(live)
	if container == nil {
		return nil
	}
	var mounts []corev1.VolumeMount
	for _, mount := range container.VolumeMounts {
		if path.Base(mount.MountPath) != "log" && slices.ContainsFunc(live.Spec.VolumeClaimTemplates,
			func(claim corev1.PersistentVolumeClaim) bool { return claim.Name == mount.Name }) {
			mounts = append(mounts, mount)
		}
	}
	return mounts
}

// keptSettings compares the live Pod template with the desired one. It returns
// true if no Pod has to be replaced, and the accepted differences by path with
// the values that the cluster asks for.
func keptSettings(desired, live *appsv1.StatefulSet) (map[string]any, bool) {
	want := normalizedPodTemplate(desired.Spec.Template, desired.Spec.Template)
	have := normalizedPodTemplate(live.Spec.Template, desired.Spec.Template)
	if equality.Semantic.DeepEqual(want, have) {
		return nil, len(RemovedPodLabels(desired, live)) == 0
	}
	kept, record := map[string]any{}, readTemplateRecord(live)
	var asked, found map[string]any
	convertJSON(want, &asked)
	convertJSON(have, &found)
	// The cluster definition decides, so a setting that it does not declare
	// goes at once. It only waits for the next change of the template where new
	// Pods would do harm.
	if RolloutPaused(live) || losesData(live) {
		acceptUndeclared("", asked, found, record, kept)
		acceptConfigured(asked, found, record, kept)
	}
	// Earlier Operators computed another limit from the same configuration.
	const grace = "terminationGracePeriodSeconds"
	askedPod, foundPod := asked["spec"].(map[string]any), found["spec"].(map[string]any)
	if value := askedPod[grace]; foundPod[grace] != value && record.accepts("spec."+grace, value) {
		foundPod[grace], kept["spec."+grace] = value, value
	}
	acceptMissingPort(asked, found, record, kept)
	acceptEarlierRelease(asked, found, record, kept)
	have = corev1.PodTemplateSpec{}
	convertJSON(found, &have)
	return kept, equality.Semantic.DeepEqual(want, have) && len(RemovedPodLabels(desired, live)) == 0
}

// acceptConfigured accepts the settings of the component container that depend
// on its configuration file. Earlier Operators took them from the file that the
// cluster lists first, which is not always the one that Doris reads, or took a
// file that they could not read as empty.
func acceptConfigured(asked, found map[string]any, record *templateRecord, kept map[string]any) {
	next := asked["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	accept := func(live map[string]any, list, name, field string) {
		value, current := listEntry(next, list, name), listEntry(live, list, name)
		path := "spec.containers." + list + "." + name
		if value == nil || current == nil || reflect.DeepEqual(current[field], value[field]) || !record.accepts(path, value[field]) {
			return
		}
		current[field], kept[path] = value[field], value[field]
	}
	for _, container := range found["spec"].(map[string]any)["containers"].([]any) {
		live := container.(map[string]any)
		if live["name"] != next["name"] {
			continue
		}
		for _, field := range []string{"ports", "livenessProbe", "readinessProbe", "startupProbe"} {
			value, path := next[field], "spec.containers."+field
			if reflect.DeepEqual(live[field], value) || !record.accepts(path, value) {
				continue
			}
			live[field], kept[path] = value, value
		}
		accept(live, "env", KRB5_CONFIG, "value")
		volumes, _ := asked["spec"].(map[string]any)["volumes"].([]any)
		for _, volume := range volumes {
			if volume := volume.(map[string]any); volume["emptyDir"] != nil {
				accept(live, "volumeMounts", volume["name"].(string), "mountPath")
			}
		}
	}
}

// acceptMissingPort accepts that the component container does not declare the
// Arrow Flight port. Earlier Operators left it out if they could not read the
// configuration file, which sets it by default. The Service has the port, and
// Kubernetes does not need the declaration in the Pod.
func acceptMissingPort(asked, found map[string]any, record *templateRecord, kept map[string]any) {
	const path = portsPath
	next, _ := asked["spec"].(map[string]any)["containers"].([]any)
	live, _ := found["spec"].(map[string]any)["containers"].([]any)
	if len(next) == 0 || len(live) == 0 {
		return
	}
	component := next[0].(map[string]any)
	ports, _ := component["ports"].([]any)
	others := slices.DeleteFunc(slices.Clone(ports), func(port any) bool {
		return port.(map[string]any)["name"] == GetPortKey(ARROW_FLIGHT_SQL_PORT)
	})
	for _, container := range live {
		if container := container.(map[string]any); container["name"] == component["name"] && len(others) < len(ports) &&
			reflect.DeepEqual(container["ports"], others) && record.accepts(path, component["ports"]) {
			container["ports"], kept[path] = component["ports"], component["ports"]
		}
	}
}

// acceptEarlierRelease accepts what releases before 26.0.0 wrote differently for
// the same cluster. The running Pods work without it:
//   - the variables that this Operator adds for the lookup of the hostname and for
//     the address mode, and the volume for the shutdown of a compute group,
//   - the 360 seconds that a component has at least to start, which were 300,
//   - the lookup of the hostname in the readiness probe.
func acceptEarlierRelease(asked, found map[string]any, record *templateRecord, kept map[string]any) {
	askedPod, foundPod := asked["spec"].(map[string]any), found["spec"].(map[string]any)
	containers, _ := askedPod["containers"].([]any)
	if len(containers) == 0 {
		return
	}
	next := containers[0].(map[string]any)
	live := listEntry(foundPod, "containers", next["name"].(string))
	if live == nil {
		return
	}
	const container = "spec.containers."
	variables := map[string]any{DNS_READY_TIMEOUT: DEFAULT_DNS_READY_TIMEOUT, DNS_READY_INTERVAL: DEFAULT_DNS_READY_INTERVAL, HOST_TYPE: START_MODEL_FQDN}
	acceptMissing := func(next, live map[string]any, path, list string) {
		wanted, _ := next[list].([]any)
		for i, entry := range wanted {
			entry := entry.(map[string]any)
			name := entry["name"].(string)
			// The user can set the same variables.
			if value, ok := variables[name]; name != GracefulRuntimeVolume && (!ok || value != entry["value"]) {
				continue
			}
			current, _ := live[list].([]any)
			if i > len(current) || i < len(current) && reflect.DeepEqual(current[i], wanted[i]) || !record.accepts(path+list+"."+name, wanted[i]) {
				continue
			}
			live[list], kept[path+list+"."+name] = slices.Insert(slices.Clone(current), i, wanted[i]), wanted[i]
		}
	}
	acceptMissing(askedPod, foundPod, "spec.", "volumes")
	acceptMissing(next, live, container, "volumeMounts")
	acceptMissing(next, live, container, "env")

	acceptProbe := func(name string, update func(*corev1.Probe)) {
		var probe *corev1.Probe
		convertJSON(live[name], &probe)
		if probe == nil || reflect.DeepEqual(live[name], next[name]) || !record.accepts(container+name, next[name]) {
			return
		}
		update(probe)
		var updated map[string]any
		convertJSON(probe, &updated)
		if reflect.DeepEqual(updated, next[name]) {
			live[name], kept[container+name] = next[name], next[name]
		}
	}
	acceptProbe("startupProbe", func(probe *corev1.Probe) {
		// The probe runs every 5 seconds.
		if probe.FailureThreshold >= 300/5 {
			probe.FailureThreshold = max(probe.FailureThreshold, 360/5)
		}
	})
	acceptProbe("readinessProbe", func(probe *corev1.Probe) {
		if get := probe.HTTPGet; get != nil {
			probe.ProbeHandler = buildFQDNReadinessExecProbe("", nil, get.Port.IntVal, get.Path).ProbeHandler
		}
	})
}

// listEntry returns the entry with a name from a list of a container, or nil.
func listEntry(container map[string]any, list, name string) map[string]any {
	entries, _ := container[list].([]any)
	for _, entry := range entries {
		if entry := entry.(map[string]any); entry["name"] == name {
			return entry
		}
	}
	return nil
}

func convertJSON(from, to any) {
	data, _ := json.Marshal(from)
	_ = json.Unmarshal(data, to)
}

// acceptUndeclared drops the accepted settings that the cluster does not
// declare from found. A patch always replaces whole lists, so only the fields
// of nested objects can be left over.
func acceptUndeclared(path string, asked, found map[string]any, record *templateRecord, kept map[string]any) {
	for key, value := range found {
		next, declared := asked[key]
		if !declared {
			if record.accepts(path+key, nil) {
				delete(found, key)
				kept[path+key] = nil
			}
			continue
		}
		a, isObject := next.(map[string]any)
		b, wasObject := value.(map[string]any)
		if isObject && wasObject {
			acceptUndeclared(path+key+".", a, b, record, kept)
		}
	}
}
