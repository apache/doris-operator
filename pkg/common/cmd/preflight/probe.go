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
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/uuid"
	k8sversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type probeRunner struct {
	api     client.Client
	kube    kubernetes.Interface
	timeout time.Duration
	// pods and claims bound the probe Pods and the disposable claims of the
	// run; nil means no limit.
	pods, claims *probeLimits
	// owner owns the probe objects of the run; nil leaves them without one.
	owner *probeOwner
}

func (r *report) checkComponent(ctx context.Context, probes probeRunner, c component, live, preferAutomatic, oldOperator bool, contact string) {
	selected := c.admissionPod()
	check := c.name + " Pod admission"
	admitted := probes.api.Create(ctx, selected, client.DryRunAll)
	if admitted != nil {
		if c.previous != nil && exceededQuota(admitted) {
			r.add(pending, check, "representative Pod would exceed quota alongside the existing Pods (%s); assess actual rollout capacity", apiReason(admitted))
		} else {
			requirement := ""
			if hasHelper(c.template.Spec) && apierrors.IsInvalid(admitted) {
				requirement = "; " + runtimeuser.HelperRequirement
			}
			r.add(blocked, check, "API dry-run using the CLI identity failed (%s)%s", apiReason(admitted), requirement)
		}
	} else if hasHelper(c.template.Spec) && !hasHelper(selected.Spec) {
		r.add(blocked, check, "API admission removed restartable init sidecars; %s", runtimeuser.HelperRequirement)
	} else {
		r.add(passed, check, "API server accepted the representative Pod using the CLI identity")
	}
	if oldOperator && (hasHelper(c.template.Spec) || (c.migration != nil && ptr.Deref(c.migration.Mode, "Auto") == "VerifyOnly")) {
		r.add(blocked, c.name+" operator", "upgrade the installed Operator for the requested Workload Group helper or VerifyOnly behavior")
	}
	uid, gid := configuredRuntimeIDs(c.template.Spec)
	if !live && (uid == nil || gid == nil) {
		r.add(pending, c.name+" image identity", "use --probe to read the UID/GID values supplied by the startup image")
	}
	mainSecurity := c.template.Spec.Containers[0].SecurityContext
	privilegedMain := mainSecurity != nil && ptr.Deref(mainSecurity.Privileged, false)
	nonRoot := uid != nil && *uid != 0
	if nonRoot && privilegedMain {
		// The Operator renders this only when it keeps an existing template.
		r.add(advice, c.name, "the non-root main container of an earlier Operator release stays privileged until its image changes; later templates do not allow containerSecurityContext.privileged: true for it")
	}
	for _, reminder := range c.reminders {
		r.add(advice, c.name+" reminder", "%s", reminder)
	}
	if hasHelper(c.template.Spec) {
		r.add(advice, c.name+" Workload Group", "enableWorkloadGroup on this non-root component adds the privileged doris-cgroup-helper sidecar; it needs Kubernetes 1.29 or later, and Linux cgroup v2, the CPU controller and a containerd systemd scope on each eligible node")
	}

	automatic := c.systemInit.Mode == resource.SystemInitOperator
	useAutomatic := automatic && preferAutomatic && !oldOperator && admitted == nil
	if c.be {
		if c.systemInit.IdentityUnspecified {
			r.add(pending, c.name+" initialization", "no main-container UID was specified; the Operator uses the legacy default-init path. Set systemInitMode explicitly to choose a policy independent of the image UID")
		}
		if c.systemInit.StartupCheckUnverified {
			r.add(pending, c.name+" startup checks", "verify the effective SKIP_CHECK_ULIMIT in the BE container")
		}
		switch {
		case c.systemInit.LegacySkip:
			r.add(advice, c.name+" initialization", "skipDefaultSystemInit: true opts out of BE startup checks; verify every target node")
		case oldOperator && c.systemInit.RequiresNewOperator:
			r.add(blocked, c.name+" initialization", "upgrade the installed Operator for systemInitMode and the root default-init override")
		case automatic && !preferAutomatic:
			r.add(blocked, c.name+" initialization", "the manifest enables a privileged init container; prepare the nodes and use systemInitMode: NodePrepared")
		case automatic && admitted != nil:
			r.add(advice, c.name+" initialization", "if the namespace disallows the privileged init, prepare the nodes and recheck with systemInitMode: NodePrepared")
		case automatic:
			r.add(advice, c.name+" initialization", "Operator mode uses a privileged root default-init and leaves BE startup checks to the container")
		default:
			r.add(advice, c.name+" initialization", "NodePrepared mode uses administrator-prepared nodes and keeps BE startup checks enabled")
		}
	}
	if uid, nonRoot := resource.NonRootSystemInitialization(&c.template.Spec); nonRoot {
		instead := "prepare the node settings in advance instead"
		if c.be {
			instead = "use systemInitMode for vm.max_map_count and swap, and prepare other node settings in advance"
		}
		r.add(advice, c.name+" systemInitialization", "the custom init container runs as non-root UID %d, so commands that need root, such as sysctl, fail or are ignored; %s", uid, instead)
	}
	if c.be && !live {
		settings := "vm.max_map_count, swap and BE nofile"
		if hasHelper(c.template.Spec) {
			settings = "vm.max_map_count, swap, BE nofile, cgroup v2 and the CPU controller"
		}
		r.add(pending, c.name+" BE nodes", "use --probe or verify %s on every eligible node with %s", settings, contact)
	}
	if (c.previous != nil && len(c.previous.Spec.VolumeClaimTemplates) > 0) || len(c.progress) != 0 {
		r.add(pending, c.name+" existing volumes", "verify existing PVC contents as the target UID/GID before upgrading; live storage probes use disposable claims")
	}
	if len(c.claims) != 0 && !live {
		r.add(pending, c.name+" volumes", "use --probe to verify disposable volumes with the configured StorageClass and runtime user")
	}
	for _, volume := range c.template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil && !hasClaimTemplate(c.claims, volume.Name) {
			r.add(pending, c.name+" external volume", "verify the target user can access existing claim %s", volume.PersistentVolumeClaim.ClaimName)
		}
	}
	if !live || c.template.Spec.Containers[0].Image == "" {
		return
	}
	// The live probes of a component are independent of each other.
	var probesOf []func(*report)
	if c.be {
		probesOf = append(probesOf, func(r *report) { r.probeNodes(ctx, probes, c, useAutomatic, contact) })
	} else {
		probesOf = append(probesOf, func(r *report) { r.probeImageIdentity(ctx, probes, c, uid, gid) })
	}
	if uid != nil && gid != nil {
		probesOf = append(probesOf, func(r *report) { r.probeImagePaths(ctx, probes, c, *uid, *gid) })
	}
	for _, claim := range c.claims {
		probesOf = append(probesOf, func(r *report) { r.checkVolume(ctx, probes, c, claim) })
	}
	r.parallel(probesOf...)
}

