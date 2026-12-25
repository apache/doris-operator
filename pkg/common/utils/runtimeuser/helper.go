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
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
)

const (
	helperName  = "doris-cgroup-helper"
	configName  = "prepare-helper-config"
	controlPath = "/doris-helper"
	configPath  = "/var/lib/doris/helper-config"
)

// HelperRequirement names the first release that enables restartable init
// containers with probes by default.
const HelperRequirement = helperName + " needs Kubernetes 1.29 or later; set enableWorkloadGroup: false on an earlier version"

//go:embed helper-common.sh
var helperCommon string

//go:embed helper-config.sh
var helperConfigScript string

//go:embed helper.sh
var helperScript string

//go:embed start.sh
var startScript string

// AttachHelper adds the CPU helper when Workload Group is enabled for a
// non-root BE, CN, or Compute container. Root containers keep the privileged
// main container. It is called after configuration initializers, so the
// helper's prepared config includes persistent runtime configuration and user
// ConfigMaps.
// helperResources are both the requests and the limits of the helper. A Pod is
// Guaranteed only when every container, including restartable init sidecars,
// requests exactly its limits, so unequal values would demote a Pod whose main
// container is configured for Guaranteed QoS (and CPU Manager pinning).
var helperResources = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}

func AttachHelper(st *appsv1.StatefulSet, workloadGroup bool) error {
	return condition.Block(condition.ReasonWorkloadGroupHelperBlocked, attachHelper(st, workloadGroup))
}

func attachHelper(st *appsv1.StatefulSet, workloadGroup bool) error {
	if !workloadGroup {
		return nil
	}
	p := &st.Spec.Template.Spec
	i := mainIndex(p)
	if i < 0 {
		return nil
	}
	main := &p.Containers[i]
	if main.Name != "be" && main.Name != "compute" && main.Name != "cn" {
		return nil
	}
	if main.SecurityContext == nil || ptr.Deref(main.SecurityContext.RunAsUser, 0) == 0 {
		return nil
	}
	if ptr.Deref(main.SecurityContext.Privileged, false) {
		// Preparation rejects this in a new template and keeps it in one that
		// it adopts from an earlier Operator until the image changes.
		return nil
	}
	if main.SecurityContext.RunAsGroup == nil {
		return fmt.Errorf("HelperConfigInvalid: %s needs a resolved UID and GID", main.Name)
	}
	if p.HostPID || (p.OS != nil && p.OS.Name != corev1.Linux) ||
		(p.NodeSelector[corev1.LabelOSStable] != "" && p.NodeSelector[corev1.LabelOSStable] != string(corev1.Linux)) {
		return fmt.Errorf("HelperConfigInvalid: the CPU helper requires Linux and a Pod-local process namespace")
	}
	if len(main.Command) == 0 {
		return fmt.Errorf("HelperConfigInvalid: the Doris entrypoint command is missing")
	}
	if slices.ContainsFunc(p.InitContainers, func(c corev1.Container) bool {
		return c.Name == helperName || c.Name == configName
	}) {
		return fmt.Errorf("HelperConfigInvalid: a reserved helper init name is already in use")
	}
	for _, m := range main.VolumeMounts {
		for _, reserved := range []string{controlPath, configPath} {
			clean := path.Clean(m.MountPath)
			if clean == reserved || strings.HasPrefix(clean, reserved+"/") || strings.HasPrefix(reserved, clean+"/") || clean == "/" {
				return fmt.Errorf("HelperConfigInvalid: mount %s overlaps reserved path %s", m.MountPath, reserved)
			}
		}
	}
	for _, v := range p.Volumes {
		if v.Name == "doris-helper" || v.Name == "doris-helper-config" || v.Name == "doris-host-cgroup" {
			return fmt.Errorf("volume name %s is reserved", v.Name)
		}
	}
	source := "/etc/doris"
	for i := len(main.Env) - 1; i >= 0; i-- {
		e := main.Env[i]
		if e.Name != "CONFIGMAP_MOUNT_PATH" {
			continue
		}
		if e.ValueFrom != nil {
			return fmt.Errorf("HelperConfigInvalid: CONFIGMAP_MOUNT_PATH must be set to a static path")
		}
		if e.Value != "" {
			source = e.Value
		}
		break
	}
	if !path.IsAbs(source) {
		return fmt.Errorf("HelperConfigInvalid: CONFIGMAP_MOUNT_PATH must be an absolute path")
	}
	// Start main once the helper proves its platform and initializes the
	// control directory. Delegation then needs the main container's PID.
	p.ShareProcessNamespace = ptr.To(true)
	p.NodeSelector = maps.Clone(p.NodeSelector)
	if p.NodeSelector == nil {
		p.NodeSelector = map[string]string{}
	}
	p.NodeSelector[corev1.LabelOSStable] = string(corev1.Linux)
	p.Volumes = append(p.Volumes,
		corev1.Volume{Name: "doris-helper", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
		corev1.Volume{Name: "doris-helper-config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		corev1.Volume{Name: "doris-host-cgroup", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/sys/fs/cgroup", Type: ptr.To(corev1.HostPathDirectory)}}})
	config := corev1.Container{Name: configName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy, SecurityContext: operatorresource.UnprivilegedInitSecurityContext(main.SecurityContext), Resources: main.Resources,
		Command:                  []string{"/bin/bash", "-ec", shellCommand(helperCommon + "\n" + helperConfigScript), "prepare-helper-config", source},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts:             []corev1.VolumeMount{{Name: "doris-helper-config", MountPath: "/helper-config"}},
	}
	for _, m := range main.VolumeMounts {
		if path.Clean(m.MountPath) == path.Clean(source) {
			m.ReadOnly = true
			config.VolumeMounts = append(config.VolumeMounts, m)
		}
	}
	p.InitContainers = append(p.InitContainers, config)
	h := corev1.Container{Name: helperName, Image: main.Image, ImagePullPolicy: main.ImagePullPolicy,
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Command: []string{"/bin/bash", "-ec", shellCommand(helperCommon + "\n" + helperScript)},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext:          &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0)), RunAsNonRoot: ptr.To(false), Privileged: ptr.To(true)},
		Env:                      []corev1.EnvVar{{Name: "POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}}, {Name: "TARGET_UID", Value: strconv.FormatInt(*main.SecurityContext.RunAsUser, 10)}, {Name: "TARGET_GID", Value: strconv.FormatInt(*main.SecurityContext.RunAsGroup, 10)}},
		Resources:                corev1.ResourceRequirements{Requests: helperResources.DeepCopy(), Limits: helperResources.DeepCopy()},
		VolumeMounts:             []corev1.VolumeMount{{Name: "doris-helper", MountPath: controlPath, MountPropagation: ptr.To(corev1.MountPropagationBidirectional)}, {Name: "doris-host-cgroup", MountPath: "/host-cgroup"}},
		StartupProbe:             helperProbe("initialized", 1, 120),
		ReadinessProbe:           helperProbe("ready", 2, 1),
	}
	p.InitContainers = append(p.InitContainers, h)
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: "doris-helper", MountPath: controlPath, MountPropagation: ptr.To(corev1.MountPropagationHostToContainer)}, corev1.VolumeMount{Name: "doris-helper-config", MountPath: configPath})
	setEnv(main, "CONFIGMAP_MOUNT_PATH", configPath)
	original := append(append([]string{}, main.Command...), main.Args...)
	main.Command = []string{"/bin/bash", "-ec", shellCommand(helperCommon + "\n" + startScript), "doris-helper-start"}
	if main.TerminationMessagePolicy == "" || main.TerminationMessagePolicy == corev1.TerminationMessageReadFile {
		main.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	}
	main.Args = original
	return nil
}

