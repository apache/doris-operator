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
	"strconv"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type probeRunner struct {
	api     client.Client
	kube    kubernetes.Interface
	timeout time.Duration
}

func (r *report) checkComponent(ctx context.Context, probes probeRunner, c component, live, preferAutomatic, oldOperator bool, contact string) {
	selected := c.admissionPod(c.skip)
	check := c.name + " Pod admission"
	admitted := probes.api.Create(ctx, selected, client.DryRunAll)
	if admitted != nil {
		r.add(blocked, check, "%v", admitted)
	} else {
		r.add(passed, check, "representative Pod accepted by the API server")
	}
	uid, gid := runtimeIDs(c.template.Spec)
	if uid == 0 || gid == 0 {
		r.add(blocked, c.name, "the non-root image needs a nonzero main-container UID and GID")
	}
	mainSecurity := c.template.Spec.Containers[0].SecurityContext
	privilegedMain := mainSecurity != nil && ptr.Deref(mainSecurity.Privileged, false)
	if c.workloadGroup {
		r.add(blocked, c.name, "set enableWorkloadGroup: false for the non-privileged main container")
	} else if privilegedMain {
		r.add(blocked, c.name, "set containerSecurityContext.privileged: false for the non-privileged main container")
	}

	useAutomatic := c.be && !c.skip && preferAutomatic && !oldOperator && admitted == nil
	if c.be {
		switch {
		case oldOperator && !c.skip:
			r.add(blocked, c.name+" default-init", "installed Operator uses the image UID for default-init; upgrade the Operator or use skipDefaultSystemInit: true on prepared nodes")
		case !preferAutomatic && !c.skip:
			r.add(blocked, c.name+" default-init", "the manifest enables a privileged init container that you declined")
		}
		switch {
		case useAutomatic:
			r.add(advice, c.name+" initialization", "keep skipDefaultSystemInit: false; root default-init will prepare the node and BE will check it")
		case c.skip && admitted == nil:
			r.add(advice, c.name+" initialization", "keep skipDefaultSystemInit: true only after verifying every target node; BE startup checks are skipped in this mode")
		case !c.skip:
			if err := probes.api.Create(ctx, c.admissionPod(true), client.DryRunAll); err == nil {
				r.add(advice, c.name+" initialization", "use skipDefaultSystemInit: true once every target node is prepared and verified")
			} else {
				r.add(blocked, c.name+" without default-init", "%v", err)
			}
		}
	}
	if c.be && !live {
		r.add(pending, c.name+" BE nodes", "use --probe or verify vm.max_map_count, swap and BE nofile on every eligible node with %s", contact)
	}
	if len(c.claims) != 0 && !live {
		r.add(pending, c.name+" volumes", "use --probe to verify disposable volumes with the configured StorageClass and runtime user")
	}
	for _, volume := range c.template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil && !hasClaimTemplate(c.claims, volume.Name) {
			r.add(pending, c.name+" external volume", "verify the target user can access existing claim %s", volume.PersistentVolumeClaim.ClaimName)
		}
	}
	if !live || uid == 0 || gid == 0 || privilegedMain || c.template.Spec.Containers[0].Image == "" {
		return
	}
	if c.be {
		r.probeNodes(ctx, probes, c, useAutomatic, contact)
	} else {
		log, _, err := probes.runPod(ctx, c.probePod("id -u; id -g"))
		check := c.name + " image identity"
		if err != nil {
			r.add(pending, check, "%v", err)
		} else if strings.Join(strings.Fields(log), ":") != fmt.Sprintf("%d:%d", uid, gid) {
			r.add(blocked, check, "the image did not run as the expected UID/GID %d:%d", uid, gid)
		} else {
			r.add(passed, check, "image ran as %d:%d", uid, gid)
		}
	}
	for _, claim := range c.claims {
		r.checkVolume(ctx, probes, c, claim)
	}
}

func hasClaimTemplate(claims []corev1.PersistentVolumeClaim, name string) bool {
	for _, claim := range claims {
		if claim.Name == name {
			return true
		}
	}
	return false
}

func runtimeIDs(pod corev1.PodSpec) (int64, int64) {
	uid, gid := int64(10001), int64(10001)
	if sc := pod.SecurityContext; sc != nil {
		uid, gid = ptr.Deref(sc.RunAsUser, uid), ptr.Deref(sc.RunAsGroup, gid)
	}
	if sc := pod.Containers[0].SecurityContext; sc != nil {
		uid, gid = ptr.Deref(sc.RunAsUser, uid), ptr.Deref(sc.RunAsGroup, gid)
	}
	return uid, gid
}

const nodeProbe = "id -u; id -g; cat /proc/sys/vm/max_map_count; ulimit -n; awk 'NR > 1 { active = 1 } END { print active + 0 }' /proc/swaps"

type nodeSettings struct {
	uid, gid, mapCount int64
	nofile             string
	swap               bool
}