func (r *report) probeImageIdentity(ctx context.Context, probes probeRunner, c component, uid, gid *int64) {
	log, _, err := probes.runPod(ctx, c.probePod("id -u; id -g"))
	check := c.name + " image identity"
	if err != nil {
		r.probeFailure(check, err, false)
	} else if id, err := parseRuntimeID(log); err != nil {
		r.add(pending, check, "%v", err)
	} else if !id.matches(uid, gid) {
		r.add(blocked, check, "observed UID/GID %d:%d differs from an explicitly configured identity", id.uid, id.gid)
	} else {
		r.add(passed, check, "image ran as %d:%d", id.uid, id.gid)
	}
}

// imagePathProbe prints each existing directory that the probe user cannot
// write to or enter.
const imagePathProbe = `for d in "$@"; do [ -d "$d" ] || continue; { [ -w "$d" ] && [ -x "$d" ]; } || echo "$d"; done`

// imageWorkPaths lists the image directories that Doris writes at startup and
// that the template does not replace with a volume. A volume's permissions are
// checked separately.
func imageWorkPaths(c component) []string {
	homes := []string{"/opt/apache-doris/fe", "/opt/apache-doris/ms"}
	dirs := map[string][]string{"/opt/apache-doris/fe": {"conf", "log", "doris-meta"}, "/opt/apache-doris/ms": {"conf", "log"},
		"/opt/apache-doris/be": {"conf", "log", "storage"}}
	if c.be {
		homes = []string{"/opt/apache-doris/be"}
	}
	var paths []string
	for _, home := range homes {
		for _, dir := range dirs[home] {
			p := path.Join(home, dir)
			if !slices.ContainsFunc(c.template.Spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
				mounted := path.Clean(m.MountPath)
				return mounted == p || strings.HasPrefix(p, mounted+"/")
			}) {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// An explicit UID/GID that differs from the image's owner of its work
// directories passes the identity check but fails in the entrypoint.
func (r *report) probeImagePaths(ctx context.Context, probes probeRunner, c component, uid, gid int64) {
	paths := imageWorkPaths(c)
	if len(paths) == 0 {
		return
	}
	check := c.name + " image paths"
	output, _, err := probes.runPod(ctx, c.probePod(imagePathProbe, paths...))
	if err != nil {
		r.probeFailure(check, err, false)
		return
	}
	status, message := imagePathFinding(output, uid, gid)
	r.add(status, check, "%s", message)
}

func imagePathFinding(output string, uid, gid int64) (string, string) {
	if denied := strings.Fields(output); len(denied) != 0 {
		return blocked, fmt.Sprintf("%s not writable by the configured UID/GID %d:%d; build the image with the same DORIS_UID and DORIS_GID, or use the image's identity",
			strings.Join(denied, ", "), uid, gid)
	}
	return passed, fmt.Sprintf("image work directories are writable by %d:%d", uid, gid)
}

func hasClaimTemplate(claims []corev1.PersistentVolumeClaim, name string) bool {
	for _, claim := range claims {
		if claim.Name == name {
			return true
		}
	}
	return false
}

type runtimeID struct{ uid, gid int64 }

func parseRuntimeID(output string) (runtimeID, error) {
	fields := strings.Fields(output)
	if len(fields) != 2 {
		return runtimeID{}, fmt.Errorf("identity probe did not return a numeric UID/GID")
	}
	u, uerr := strconv.ParseInt(fields[0], 10, 64)
	g, gerr := strconv.ParseInt(fields[1], 10, 64)
	if uerr != nil || gerr != nil || u < 0 || g < 0 {
		return runtimeID{}, fmt.Errorf("identity probe did not return a numeric UID/GID")
	}
	return runtimeID{u, g}, nil
}

func (id runtimeID) matches(uid, gid *int64) bool {
	return id.uid == ptr.Deref(uid, id.uid) && id.gid == ptr.Deref(gid, id.gid)
}

func configuredRuntimeIDs(pod corev1.PodSpec) (uid, gid *int64) {
	if sc := pod.SecurityContext; sc != nil {
		uid, gid = sc.RunAsUser, sc.RunAsGroup
	}
	if sc := pod.Containers[0].SecurityContext; sc != nil {
		if sc.RunAsUser != nil {
			uid = sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			gid = sc.RunAsGroup
		}
	}
	return uid, gid
}

// The last field reports the cgroup layout the helper checks at startup:
// cgroup v2 and the CPU controller available to the container.
const nodeProbe = "id -u; id -g; cat /proc/sys/vm/max_map_count; ulimit -n; awk 'NR > 1 { active = 1 } END { print active + 0 }' /proc/swaps; " +
	"if [ ! -f /sys/fs/cgroup/cgroup.controllers ]; then echo v1; elif grep -qw cpu /sys/fs/cgroup/cgroup.controllers; then echo v2-cpu; else echo v2; fi"

type nodeSettings struct {
	uid, gid, mapCount int64
	nofile             string
	swap               bool
	cgroup             string
}

func parseNodeSettings(log string) (nodeSettings, error) {
	fields := strings.Fields(log)
	if len(fields) != 6 {
		return nodeSettings{}, fmt.Errorf("expected UID, GID, vm.max_map_count, nofile, swap and cgroup from the probe")
	}
	values := make([]int64, 3)
	for i := range values {
		value, err := strconv.ParseInt(fields[i], 10, 64)
		if err != nil || value < 0 {
			return nodeSettings{}, fmt.Errorf("invalid numeric node probe result")
		}
		values[i] = value
	}
	if fields[3] != "unlimited" {
		if value, err := strconv.ParseInt(fields[3], 10, 64); err != nil || value < 0 {
			return nodeSettings{}, fmt.Errorf("invalid nofile probe result")
		}
	}
	if fields[4] != "0" && fields[4] != "1" {
		return nodeSettings{}, fmt.Errorf("invalid swap probe result")
	}
	if !slices.Contains([]string{"v1", "v2", "v2-cpu"}, fields[5]) {
		return nodeSettings{}, fmt.Errorf("invalid cgroup probe result")
	}
	return nodeSettings{uid: values[0], gid: values[1], mapCount: values[2], nofile: fields[3], swap: fields[4] == "1", cgroup: fields[5]}, nil
}

func (r *report) probeNodes(ctx context.Context, probes probeRunner, c component, automatic bool, contact string) {
	var nodes corev1.NodeList
	if err := probes.api.List(ctx, &nodes); err != nil {
		r.add(pending, c.name+" BE nodes", "cannot enumerate the eligible nodes (%s)", apiReason(err))
		return
	}
	var probesOf []func(*report)
	for _, node := range nodes.Items {
		if eligibleNode(c.template.Spec, node) {
			probesOf = append(probesOf, func(r *report) { r.probeNode(ctx, probes, c, node, automatic, contact) })
		}
	}
	if len(probesOf) == 0 {
		r.add(pending, c.name+" BE nodes", "no Ready schedulable nodes matched the Pod's node selection and tolerations")
		return
	}
	r.parallel(probesOf...)
}

func (r *report) probeNode(ctx context.Context, probes probeRunner, c component, node corev1.Node, automatic bool, contact string) {
	check := c.name + " node " + node.Name
	pod := c.probePod(nodeProbe)
	pinNode(&pod.Spec, node.Name)
	log, _, err := probes.runPod(ctx, pod)
	if errors.Is(err, errProbeNotStarted) {
		return
	}
	var actual nodeSettings
	var parseErr error
	if err == nil {
		actual, parseErr = parseNodeSettings(log)
	}
	if hasHelper(c.template.Spec) {
		r.checkHelperNode(check+" helper", node, actual.cgroup)
	}
	switch {
	case err != nil:
		r.probeFailure(check, err, false)
	case parseErr != nil:
		r.add(pending, check, "%v", parseErr)
	default:
		r.checkBENodeSettings(c, check, actual, automatic, contact)
	}
}

// checkHelperNode uses node status and, when available, the cgroup layout seen
// by the node probe. Only the helper itself can verify the systemd scope.
func (r *report) checkHelperNode(check string, node corev1.Node, cgroup string) {
	info := node.Status.NodeInfo
	version, err := k8sversion.ParseSemantic(info.KubeletVersion)
	switch {
	case info.OperatingSystem != "" && info.OperatingSystem != "linux":
		r.add(blocked, check, "the Workload Group helper requires Linux")
	case info.ContainerRuntimeVersion != "" && !strings.HasPrefix(info.ContainerRuntimeVersion, "containerd://"):
		r.add(blocked, check, "the Workload Group helper requires a containerd systemd scope")
	case err == nil && version.LessThan(k8sversion.MustParseSemantic("1.29.0")):
		r.add(blocked, check, "the node runs kubelet %s; %s", info.KubeletVersion, runtimeuser.HelperRequirement)
	case cgroup == "v1":
		r.add(blocked, check, "the node does not use Linux cgroup v2, which the Workload Group helper requires")
	case cgroup == "v2":
		r.add(blocked, check, "the cgroup v2 CPU controller is unavailable to containers on this node")
	case cgroup == "v2-cpu":
		r.add(pending, check, "cgroup v2 and the CPU controller are available; verify the containerd systemd scope using the actual Workload Group helper")
	default:
		r.add(pending, check, "verify Linux cgroup v2 and the containerd systemd scope using the actual Workload Group helper")
	}
}

func (r *report) checkBENodeSettings(c component, check string, actual nodeSettings, automatic bool, contact string) {
	uid, gid := configuredRuntimeIDs(c.template.Spec)
	wantUID, wantGID := ptr.Deref(uid, actual.uid), ptr.Deref(gid, actual.gid)
	// The 4.1.5 Bash startup check rejects "unlimited" as well as low numeric limits.
	image := c.template.Spec.Containers[0].Image
	_, tag := splitImageTag(image)
	doris415 := tag == "be-4.1.5"
	nofile, err := strconv.ParseInt(actual.nofile, 10, 64)
	// SKIP_CHECK_ULIMIT=true, which skipDefaultSystemInit sets, turns off the
	// startup check of all three settings, so the BE starts on any node. Only
	// default-init, when the template has it, still acts on map count and swap.
	checked := c.startupChecks != "skipped"
	var unchecked []string
	if !checked {
		if !automatic && actual.mapCount < resource.MinBEMapCount {
			unchecked = append(unchecked, fmt.Sprintf("vm.max_map_count=%d (below %d)", actual.mapCount, resource.MinBEMapCount))
		}
		if !automatic && actual.swap {
			unchecked = append(unchecked, "active swap")
		}
		if actual.nofile != "unlimited" && (err != nil || nofile < resource.MinBEOpenFiles) {
			unchecked = append(unchecked, fmt.Sprintf("BE soft nofile=%s (below %d)", actual.nofile, resource.MinBEOpenFiles))
		}
	}
	switch {
	case actual.uid != wantUID || actual.gid != wantGID:
		r.add(blocked, check, "the image ran as %d:%d, expected %d:%d", actual.uid, actual.gid, wantUID, wantGID)
	case checked && actual.nofile == "unlimited" && !doris415:
		r.add(pending, check, "BE soft nofile=unlimited; verify that the image startup script accepts this value")
	case checked && (err != nil || nofile < resource.MinBEOpenFiles):
		r.add(blocked, check, "BE soft nofile=%s; ask %s to set a numeric limit of at least %d", actual.nofile, contact, resource.MinBEOpenFiles)
	case checked && !automatic && (actual.swap || actual.mapCount < resource.MinBEMapCount):
		r.add(blocked, check, "vm.max_map_count=%d, swap active=%t; ask %s to set map count to at least %d and disable swap", actual.mapCount, actual.swap, contact, resource.MinBEMapCount)
	case automatic && actual.swap:
		r.add(pending, check, "swap is active; verify default-init can disable it or ask %s to prepare the node", contact)
	case len(unchecked) != 0:
		r.add(advice, check, "BE startup checks are skipped, so the BE starts with %s; it can fail or slow down under load until %s prepares the node",
			strings.Join(unchecked, ", "), contact)
	case automatic && actual.mapCount < resource.MinBEMapCount:
		r.add(advice, check, "vm.max_map_count=%d; root default-init needs to raise it to %d before BE starts", actual.mapCount, resource.MinBEMapCount)
	default:
		r.add(passed, check, "uid:gid=%d:%d vm.max_map_count=%d nofile=%s swap=off", actual.uid, actual.gid, actual.mapCount, actual.nofile)
	}
}

func eligibleNode(pod corev1.PodSpec, node corev1.Node) bool {
	if node.Spec.Unschedulable || !labels.SelectorFromSet(pod.NodeSelector).Matches(labels.Set(node.Labels)) {
		return false
	}
	ready := false
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	if !ready {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		tolerated := false
		for _, toleration := range pod.Tolerations {
			tolerated = tolerated || toleration.ToleratesTaint(&taint)
		}
		if !tolerated {
			return false
		}
	}
	if pod.Affinity == nil || pod.Affinity.NodeAffinity == nil || pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	for _, term := range pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		if len(term.MatchExpressions)+len(term.MatchFields) > 0 &&
			matchRequirements(term.MatchExpressions, labels.Set(node.Labels)) &&
			matchRequirements(term.MatchFields, labels.Set{"metadata.name": node.Name}) {
			return true
		}
	}
	return false
}

func matchRequirements(requirements []corev1.NodeSelectorRequirement, values labels.Set) bool {
	ops := map[corev1.NodeSelectorOperator]selection.Operator{
		corev1.NodeSelectorOpIn: selection.In, corev1.NodeSelectorOpNotIn: selection.NotIn,
		corev1.NodeSelectorOpExists: selection.Exists, corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
		corev1.NodeSelectorOpGt: selection.GreaterThan, corev1.NodeSelectorOpLt: selection.LessThan,
	}
	for _, req := range requirements {
		selector, err := labels.NewRequirement(req.Key, ops[req.Operator], req.Values)
		if err != nil || !selector.Matches(values) {
			return false
		}
	}
	return true
}

func (c component) probePod(script string, args ...string) *corev1.Pod {
	// Requests decode their response into the Pod, so it must not share
	// fields with the template, which other probes read at the same time.
	original := *c.template.Spec.DeepCopy()
	main := original.Containers[0]
	main.Name = "probe"
	main.Command = append([]string{"/bin/sh", "-ec", script, "doris-preflight"}, args...)
	main.Args, main.Env, main.EnvFrom, main.VolumeMounts = nil, nil, nil, nil
	main.Lifecycle, main.LivenessProbe, main.ReadinessProbe, main.StartupProbe = nil, nil, nil, nil
	// Keep CPU and memory requests/limits for admission quotas and to match
	// the production process environment. Discard devices and other extensions.
	for _, list := range []*corev1.ResourceList{&main.Resources.Requests, &main.Resources.Limits} {
		original := *list
		*list = nil
		for _, resource := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
			if value, ok := original[resource]; ok {
				if *list == nil {
					*list = corev1.ResourceList{}
				}
				(*list)[resource] = value
			}
		}
	}
	main.Resources.Claims = nil
	main.SecurityContext = main.SecurityContext.DeepCopy()
	if main.SecurityContext == nil {
		main.SecurityContext = &corev1.SecurityContext{}
	}
	main.SecurityContext.Privileged = ptr.To(false)
	main.SecurityContext.AllowPrivilegeEscalation = ptr.To(false)
	main.SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		GenerateName: "doris-preflight-", Namespace: c.namespace,
		Labels: map[string]string{"app.kubernetes.io/name": "doris-preflight"},
	}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{main}, RestartPolicy: corev1.RestartPolicyNever,
		SecurityContext: original.SecurityContext, ImagePullSecrets: original.ImagePullSecrets,
		ServiceAccountName: original.ServiceAccountName, AutomountServiceAccountToken: ptr.To(false),
		NodeSelector: original.NodeSelector, Tolerations: original.Tolerations, HostAliases: original.HostAliases,
	}}
	if original.Affinity != nil {
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: original.Affinity.NodeAffinity.DeepCopy()}
	}
	return pod
}

