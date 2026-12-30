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

package autoscaling

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	app "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	Marker           = "autoscaling.doris.apache.org/managed-pool"
	policyAnnotation = "autoscaling.doris.apache.org/policy"
	targetUID        = "autoscaling.doris.apache.org/target-uid"
	decommission     = "doris.disaggregated.cluster/decommission-action"
	graceful         = "doris.disaggregated.cluster/graceful-action"
)

func Digest(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (p *Pool) identity() string { return string(p.Owner.GetUID()) + "/" + p.Status.Key }
func (p *Pool) childKey() client.ObjectKey {
	return client.ObjectKey{Namespace: p.Owner.GetNamespace(), Name: "doris-scale-" + Digest(p.identity())[:24]}
}

func (p *Pool) metadata() metav1.ObjectMeta {
	k := p.childKey()
	var kind schema.GroupVersionKind
	switch p.Owner.(type) {
	case *v1.DorisCluster:
		kind = v1.GroupVersion.WithKind("DorisCluster")
	case *dv1.DorisDisaggregatedCluster:
		kind = dv1.GroupVersion.WithKind("DorisDisaggregatedCluster")
	}
	return metav1.ObjectMeta{Name: k.Name, Namespace: k.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(p.Owner, kind)}, Annotations: map[string]string{Marker: p.identity()}}
}

func (p *Pool) owned(o client.Object) bool {
	return metav1.IsControlledBy(o, p.Owner) && o.GetAnnotations()[Marker] == p.identity()
}

// Remove the HPA first. Wait for actual absence before reinitializing a
// target or handing control back. Never adopt or delete an object by name.
func (p *Pool) remove(ctx context.Context, includeTarget bool) (bool, error) {
	objs := []client.Object{&v2.HorizontalPodAutoscaler{}}
	if includeTarget {
		objs = append(objs, &api.DorisScaleTarget{})
	}
	for _, obj := range objs {
		err := p.Client.Get(ctx, p.childKey(), obj)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !p.owned(obj) {
			return false, errors.New("foreign HPA or scale target")
		}
		if !obj.GetDeletionTimestamp().IsZero() {
			return false, nil
		}
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		return false, client.IgnoreNotFound(p.Client.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
	}
	p.Status.HPAName = ""
	if includeTarget {
		p.Status.TargetName = ""
	}
	return true, nil
}

func (p *Pool) readPods(ctx context.Context) error {
	st := p.STS
	if st.Spec.Replicas == nil || *st.Spec.Replicas < 1 || st.Spec.Ordinals != nil && st.Spec.Ordinals.Start != 0 || !st.DeletionTimestamp.IsZero() {
		return errors.New("pool requires a live zero-based StatefulSet")
	}
	if err := k8s.ValidateResourceOwner(p.Owner, st); err != nil {
		return err
	}
	sel, err := metav1.LabelSelectorAsSelector(st.Spec.Selector)
	if err != nil || sel.Empty() || st.Spec.Selector == nil || !sel.Matches(labels.Set(st.Spec.Template.Labels)) {
		return errors.New("invalid workload selector")
	}
	if p.Group != nil {
		if st.Spec.Template.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId] != p.Group.UniqueId {
			return errors.New("compute group label mismatch")
		}
	} else if st.Spec.Template.Labels[v1.ComponentLabelKey] != "cn" {
		return errors.New("not a CN workload")
	}
	var pods core.PodList
	if err := p.Client.List(ctx, &pods, client.InNamespace(st.Namespace)); err != nil {
		return err
	}
	p.Selector = sel
	p.Pods = map[string]*core.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		matches := sel.Matches(labels.Set(pod.Labels))
		if matches != metav1.IsControlledBy(pod, st) {
			if matches && strings.HasPrefix(pod.Name, st.Name+"-") {
				// Somebody has deleted the workload. Its Pods end, or the new one adopts them.
				return Wait("WaitingForPods", fmt.Errorf("Pod %s belongs to a StatefulSet %s that has been deleted", pod.Name, st.Name))
			}
			return errors.New("selector does not exclusively cover this StatefulSet")
		}
		if matches {
			p.Pods[pod.Name] = pod
		}
	}
	if len(p.Pods) == 0 {
		if st.Status.ReadyReplicas < *st.Spec.Replicas || st.Status.CurrentRevision != st.Status.UpdateRevision {
			// A one-member pool has no Pod for a moment during a rollout.
			return Wait("WaitingForPods", fmt.Errorf("no Pod of StatefulSet %s exists yet", st.Name))
		}
		return errors.New("empty pod selection")
	}
	return nil
}