func parseNodeSettings(log string) (nodeSettings, error) {
	fields := strings.Fields(log)
	if len(fields) != 5 {
		return nodeSettings{}, fmt.Errorf("expected UID, GID, vm.max_map_count, nofile and swap from the probe")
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
	return nodeSettings{uid: values[0], gid: values[1], mapCount: values[2], nofile: fields[3], swap: fields[4] == "1"}, nil
}

func (r *report) probeNodes(ctx context.Context, probes probeRunner, c component, automatic bool, contact string) {
	var nodes corev1.NodeList
	if err := probes.api.List(ctx, &nodes); err != nil {
		r.add(pending, c.name+" BE nodes", "cannot enumerate the eligible nodes: %v", err)
		return
	}
	eligible := 0
	for _, node := range nodes.Items {
		if ctx.Err() != nil {
			return
		}
		if !eligibleNode(c.template.Spec, node) {
			continue
		}
		eligible++
		check := c.name + " node " + node.Name
		pod := c.probePod(nodeProbe)
		pinNode(&pod.Spec, node.Name)
		log, _, err := probes.runPod(ctx, pod)
		if err != nil {
			r.add(pending, check, "could not read runtime settings: %v", err)
			continue
		}
		actual, err := parseNodeSettings(log)
		if err != nil {
			r.add(pending, check, "%v", err)
			continue
		}
		uid, gid := runtimeIDs(c.template.Spec)
		nofile, _ := strconv.ParseInt(actual.nofile, 10, 64)
		switch {
		case actual.uid != uid || actual.gid != gid:
			r.add(blocked, check, "the image ran as %d:%d, expected %d:%d", actual.uid, actual.gid, uid, gid)
		case actual.swap || actual.nofile != "unlimited" && nofile < resource.MinBEOpenFiles:
			r.add(blocked, check, "vm.max_map_count=%d, nofile=%s, swap active=%t; ask %s to disable swap and set BE nofile >= %d", actual.mapCount, actual.nofile, actual.swap, contact, resource.MinBEOpenFiles)
		case actual.mapCount < resource.MinBEMapCount && !automatic:
			r.add(blocked, check, "vm.max_map_count=%d, requires at least %d; ask %s to prepare this node", actual.mapCount, resource.MinBEMapCount, contact)
		case actual.mapCount < resource.MinBEMapCount:
			r.add(advice, check, "vm.max_map_count=%d; root default-init needs to raise it to %d before BE starts", actual.mapCount, resource.MinBEMapCount)
		default:
			r.add(passed, check, "uid:gid=%d:%d vm.max_map_count=%d nofile=%s swap=off", actual.uid, actual.gid, actual.mapCount, actual.nofile)
		}
	}
	if eligible == 0 {
		r.add(pending, c.name+" BE nodes", "no Ready schedulable nodes matched the Pod's node selection and tolerations")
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
	original := c.template.Spec
	main := original.Containers[0]
	main.Name = "probe"
	main.Command = append([]string{"/bin/sh", "-ec", script, "doris-preflight"}, args...)
	main.Args, main.Env, main.EnvFrom, main.VolumeMounts = nil, nil, nil, nil
	main.Lifecycle, main.LivenessProbe, main.ReadinessProbe, main.StartupProbe = nil, nil, nil, nil
	main.Resources = corev1.ResourceRequirements{}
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
	pod.Spec.ActiveDeadlineSeconds = ptr.To(int64(p.timeout.Seconds()) + 5)
	if err = p.api.Create(ctx, pod); err != nil {
		return "", "", err
	}
	defer func() { err = errors.Join(err, p.cleanup(ctx, pod)) }()
	err = wait.PollUntilContextTimeout(ctx, time.Second, p.timeout, true, func(ctx context.Context) (bool, error) {
		if err := p.api.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err
		}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name == "probe" && s.State.Terminated != nil {
				if s.State.Terminated.ExitCode != 0 {
					return false, fmt.Errorf("probe exited %d (%s)", s.State.Terminated.ExitCode, s.State.Terminated.Reason)
				}
				return true, nil
			}
		}
		if pod.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("Pod failed: %s", probeState(pod))
		}
		return false, nil
	})
	if err != nil {
		return "", "", fmt.Errorf("%s/%s: %w (%s)", pod.Namespace, pod.Name, err, probeState(pod))
	}
	logs, err := p.kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: "probe"}).DoRaw(ctx)
	return string(logs), pod.Spec.NodeName, err
}

func probeState(pod *corev1.Pod) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return condition.Reason + " " + condition.Message
		}
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == "probe" && s.State.Waiting != nil {
			return s.State.Waiting.Reason + " " + s.State.Waiting.Message
		}
	}
	return string(pod.Status.Phase) + " " + pod.Status.Reason
}

func (p probeRunner) cleanup(ctx context.Context, object client.Object) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := p.api.Delete(cleanup, object, client.Preconditions{UID: ptr.To(object.GetUID())}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("cleanup %T %s/%s: %w", object, object.GetNamespace(), object.GetName(), err)
	}
	return nil
}