func pinNode(spec *corev1.PodSpec, node string) {
	spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}},
			}}},
		},
	}}
}

func (p probeRunner) runPod(ctx context.Context, pod *corev1.Pod) (output, node string, err error) {
	err = p.withProbePod(ctx, pod, "probe", func(observed *corev1.Pod, status corev1.ContainerStatus) error {
		logs, err := p.kube.CoreV1().Pods(observed.Namespace).GetLogs(observed.Name,
			&corev1.PodLogOptions{Container: status.Name, LimitBytes: ptr.To(int64(4096))}).DoRaw(ctx)
		if err != nil {
			return fmt.Errorf("read probe output (%s)", apiReason(err))
		}
		output, node = string(logs), observed.Spec.NodeName
		return nil
	})
	return output, node, err
}

func (p probeRunner) withProbePod(ctx context.Context, pod *corev1.Pod, container string, complete func(*corev1.Pod, corev1.ContainerStatus) error) (err error) {
	release, err := p.pods.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	// The timeout starts with the slot and includes any wait for quota.
	deadline := time.Now().Add(p.timeout)
	pod.Spec.ActiveDeadlineSeconds = ptr.To(int64(p.timeout.Seconds()) + 5)
	if err = p.create(ctx, pod, deadline); err != nil {
		return err
	}
	owned := pod.DeepCopy()
	running := false
	defer func() {
		err = errors.Join(err, p.cleanup(ctx, owned))
		if running {
			p.pods.stopped()
		}
		p.pods.removed()
	}()
	var unschedulableSince time.Time
	err = wait.PollUntilContextTimeout(ctx, probePollInterval, time.Until(deadline), true, func(ctx context.Context) (bool, error) {
		if err := p.api.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, fmt.Errorf("read probe Pod (%s)", apiReason(err))
		}
		if pod.UID != owned.UID {
			return false, fmt.Errorf("probe Pod was replaced")
		}
		if !running && pod.Spec.NodeName != "" {
			running = true
			p.pods.started()
		}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name == container && s.State.Terminated != nil {
				if s.State.Terminated.ExitCode != 0 {
					return false, probeExitError(s.State.Terminated.ExitCode)
				}
				return true, complete(pod, s)
			}
			if w := s.State.Waiting; s.Name == container && w != nil && w.Reason == "CreateContainerConfigError" {
				if err := runAsNonRootConflict(w.Message); err != nil {
					return false, err
				}
			}
		}
		if pod.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("Pod failed: %s", probeState(pod, container))
		}
		// A Pod that no node can take, for example because every node is
		// cordoned, usually stays so until the timeout. Report the
		// scheduler's reason after a quarter of the timeout instead. While a
		// node runs another probe Pod of the run, that Pod's requests can be
		// what keeps this one waiting, so the quarter starts after it.
		if message, unschedulable := unschedulableMessage(pod); !unschedulable || p.pods.othersRunning() {
			unschedulableSince = time.Time{}
		} else if unschedulableSince.IsZero() {
			unschedulableSince = time.Now()
		} else if grace := p.timeout / 4; time.Since(unschedulableSince) >= grace {
			return false, fmt.Errorf("could not be scheduled for %s: %s", grace, message)
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("%s/%s: %w (%s)", pod.Namespace, pod.Name, err, probeState(pod, container))
	}
	return nil
}

