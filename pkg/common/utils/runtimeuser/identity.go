// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements. See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership. The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License. You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
// either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package runtimeuser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
)

type identity struct {
	UID int64 `json:"uid"`
	GID int64 `json:"gid"`
}

func configuredIdentity(template *corev1.PodSpec, main corev1.Container) corev1.SecurityContext {
	sc := main.SecurityContext.DeepCopy()
	if sc == nil {
		sc = &corev1.SecurityContext{}
	}
	if template.SecurityContext != nil {
		if sc.RunAsUser == nil {
			sc.RunAsUser = template.SecurityContext.RunAsUser
		}
		if sc.RunAsGroup == nil {
			sc.RunAsGroup = template.SecurityContext.RunAsGroup
		}
		if sc.RunAsNonRoot == nil {
			sc.RunAsNonRoot = template.SecurityContext.RunAsNonRoot
		}
	}
	return *sc
}

func identityRequest(sc corev1.SecurityContext) string {
	raw, _ := json.Marshal(struct {
		UID     *int64 `json:"uid,omitempty"`
		GID     *int64 `json:"gid,omitempty"`
		NonRoot bool   `json:"nonRoot,omitempty"`
	}{sc.RunAsUser, sc.RunAsGroup, ptr.Deref(sc.RunAsNonRoot, false)})
	return string(raw)
}

type resolvedIdentity struct {
	identity
	image string
}

// ImageIdentityReader runs the same identity command in an isolated disposable
// Pod for template previews. Normal reconciliation uses its owned probe Pod.
type ImageIdentityReader interface {
	ReadImageIdentity(context.Context, *corev1.Pod) (corev1.ContainerStatus, error)
}

// resolve runs only id in the target image, without storage or API credentials.
// Kubelet resolves private images using the workload's pull secrets.
func resolve(ctx context.Context, c client.Client, owner client.Object, template *corev1.PodSpec, main corev1.Container) (resolvedIdentity, error) {
	configured := configuredIdentity(template, main)
	sc := &configured
	if sc.RunAsUser != nil && *sc.RunAsUser == 0 && ptr.Deref(sc.RunAsNonRoot, false) {
		return resolvedIdentity{}, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("runAsNonRoot conflicts with UID 0"))
	}
	if sc.RunAsUser != nil && sc.RunAsGroup != nil {
		return resolvedIdentity{identity: identity{*sc.RunAsUser, *sc.RunAsGroup}}, nil
	}
	sc.Privileged = ptr.To(false)
	sc.AllowPrivilegeEscalation = ptr.To(false)
	sc.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	sc.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	key, _ := json.Marshal([]interface{}{owner.GetUID(), owner.GetGeneration(), main.Image, sc, template.ImagePullSecrets, template.NodeSelector, template.Tolerations, template.Affinity, template.ServiceAccountName, main.ImagePullPolicy})
	digest := sha256.Sum256(key)
	name := fmt.Sprintf("%s%x", probePrefix, digest[:12])
	probe := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: owner.GetNamespace(),
		Annotations: map[string]string{probeGenerationAnnotation: strconv.FormatInt(owner.GetGeneration(), 10)}}, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr.To(false),
		ImagePullSecrets: template.ImagePullSecrets, ServiceAccountName: template.ServiceAccountName,
		NodeSelector: template.NodeSelector, Tolerations: template.Tolerations, Affinity: probeAffinity(template),
		Containers: []corev1.Container{{Name: "identity", Image: main.Image, ImagePullPolicy: main.ImagePullPolicy, SecurityContext: sc,
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}},
			Command:   []string{"/bin/bash", "-ec", `printf '{"uid":%s,"gid":%s}\n' "$(id -u)" "$(id -g)" > /dev/termination-log`},
		}},
	}}
	if reader, ok := c.(ImageIdentityReader); ok {
		status, err := reader.ReadImageIdentity(ctx, &probe)
		if err != nil {
			return resolvedIdentity{}, err
		}
		return readIdentityStatus(probe.Name, status, sc, main.Image)
	}
	var existing corev1.Pod
	err := c.Get(ctx, client.ObjectKeyFromObject(&probe), &existing)
	if apierrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(owner, &probe, c.Scheme()); err != nil {
			return resolvedIdentity{}, err
		}
		if err := c.Create(ctx, &probe); err != nil && !apierrors.IsAlreadyExists(err) {
			if rejectedByAPI(err) {
				// Namespace admission or quota rejects the probe until the
				// configuration or the namespace changes.
				return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, err)
			}
			return resolvedIdentity{}, err
		}
		return resolvedIdentity{}, condition.Wait(condition.ReasonImageIdentityPending, fmt.Errorf("waiting for image identity probe %s", name))
	}
	if err != nil {
		return resolvedIdentity{}, err
	}
	if !metav1.IsControlledBy(&existing, owner) {
		return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf("image probe %s is not owned by this cluster", name))
	}
	for _, status := range existing.Status.ContainerStatuses {
		if status.Name == "identity" {
			return readIdentityStatus(name, status, sc, main.Image)
		}
	}
	if message, ok := unschedulable(&existing); ok {
		return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf(
			"image identity probe %s is waiting (%s): %s. The probe uses the node selector, tolerations and node affinity of the component",
			name, corev1.PodReasonUnschedulable, strings.TrimSuffix(strings.TrimSpace(message), ".")))
	}
	return resolvedIdentity{}, condition.Wait(condition.ReasonImageIdentityPending, fmt.Errorf("waiting for image identity probe %s", name))
}