func (p *Pool) Pod(ordinal int32) *core.Pod { return p.Pods[p.STS.Name+"-"+strconv.Itoa(int(ordinal))] }

func (p *Pool) stable() bool {
	st := p.STS
	n := *st.Spec.Replicas
	if st.Status.ObservedGeneration < st.Generation || st.Status.ReadyReplicas != n || st.Status.UpdatedReplicas != n || st.Status.Replicas != n || len(p.Pods) != int(n) || st.Status.CurrentRevision != st.Status.UpdateRevision || st.Annotations[graceful] != "" {
		return false
	}
	for i := int32(0); i < n; i++ {
		pod := p.Pod(i)
		if pod == nil || !pod.DeletionTimestamp.IsZero() || p.ContainerID(pod) == "" {
			return false
		}
	}
	return true
}

// waitForPods says what the pool waits for while its workload is not stable:
// the cluster controller's block, if any, and the first member that is not
// ready with the reason from its Pod and PVCs.
func (p *Pool) waitForPods(ctx context.Context) string {
	var parts []string
	if p.parent != "" {
		parts = append(parts, "waiting for the cluster controller: "+p.parent)
	}
	if msg := p.podWait(ctx); msg != "" {
		parts = append(parts, msg)
	}
	return condition.Truncate(strings.Join(parts, "; "))
}

func (p *Pool) podWait(ctx context.Context) string {
	st := p.STS
	n := *st.Spec.Replicas
	for i := int32(0); i < n; i++ {
		name := fmt.Sprintf("%s-%d", st.Name, i)
		pod := p.Pod(i)
		switch {
		case pod == nil:
			return fmt.Sprintf("Pod %s does not exist yet", name)
		case !pod.DeletionTimestamp.IsZero():
			return fmt.Sprintf("Pod %s is terminating", name)
		case p.ContainerID(pod) == "":
			return fmt.Sprintf("Pod %s is not ready: %s", name, p.podProblem(ctx, pod))
		}
	}
	switch {
	case st.Status.ObservedGeneration < st.Generation:
		return fmt.Sprintf("the StatefulSet controller has not processed generation %d of %s yet", st.Generation, st.Name)
	case st.Annotations[graceful] != "":
		return fmt.Sprintf("a graceful restart of %s is in progress", st.Name)
	case st.Status.CurrentRevision != st.Status.UpdateRevision || st.Status.UpdatedReplicas != n:
		return fmt.Sprintf("StatefulSet %s is rolling out: %d of %d Pods updated", st.Name, st.Status.UpdatedReplicas, n)
	case len(p.Pods) != int(n) || st.Status.Replicas != n:
		return fmt.Sprintf("StatefulSet %s has %d Pods for %s", st.Name, len(p.Pods), replicaCount(n))
	case st.Status.ReadyReplicas != n:
		return fmt.Sprintf("StatefulSet %s reports %d of %d Pods ready", st.Name, st.Status.ReadyReplicas, n)
	}
	return ""
}