// unschedulableMessage returns the scheduler's reason for a Pod that it
// cannot place, without the preemption details. A Pod that waits for
// preemption, or for a claim with immediate binding that the provisioner
// is still creating, can still be scheduled and does not count.
func unschedulableMessage(pod *corev1.Pod) (string, bool) {
	if pod.Status.NominatedNodeName != "" {
		return "", false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type != corev1.PodScheduled || condition.Status != corev1.ConditionFalse || condition.Reason != corev1.PodReasonUnschedulable {
			continue
		}
		if strings.Contains(condition.Message, "unbound immediate PersistentVolumeClaims") {
			return "", false
		}
		message, _, _ := strings.Cut(condition.Message, " preemption:")
		if message = strings.TrimSpace(message); message == "" {
			message = "no node can run the Pod"
		}
		return message, true
	}
	return "", false
}

func probeState(pod *corev1.Pod, container string) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return condition.Reason
		}
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == container && s.State.Waiting != nil {
			return s.State.Waiting.Reason
		}
	}
	return string(pod.Status.Phase) + " " + pod.Status.Reason
}

type probeExitError int32

func (e probeExitError) Error() string { return fmt.Sprintf("probe exited %d", e) }

type cleanupError struct{ error }

const probeRunLabel = "doris.apache.org/preflight-run"