const (
	// probePrefix starts the name of each image identity probe Pod.
	probePrefix = "doris-image-user-"
	// probeGenerationAnnotation records the generation of the cluster that
	// a probe Pod serves.
	probeGenerationAnnotation = "doris.apache.org/probe-generation"
)

// DeleteSupersededProbes deletes the image identity probe Pods of the cluster
// from its earlier generations. A probe's name includes the generation, so
// the Operator never reads them again. This removes, for example, a probe that
// cannot pull its image or cannot be scheduled after the cluster is corrected.
// It keeps a probe without the generation, which an earlier Operator created:
// the current generation may still read it.
func DeleteSupersededProbes(ctx context.Context, c client.Client, owner client.Object) error {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(owner.GetNamespace())); err != nil {
		return err
	}
	var errs []error
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !strings.HasPrefix(pod.Name, probePrefix) || !metav1.IsControlledBy(pod, owner) || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if generation, err := strconv.ParseInt(pod.Annotations[probeGenerationAnnotation], 10, 64); err != nil || generation >= owner.GetGeneration() {
			continue
		}
		if err := c.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete superseded image identity probe %s: %w", pod.Name, err))
		}
	}
	return errors.Join(errs...)
}

func readIdentityStatus(name string, status corev1.ContainerStatus, sc *corev1.SecurityContext, requested string) (resolvedIdentity, error) {
	if t := status.State.Terminated; t != nil {
		id, err := parseIdentity(t.Message)
		if t.ExitCode != 0 || err != nil {
			return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf(
				"image identity probe failed to produce a UID and GID: Pod %s exited with code %d (%s)", name, t.ExitCode, t.Reason))
		}
		if ptr.Deref(sc.RunAsUser, id.UID) != id.UID || ptr.Deref(sc.RunAsGroup, id.GID) != id.GID ||
			(id.UID == 0 && ptr.Deref(sc.RunAsNonRoot, false)) {
			return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf("image identity probe contradicts the configured runtime user"))
		}
		return resolvedIdentity{id, pinnedImage(requested, status.ImageID)}, nil
	}
	if w := status.State.Waiting; w != nil {
		err := fmt.Errorf("image identity probe %s is waiting (%s)", name, w.Reason)
		if w.Message != "" {
			err = fmt.Errorf("image identity probe %s is waiting (%s): %s", name, w.Reason, w.Message)
		}
		if stuckWaiting(w.Reason) {
			return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, err)
		}
		return resolvedIdentity{}, condition.Wait(condition.ReasonImageIdentityPending, err)
	}
	return resolvedIdentity{}, condition.Wait(condition.ReasonImageIdentityPending, fmt.Errorf("waiting for image identity probe"))
}

// rejectedByAPI reports a request that the API server rejected: admission,
// quota or validation keeps rejecting it until something changes.
func rejectedByAPI(err error) bool {
	return condition.Rejected(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

// stuckWaitingReasons are container waiting reasons that do not resolve
// without a change, such as new pull credentials or a corrected image.
var stuckWaitingReasons = []string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull",
	"CreateContainerConfigError", "CreateContainerError", "RunContainerError", "CrashLoopBackOff"}

func stuckWaiting(reason string) bool {
	return slices.Contains(stuckWaitingReasons, reason)
}

// unschedulable returns the scheduler's message when the Pod cannot be
// scheduled.
func unschedulable(pod *corev1.Pod) (string, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return c.Message, true
		}
	}
	return "", false
}

func probeAffinity(template *corev1.PodSpec) *corev1.Affinity {
	if template.Affinity == nil {
		return nil
	}
	return &corev1.Affinity{NodeAffinity: template.Affinity.NodeAffinity.DeepCopy()}
}

// pullableImage accepts an image reference with a repository and manifest digest.
// A runtime's bare image config ID is insufficient to pull the same image.
func pullableImage(id string) string {
	if _, ref, found := strings.Cut(id, "://"); found {
		id = ref
	}
	repository, digest, ok := strings.Cut(id, "@sha256:")
	if !ok || repository == "" || len(digest) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ""
	}
	return id
}