// podProblem describes why a Pod is not ready from its scheduling condition,
// its Pending PVCs and the state of its containers. A Pending PVC is named with
// its StorageClass; its events give the provisioner's reason.
func (p *Pool) podProblem(ctx context.Context, pod *core.Pod) string {
	var parts []string
	for _, c := range pod.Status.Conditions {
		if c.Type == core.PodScheduled && c.Status != core.ConditionTrue {
			parts = append(parts, fmt.Sprintf("not scheduled: %s: %s", c.Reason, c.Message))
		}
	}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		var pvc core.PersistentVolumeClaim
		err := p.Client.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: v.PersistentVolumeClaim.ClaimName}, &pvc)
		switch {
		case apierrors.IsNotFound(err):
			parts = append(parts, fmt.Sprintf("PVC %s does not exist", v.PersistentVolumeClaim.ClaimName))
		case err == nil && pvc.Status.Phase == core.ClaimPending:
			parts = append(parts, p.pendingClaim(ctx, &pvc))
		}
	}
	statuses := append(append([]core.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, c := range statuses {
		switch {
		case c.State.Waiting != nil && c.State.Waiting.Reason != "" && c.State.Waiting.Reason != "PodInitializing" && c.State.Waiting.Reason != "ContainerCreating":
			parts = append(parts, fmt.Sprintf("container %s is waiting: %s: %s", c.Name, c.State.Waiting.Reason, c.State.Waiting.Message))
		case c.State.Terminated != nil && c.State.Terminated.ExitCode != 0:
			parts = append(parts, fmt.Sprintf("container %s exited with code %d: %s", c.Name, c.State.Terminated.ExitCode, c.State.Terminated.Reason))
		case c.Name == mainContainer(p.Status.Key) && c.State.Running != nil && !c.Ready:
			parts = append(parts, fmt.Sprintf("container %s is running but not ready", c.Name))
		}
	}
	if len(parts) == 0 {
		return string(pod.Status.Phase)
	}
	return fmt.Sprintf("%s, %s", pod.Status.Phase, strings.Join(parts, "; "))
}

// pendingClaim describes a Pending PVC with its StorageClass and the latest
// Warning event of the claim, such as the provisioner's ProvisioningFailed.
// Without permission to read them, the message names where to look.
func (p *Pool) pendingClaim(ctx context.Context, pvc *core.PersistentVolumeClaim) string {
	class := ptr.Deref(pvc.Spec.StorageClassName, "")
	msg := fmt.Sprintf("PVC %s is Pending with StorageClass %q", pvc.Name, class)
	if class != "" {
		var sc storagev1.StorageClass
		if err := p.Client.Get(ctx, client.ObjectKey{Name: class}, &sc); apierrors.IsNotFound(err) {
			msg += ", which does not exist"
		}
	}
	if warning := p.claimWarning(ctx, pvc); warning != "" {
		return msg + "; " + warning
	}
	return msg + "; its events name the cause"
}

// claimWarning returns the latest Warning event of a claim.
func (p *Pool) claimWarning(ctx context.Context, pvc *core.PersistentVolumeClaim) string {
	var events core.EventList
	if err := p.Client.List(ctx, &events, client.InNamespace(pvc.Namespace), client.MatchingFields{
		"involvedObject.kind": "PersistentVolumeClaim", "involvedObject.name": pvc.Name,
	}); err != nil {
		return ""
	}
	var latest *core.Event
	var latestAt time.Time
	for i := range events.Items {
		ev := &events.Items[i]
		if ev.Type != core.EventTypeWarning || ev.InvolvedObject.UID != "" && pvc.UID != "" && ev.InvolvedObject.UID != pvc.UID {
			continue
		}
		at := ev.LastTimestamp.Time
		if ev.EventTime.After(at) {
			at = ev.EventTime.Time
		}
		if latest == nil || at.After(latestAt) {
			latest, latestAt = ev, at
		}
	}
	if latest == nil {
		return ""
	}
	return fmt.Sprintf("latest Warning %s: %s", latest.Reason, condition.Truncate(latest.Message))
}

func (p *Pool) ContainerID(pod *core.Pod) string {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == mainContainer(p.Status.Key) && c.Ready && c.State.Running != nil {
			return c.ContainerID
		}
	}
	return ""
}