func (p probeRunner) create(ctx context.Context, object client.Object, deadline time.Time) error {
	name := "doris-preflight-" + string(uuid.NewUUID())
	object.SetName(name)
	object.SetGenerateName("")
	labels := object.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[probeRunLabel] = name
	object.SetLabels(labels)
	if owner := p.owner.reference(ctx); owner != nil {
		object.SetOwnerReferences([]metav1.OwnerReference{*owner})
	}
	if err := p.submit(ctx, object, deadline); err != nil {
		createErr := apiError{fmt.Sprintf("create disposable %T (%s)", object, apiReason(err)), err}
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsAlreadyExists(err) {
			return createErr
		}
		// A timed-out request may already have persisted the resource.
		lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		found := object.DeepCopyObject().(client.Object)
		if err := p.api.Get(lookup, client.ObjectKeyFromObject(object), found); err == nil && found.GetLabels()[probeRunLabel] == name {
			return errors.Join(createErr, p.cleanup(ctx, found))
		} else if err != nil && !apierrors.IsNotFound(err) {
			return errors.Join(createErr, cleanupError{fmt.Errorf("could not verify cleanup for %s/%s (%s)", object.GetNamespace(), name, apiReason(err))})
		}
		return createErr
	}
	return nil
}

// submit creates the object. A probe Pod or claim that a ResourceQuota
// rejects while other probe objects of the same kind exist, or are being
// created, is created again once they are gone, until the deadline.
func (p probeRunner) submit(ctx context.Context, object client.Object, deadline time.Time) error {
	limits := p.pods
	if _, claim := object.(*corev1.PersistentVolumeClaim); claim {
		limits = p.claims
	}
	for {
		limits.submitting()
		err := p.api.Create(ctx, object)
		limits.submitted(err == nil)
		if err == nil || !exceededQuota(err) || !limits.othersHoldQuota() || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(quotaRetryInterval):
		}
	}
}