// probeStuck reports a probe that cannot finish without a change: namespace
// admission rejected it, it cannot be scheduled, or its image cannot be
// pulled or started.
func probeStuck(err error) bool {
	if rejectedByAPI(err) {
		return true
	}
	if classified, ok := condition.From(err); ok {
		return !classified.Waiting
	}
	// Preflight reads the probe through its own client.
	for _, reason := range slices.Concat(stuckWaitingReasons, []string{corev1.PodReasonUnschedulable, "probe failed"}) {
		if strings.Contains(err.Error(), reason) {
			return true
		}
	}
	return false
}

// imageDigest returns the "sha256:..." part of a pullable image reference.
// A node can report the same content under another name: another registry
// alias, or a local name that "ctr images import --digests" and "kind load"
// give an imported archive. Such a local name refers to no registry.
func imageDigest(id string) string {
	ref := pullableImage(id)
	if ref == "" || strings.HasPrefix(strings.TrimPrefix(ref, "docker.io/library/"), "import-") {
		return ""
	}
	_, digest, _ := strings.Cut(ref, "@")
	return digest
}

// pinnedImage pins the requested repository to the digest that the node
// reported for it, so that every node pulls from the repository that the
// cluster specifies, with its pull secrets, instead of an alias that only
// the probe's node knows.
func pinnedImage(requested, imageID string) string {
	digest := imageDigest(imageID)
	repository := operatorresource.ImageRepository(requested)
	if digest == "" || repository == "" {
		return ""
	}
	return repository + "@" + digest
}

// runningImages returns by digest the images that the Pods of st run: those on the newest
// revision or, until one of them reports its image, the others. same leaves out the others
// with another image than main. If no Pod is left, it returns the image of main. ran is
// false if no Pod reports any image, so that none has written a file.
func runningImages(ctx context.Context, c client.Client, st *appsv1.StatefulSet, main corev1.Container, same bool) (images []string, ran bool, err error) {
	blocked := func(err error) error {
		return condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf("cannot identify running Pods for StatefulSet %s: %w", st.Name, err))
	}
	if st.Spec.Selector == nil || st.UID == "" {
		return nil, false, blocked(errors.New("it has no selector or UID"))
	}
	selector, err := metav1.LabelSelectorAsSelector(st.Spec.Selector)
	if err != nil {
		return nil, false, blocked(err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(st.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, false, err
	}
	var others []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		requested, reported := podImage(pod, main.Name)
		if reported == "" || !metav1.IsControlledBy(pod, st) {
			continue
		}
		ran = true
		if st.Status.UpdateRevision == "" || pod.Labels[appsv1.ControllerRevisionHashLabelKey] == st.Status.UpdateRevision {
			images = append(images, pinnedImage(main.Image, reported)) // admission can have changed requested
		} else if !same || requested == main.Image {
			others = append(others, pinnedImage(requested, reported))
		}
	}
	if len(images) == 0 {
		images = others
	}
	slices.Sort(images)
	images = slices.DeleteFunc(slices.Compact(images), func(image string) bool { return image == "" })
	if len(images) == 0 {
		images = []string{main.Image}
	}
	return images, ran, nil
}

// podImage returns the image that a container requests, and the one that it reports.
func podImage(pod *corev1.Pod, name string) (requested, reported string) {
	for _, container := range pod.Spec.Containers {
		if container.Name == name {
			requested = container.Image
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == name {
			reported = status.ImageID
		}
	}
	return requested, reported
}

// resolveImages resolves the user that all images of a component have.
func resolveImages(ctx context.Context, c client.Client, owner client.Object, template *corev1.PodSpec, main corev1.Container, images []string) (resolvedIdentity, error) {
	var common resolvedIdentity
	for i, image := range images {
		main.Image = image
		resolved, err := resolve(ctx, c, owner, template, main)
		if err != nil {
			return resolvedIdentity{}, err
		}
		if i != 0 && resolved.identity != common.identity {
			return resolvedIdentity{}, condition.Block(condition.ReasonImageIdentityBlocked, fmt.Errorf("the Pods run images with different users, %d:%d and %d:%d",
				common.UID, common.GID, resolved.UID, resolved.GID))
		}
		common = resolved
	}
	return common, nil
}

func parseIdentity(raw string) (identity, error) {
	var value struct {
		UID *int64 `json:"uid"`
		GID *int64 `json:"gid"`
	}
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return identity{}, err
	}
	if value.UID == nil || value.GID == nil || *value.UID < 0 || *value.GID < 0 {
		return identity{}, fmt.Errorf("both numeric UID and GID are required")
	}
	return identity{*value.UID, *value.GID}, nil
}