func helperProbe(marker string, period, failures int32) *corev1.Probe {
	script := helperCommon + "\n" + `
read -r token _ < "/doris-helper/$1"
[[ "$token" =~ ^([1-9][0-9]{0,9}):([0-9]{1,20})$ ]]
pid=${BASH_REMATCH[1]}
start=${BASH_REMATCH[2]}
[[ "$(process_start_time /proc "$pid" 2>/dev/null)" == "$start" ]]
if [[ "$1" == ready ]]; then mountpoint -q /doris-helper/cgroup/query; fi
`
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
		Command: []string{"/bin/bash", "-ec", shellCommand(script), "doris-helper-probe", marker},
	}}, PeriodSeconds: period, FailureThreshold: failures}
}

func findHelper(pod *corev1.PodSpec) *corev1.Container {
	return findInit(pod, helperName)
}

// AdmitHelper checks a new or changed CPU helper before its rollout. The
// Normal event tells users that enableWorkloadGroup added a privileged sidecar
// to a non-root component. A rejection is returned as a blocking error with
// the WorkloadGroupHelperBlocked reason, which the cluster reconciler records
// in the status and as a Warning event.
func AdmitHelper(ctx context.Context, c client.Client, recorder record.EventRecorder, owner client.Object, st *appsv1.StatefulSet) error {
	rollout, err := CheckHelperAdmission(ctx, c, owner, st)
	if recorder == nil {
		return err
	}
	if err == nil && rollout {
		recorder.Eventf(owner, corev1.EventTypeNormal, "WorkloadGroupHelperAttached",
			"%s runs as a non-root user with enableWorkloadGroup, so the Operator adds the privileged %s sidecar; nodes need Linux cgroup v2, the CPU controller and a containerd systemd scope",
			st.Name, helperName)
	}
	return err
}