func (p *Pool) checkSources(ctx context.Context) error {
	for _, m := range p.Policy.Metrics {
		if m.Object != nil {
			var service core.Service
			if err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.STS.Namespace, Name: m.Object.DescribedObject.Name}, &service); err != nil {
				return err
			}
			if len(service.Spec.Selector) == 0 {
				return fmt.Errorf("metric Service %s has no selector; an Object metric needs a Service that selects exactly the Pods of this pool", service.Name)
			}
			if err := k8s.ValidateResourceOwner(p.Owner, &service); err != nil {
				return fmt.Errorf("metric Service %s is foreign: an Object metric needs a Service owned by %s: %w", service.Name, p.Owner.GetName(), err)
			}
			var selected core.PodList
			if err := p.Client.List(ctx, &selected, client.InNamespace(service.Namespace), client.MatchingLabels(service.Spec.Selector)); err != nil {
				return err
			}
			if len(selected.Items) != len(p.Pods) {
				return fmt.Errorf("metric Service %s selects %d Pods, but the pool has %d", service.Name, len(selected.Items), len(p.Pods))
			}
			for _, pod := range selected.Items {
				if p.Pods[pod.Name] == nil {
					return fmt.Errorf("metric Service %s selects Pod %s, which is not a member of this pool", service.Name, pod.Name)
				}
			}
		}
		var name core.ResourceName
		if m.Resource != nil && m.Resource.Target.Type == v2.UtilizationMetricType {
			name = m.Resource.Name
		}
		if m.ContainerResource != nil && m.ContainerResource.Target.Type == v2.UtilizationMetricType {
			name = m.ContainerResource.Name
		}
		if name == "" {
			continue
		}
		for _, pod := range p.Pods {
			for _, c := range pod.Spec.Containers {
				if m.ContainerResource != nil && c.Name != m.ContainerResource.Container {
					continue
				}
				if q := c.Resources.Requests[name]; q.Sign() <= 0 {
					return fmt.Errorf("%s requires a %s request", c.Name, name)
				}
			}
		}
	}
	return nil
}

// canWriteTargetStatus proves with a server-side dry run that the Operator may
// still update the status of the scale target. The HPA reads the live count
// there, so a step that changes the count is never approved without it.
func (p *Pool) canWriteTargetStatus(ctx context.Context) error {
	var t api.DorisScaleTarget
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.STS.Namespace, Name: p.Status.TargetName}, &t); err != nil {
		return err
	}
	if err := p.Client.Status().Update(ctx, &t, client.DryRunAll); err != nil {
		if apierrors.IsForbidden(err) {
			return fmt.Errorf("the Operator cannot update the status of DorisScaleTarget %s, which the HPA reads; grant update on dorisscaletargets/status: %w", t.Name, err)
		}
		return err
	}
	return nil
}