func exceededQuota(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota:")
}

// cleanupTimeout bounds each disposable object's deletion and confirmation.
var cleanupTimeout = 15 * time.Second

func (p probeRunner) cleanup(ctx context.Context, object client.Object) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if object.GetUID() == "" || object.GetLabels()[probeRunLabel] != object.GetName() {
		return cleanupError{fmt.Errorf("refusing to delete unverified disposable object %s/%s", object.GetNamespace(), object.GetName())}
	}
	if err := p.api.Delete(cleanup, object, client.Preconditions{UID: ptr.To(object.GetUID())}); client.IgnoreNotFound(err) != nil {
		return cleanupError{fmt.Errorf("cleanup %T %s/%s (%s)", object, object.GetNamespace(), object.GetName(), apiReason(err))}
	}
	current := object.DeepCopyObject().(client.Object)
	if err := wait.PollUntilContextTimeout(cleanup, 200*time.Millisecond, cleanupTimeout, true, func(ctx context.Context) (bool, error) {
		if err := p.api.Get(ctx, client.ObjectKeyFromObject(object), current); err != nil {
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		}
		return current.GetUID() != object.GetUID(), nil
	}); err != nil {
		reason := apiReason(err)
		if current.GetUID() == object.GetUID() && current.GetDeletionTimestamp() != nil && len(current.GetFinalizers()) != 0 {
			reason += "; still terminating with finalizers " + strings.Join(current.GetFinalizers(), ", ")
		}
		return cleanupError{fmt.Errorf("could not confirm deletion of %T %s/%s (%s)", object, object.GetNamespace(), object.GetName(), reason)}
	}
	return nil
}

func (r *report) probeFailure(check string, err error, confirmed bool) {
	if errors.Is(err, errProbeNotStarted) {
		return
	}
	var cleanup cleanupError
	var conflict nonRootConflict
	if errors.As(err, &cleanup) || errors.As(err, &conflict) || confirmed {
		r.add(blocked, check, "%v", err)
		return
	}
	r.add(pending, check, "%v", err)
}