// CheckHelperAdmission checks the API server's native sidecar and privilege
// admission on the generated Pod before the first rollout of this helper.
// It reports whether the template adds or changes the helper. owner is the
// cluster that owns the StatefulSet.
func CheckHelperAdmission(ctx context.Context, c client.Client, owner client.Object, st *appsv1.StatefulSet) (bool, error) {
	template := &st.Spec.Template
	helper := findHelper(&template.Spec)
	if helper == nil {
		return false, nil
	}
	var old *appsv1.StatefulSet
	var live appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKeyFromObject(st), &live); err == nil {
		old = &live
		current := findHelper(&old.Spec.Template.Spec)
		if current != nil && slices.Equal(current.Command, helper.Command) &&
			ptr.Deref(current.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways {
			return false, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("check previous CPU helper configuration: %w", err)
	}
	pod := admissionCheckPod(c, owner, old, st, helperCheckName)
	if err := c.Create(ctx, pod, client.DryRunAll); err != nil {
		// Dry-run counts this as one more Pod. A normal rolling update
		// releases the old Pod's quota before creating its replacement.
		if old != nil && old.UID != "" && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota:") {
			return true, nil
		}
		requirement := ""
		if apierrors.IsInvalid(err) {
			// Earlier API servers reject the restart policy or the probes.
			requirement = "; " + HelperRequirement
		}
		err = fmt.Errorf("HelperAdmissionBlocked for %s: %w%s", st.Name, withoutGeneratedName(err), requirement)
		if rejectedByAPI(err) {
			return false, condition.Block(condition.ReasonWorkloadGroupHelperBlocked, err)
		}
		// Other failures, such as a timeout, can pass on retry.
		return false, err
	}
	blocked := func(format string, args ...any) (bool, error) {
		return false, condition.Block(condition.ReasonWorkloadGroupHelperBlocked, fmt.Errorf(format, args...))
	}
	admitted := findHelper(&pod.Spec)
	if admitted == nil || ptr.Deref(admitted.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways {
		return blocked("HelperPlatformUnsupported for %s: the API server removed restartable init sidecars; %s", st.Name, HelperRequirement)
	}
	if admitted.SecurityContext == nil || !ptr.Deref(admitted.SecurityContext.Privileged, false) ||
		pod.Spec.HostPID || !ptr.Deref(pod.Spec.ShareProcessNamespace, false) ||
		!slices.ContainsFunc(admitted.VolumeMounts, func(m corev1.VolumeMount) bool {
			return m.Name == "doris-host-cgroup" && m.MountPath == "/host-cgroup"
		}) ||
		!hasPropagatingMount(admitted, corev1.MountPropagationBidirectional) ||
		!slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == "doris-host-cgroup" && v.HostPath != nil && v.HostPath.Path == "/sys/fs/cgroup"
		}) {
		return blocked("HelperAdmissionBlocked for %s: admission changed helper privilege, process namespace, or cgroup mounts", st.Name)
	}
	i, j := mainIndex(&template.Spec), mainIndex(&pod.Spec)
	if i < 0 || j < 0 {
		return blocked("HelperAdmissionBlocked for %s: missing Doris main container", st.Name)
	}
	want := configuredIdentity(&template.Spec, template.Spec.Containers[i])
	main := &pod.Spec.Containers[j]
	actual := configuredIdentity(&pod.Spec, *main)
	if !ptr.Equal(want.RunAsUser, actual.RunAsUser) || !ptr.Equal(want.RunAsGroup, actual.RunAsGroup) ||
		ptr.Deref(actual.Privileged, false) || !hasPropagatingMount(main, corev1.MountPropagationHostToContainer) {
		return blocked("HelperAdmissionBlocked for %s: admission changed the Doris identity, privilege, or mount propagation", st.Name)
	}
	return true, nil
}

// helperCheckName prefixes the name that the API server generates for the
// dry-run Pod of the helper admission check.
const helperCheckName = "doris-helper-check"

var generatedCheckName = regexp.MustCompile(`(` + regexp.QuoteMeta(helperCheckName) + `|` + regexp.QuoteMeta(migrationCheckName) + `|` + regexp.QuoteMeta(priorityCheckName) + `)-[a-z0-9]+`)

// withoutGeneratedName removes the generated name of a dry-run Pod from an
// API error. The same rejection then has the same message on every reconcile,
// so that its events are merged and the status does not change.
func withoutGeneratedName(err error) error {
	var status *apierrors.StatusError
	if !errors.As(err, &status) {
		return err
	}
	stable := status.ErrStatus.DeepCopy()
	stable.Message = generatedCheckName.ReplaceAllString(stable.Message, "$1")
	if stable.Details != nil {
		stable.Details.Name = generatedCheckName.ReplaceAllString(stable.Details.Name, "$1")
	}
	return &apierrors.StatusError{ErrStatus: *stable}
}

func hasPropagatingMount(c *corev1.Container, propagation corev1.MountPropagationMode) bool {
	return slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "doris-helper" && m.MountPath == controlPath && ptr.Deref(m.MountPropagation, "") == propagation
	})
}