func (p *Pool) syncTarget(ctx context.Context) (bool, error) {
	p.hpaWait = ""
	var list v2.HorizontalPodAutoscalerList
	if err := p.Client.List(ctx, &list, client.InNamespace(p.STS.Namespace)); err != nil {
		return false, err
	}
	key := p.childKey()
	var h *v2.HorizontalPodAutoscaler
	for i := range list.Items {
		other := &list.Items[i]
		ref := other.Spec.ScaleTargetRef
		if other.Name == key.Name {
			if !p.owned(other) {
				return false, errors.New("foreign HPA")
			}
			h = other
		} else if ref.Kind == "StatefulSet" && ref.Name == p.STS.Name || ref.Kind == "DorisScaleTarget" && ref.Name == key.Name {
			return false, errors.New("another HPA targets this pool")
		} else if ref.Kind == "DorisScaleTarget" && ref.APIVersion == api.GroupVersion.String() {
			var t api.DorisScaleTarget
			err := p.Client.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: key.Namespace}, &t)
			if err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			if t.Status.Selector != "" {
				sel, err := labels.Parse(t.Status.Selector)
				if err != nil {
					return false, err
				}
				for _, pod := range p.Pods {
					if sel.Matches(labels.Set(pod.Labels)) {
						return false, errors.New("overlapping HPA selector")
					}
				}
			}
		}
	}
	var t api.DorisScaleTarget
	err := p.Client.Get(ctx, key, &t)
	if apierrors.IsNotFound(err) {
		if h != nil {
			return p.remove(ctx, false)
		}
		p.Status.HPAName = ""
		t = api.DorisScaleTarget{ObjectMeta: p.metadata(), Spec: api.TargetSpec{Replicas: *p.STS.Spec.Replicas}}
		if err := p.Client.Create(ctx, &t); err != nil {
			return false, err
		}
		p.Status.SampleAfter = p.timestamp()
	} else if err != nil {
		return false, err
	}
	if !p.owned(&t) || !t.DeletionTimestamp.IsZero() {
		return false, errors.New("foreign or terminating scale target")
	}
	p.Status.TargetName = t.Name
	observed := api.TargetStatus{Replicas: p.STS.Status.Replicas, Selector: p.Selector.String()}
	if t.Status != observed {
		t.Status = observed
		if err := p.Client.Status().Update(ctx, &t); err != nil {
			return false, err
		}
	}
	p.Status.RecommendedReplicas = t.Spec.Replicas
	policy := p.Policy.DeepCopy()
	spec := v2.HorizontalPodAutoscalerSpec{ScaleTargetRef: v2.CrossVersionObjectReference{Kind: "DorisScaleTarget", APIVersion: api.GroupVersion.String(), Name: t.Name}, MinReplicas: &policy.MinReplicas, MaxReplicas: policy.MaxReplicas, Metrics: policy.Metrics, Behavior: policy.Behavior}
	hash := Digest(spec)
	if h == nil {
		if p.Status.HPAName != "" {
			// Lost HPA history. Discard any recommendation left by that writer.
			p.hpaWait = fmt.Sprintf("the HPA %s disappeared; its scale target is recreated before a new HPA", p.Status.HPAName)
			return p.remove(ctx, true)
		}
		h = &v2.HorizontalPodAutoscaler{ObjectMeta: p.metadata(), Spec: spec}
		h.Annotations[policyAnnotation] = hash
		h.Annotations[targetUID] = string(t.UID)
		if err := p.Client.Create(ctx, h); err != nil {
			return false, err
		}
		p.Status.HPAName = h.Name
		p.Status.SampleAfter = p.timestamp()
		p.hpaWait = fmt.Sprintf("the HPA %s was just created", h.Name)
		return false, nil
	}
	if h.Annotations[targetUID] != string(t.UID) || !h.DeletionTimestamp.IsZero() {
		p.hpaWait = fmt.Sprintf("the HPA %s belongs to an earlier scale target or is being deleted; it is replaced", h.Name)
		return p.remove(ctx, false)
	}
	p.Status.HPAName = h.Name
	if h.Annotations[policyAnnotation] != hash || !equality.Semantic.DeepDerivative(spec, h.Spec) || len(h.Spec.Metrics) != len(spec.Metrics) {
		h.Spec = spec
		h.Annotations[policyAnnotation] = hash
		p.Status.SampleAfter = p.timestamp()
		p.hpaWait = fmt.Sprintf("the HPA %s was just updated to the policy", h.Name)
		return false, p.Client.Update(ctx, h)
	}
	// HPA versions may omit observedGeneration. Reject a known stale generation.
	switch {
	case ptr.Deref(h.Status.ObservedGeneration, h.Generation) != h.Generation:
		p.hpaWait = fmt.Sprintf("the HPA %s has not processed generation %d yet", h.Name, h.Generation)
		return false, nil
	case len(h.Status.Conditions) == 0:
		p.hpaWait = fmt.Sprintf("the HPA %s has not computed a recommendation yet", h.Name)
		return false, nil
	case h.Status.DesiredReplicas != t.Spec.Replicas:
		p.hpaWait = fmt.Sprintf("the HPA %s wants %s, but its scale target %s still shows %d", h.Name, replicaCount(h.Status.DesiredReplicas), t.Name, t.Spec.Replicas)
		return false, nil
	case t.Spec.Replicas < policy.MinReplicas || t.Spec.Replicas > policy.MaxReplicas:
		p.hpaWait = fmt.Sprintf("the recommendation %d of the HPA %s is outside minReplicas %d and maxReplicas %d", t.Spec.Replicas, h.Name, policy.MinReplicas, policy.MaxReplicas)
		return false, nil
	}
	active, able := false, false
	var reasons []string
	for _, cond := range h.Status.Conditions {
		if cond.Type != v2.ScalingActive && cond.Type != v2.AbleToScale {
			continue
		}
		ok := cond.Status == core.ConditionTrue
		if cond.Type == v2.ScalingActive {
			active = ok
		} else {
			able = ok
		}
		if !ok {
			reasons = append(reasons, fmt.Sprintf("%s=%s %s: %s", cond.Type, cond.Status, cond.Reason, cond.Message))
		}
	}
	if !active || !able {
		if len(reasons) == 0 {
			reasons = append(reasons, "it reports no ScalingActive and AbleToScale conditions")
		}
		p.hpaWait = fmt.Sprintf("the HPA %s cannot scale: %s", h.Name, strings.Join(reasons, "; "))
	}
	return active && able, nil
}

// refreshRecommendation shows the latest HPA recommendation when a check fails
// before syncTarget runs, so a blocked pool does not display a stale one. It
// changes no object.
func (p *Pool) refreshRecommendation(ctx context.Context) {
	if p.Status.TargetName == "" {
		return
	}
	var t api.DorisScaleTarget
	if err := p.Client.Get(ctx, p.childKey(), &t); err == nil && p.owned(&t) && t.DeletionTimestamp.IsZero() {
		p.Status.RecommendedReplicas = t.Spec.Replicas
	}
}

func (p *Pool) mark(ctx context.Context, enable bool) error {
	before := p.STS.DeepCopy()
	if enable {
		if p.STS.Annotations == nil {
			p.STS.Annotations = map[string]string{}
		}
		p.STS.Annotations[Marker] = p.identity()
	} else {
		delete(p.STS.Annotations, Marker)
	}
	return p.Client.Patch(ctx, p.STS, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// Guard reports a wait if the parent, the workload or the Pod that leaves has
// changed since the pass read them. A Pod that is down has no part in the step.
func (p *Pool) Guard(ctx context.Context) error {
	objs := []client.Object{p.Owner, p.STS}
	if pod := p.Pod(p.Status.Action.Ordinal); pod != nil {
		objs = append(objs, pod)
	}
	for _, obj := range objs {
		latest := obj.DeepCopyObject().(client.Object)
		if err := p.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		if latest.GetUID() != obj.GetUID() || latest.GetResourceVersion() != obj.GetResourceVersion() || !latest.GetDeletionTimestamp().IsZero() {
			return Wait("Retrying", fmt.Errorf("%s changed since it was read", obj.GetName()))
		}
	}
	return nil
}

func Matches(st *app.StatefulSet, parent client.Object, key string) bool {
	return st.Annotations[Marker] == string(parent.GetUID())+"/"+key
}

// ReconcileCount is the only automatic scale-up path. It returns true if the
// workload must not change otherwise in this pass. If not, it keeps the live
// count in desired, so that all other changes are applied: they can be what a
// member needs to start.
func ReconcileCount(ctx context.Context, c client.Client, reader client.Reader, owner client.Object, desired, existing *app.StatefulSet, key string, status *api.Status) (bool, error) {
	pool := Find(status, key)
	if pool == nil || pool.CommittedReplicas == 0 {
		return existing.Annotations[Marker] != "", nil
	}
	if !Matches(existing, owner, key) || pool.WorkloadUID != existing.UID || existing.Spec.Replicas == nil {
		return true, nil
	}
	a, n := pool.Action, *existing.Spec.Replicas
	if a != nil && n == a.From && (a.Stage == "Submitted" || a.Stage == "Decommissioning") && pool.Phase == a.Stage && pool.Reason != "ProgressDeadlineExceeded" {
		// Members do not restart while another one hands its work over to them.
		return true, nil
	}
	if a == nil || a.Stage != "Adding" || n != a.From || n != pool.CommittedReplicas || a.To != n+1 || pool.Phase == "Blocked" {
		desired.Spec.Replicas = ptr.To(n)
		return false, nil
	}
	live := owner.DeepCopyObject().(client.Object)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(owner), live); err != nil {
		return true, err
	}
	if live.GetUID() != owner.GetUID() || live.GetResourceVersion() != owner.GetResourceVersion() || !live.GetDeletionTimestamp().IsZero() {
		return true, errors.New("parent changed before scale-up")
	}
	before := existing.DeepCopy()
	existing.Spec.Replicas = ptr.To(a.To)
	return true, c.Patch(ctx, existing, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
