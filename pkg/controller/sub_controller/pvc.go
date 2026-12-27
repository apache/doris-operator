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

package sub_controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Older native templates silently ignored size edits. Do not turn such edits
// into billable storage on upgrade without an explicit opt-in.
const allowExpansion = "doris.apache.org/allow-volume-expansion"

func (d *SubDefaultController) PrepareClaims(ctx context.Context, owner *v1.DorisCluster, desired *apps.StatefulSet) (ExpansionReport, error) {
	plan := claimPlan{owner: owner, desired: desired,
		manager: resource.PVCManagerAnnotationLegacy, finalizer: resource.PVCFinalizerLegacy}
	err := plan.reconcile(ctx, d.K8sclient, d.K8srecorder)
	return plan.report, err
}

func (d *DisaggregatedSubDefaultController) PrepareClaims(ctx context.Context, owner *dv1.DorisDisaggregatedCluster, desired *apps.StatefulSet) (ExpansionReport, error) {
	plan := claimPlan{owner: owner, desired: desired,
		manager: resource.PVCManagerAnnotationApache, finalizer: resource.PVCFinalizerApache,
		finish: d.FinishPVCDeletion}
	err := plan.reconcile(ctx, d.K8sclient, d.K8srecorder)
	return plan.report, err
}

// One plan per workload. Never keep claim state across reconciles.
type claimPlan struct {
	owner              client.Object
	desired, live      *apps.StatefulSet
	manager, finalizer string
	reader             client.Reader
	finish             func(context.Context, *core.PersistentVolumeClaim) error
	report             ExpansionReport
	creates            []*core.PersistentVolumeClaim
	requests           []resizeRequest

	// replicas is the number of members whose claims are checked.
	replicas int32
	selector map[string]string
	// existing holds the claims of the StatefulSet by name, and originals the
	// claim templates of live by volume.
	existing, originals map[string]*core.PersistentVolumeClaim
	// changed names the volumes with other settings than the claim templates of
	// live. All their claims have these settings.
	changed map[string]bool
}

type resizeRequest struct {
	claim *core.PersistentVolumeClaim
	patch client.Patch
}

// PreviewClaims checks the volumes of desired like PrepareClaims, but changes
// nothing. The returned text describes a size that the Operator refuses while it
// still applies other changes. The error stops the component.
func PreviewClaims(ctx context.Context, c client.Reader, owner client.Object, desired *apps.StatefulSet) (string, error) {
	plan := claimPlan{owner: owner, desired: desired.DeepCopy(), manager: resource.PVCManagerAnnotationLegacy}
	if _, ok := owner.(*dv1.DorisDisaggregatedCluster); ok {
		plan.manager = resource.PVCManagerAnnotationApache
	}
	if err := plan.plan(ctx, c); err != nil || plan.report.state != expansionBlocked {
		return "", err
	}
	return plan.report.message, nil
}

func (p *claimPlan) reconcile(ctx context.Context, c client.Client, rec record.EventRecorder) error {
	if err := p.plan(ctx, c); err != nil || p.report.state == expansionBlocked {
		return err
	}
	err := p.apply(ctx, c, rec)
	if err != nil && p.report.state == expansionBlocked && !p.scalesOut() && len(p.creates) == 0 {
		// Admission rejected an in-place resize. Keep the error in VolumeExpansion.
		return nil
	}
	return err
}

func (p *claimPlan) scalesOut() bool {
	return p.live == nil || p.replicas > ptr.Deref(p.live.Spec.Replicas, 1)
}

// Validate all ordinals before writing any claim. Keep the immutable template
// for StatefulSet updates, even if the claims have other settings or sizes.
func (p *claimPlan) plan(ctx context.Context, c client.Reader) error {
	p.reader = c
	desired := p.desired
	templates := desired.Spec.VolumeClaimTemplates
	if desired.Spec.Selector != nil {
		p.selector = desired.Spec.Selector.MatchLabels
	}
	p.replicas = ptr.Deref(desired.Spec.Replicas, int32(1))
	var live apps.StatefulSet
	err := c.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if err == nil {
		if live.Spec.Ordinals != nil && live.Spec.Ordinals.Start != 0 {
			return p.report.invalid("StatefulSet %s has nonzero start ordinal %d. No claims have been changed", live.Name, live.Spec.Ordinals.Start)
		}
		if len(templates) == 0 && len(live.Spec.VolumeClaimTemplates) == 0 {
			return nil
		}
		if err := k8s.ValidateResourceOwner(p.owner, &live); err != nil {
			return err
		}
		if live.DeletionTimestamp != nil {
			return condition.Wait("WaitStatefulSetDeletion", fmt.Errorf("waiting for StatefulSet %s to be deleted", live.Name))
		}
		p.live = &live
		if err := p.checkNames(templates); err != nil {
			return err
		}
		if live.Spec.Selector != nil {
			p.selector = live.Spec.Selector.MatchLabels
		}
		// The legacy CN HPA owns the actual count, even if the CR still says one.
		if cluster, ok := p.owner.(*v1.DorisCluster); ok && cluster.Spec.CnSpec != nil && cluster.Spec.CnSpec.AutoScalingPolicy != nil && desired.Name == v1.GenerateComponentStatefulSetName(cluster, v1.Component_CN) {
			p.replicas = ptr.Deref(live.Spec.Replicas, p.replicas)
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	if len(templates) == 0 {
		return nil
	}
	if len(p.selector) == 0 {
		return p.report.invalid("cannot resolve the PVC selector for StatefulSet %s", desired.Name)
	}
	var list core.PersistentVolumeClaimList
	if err := c.List(ctx, &list, client.InNamespace(desired.Namespace), client.MatchingLabels(p.selector)); err != nil {
		return err
	}
	p.existing = make(map[string]*core.PersistentVolumeClaim, len(list.Items))
	for i := range list.Items {
		pvc := &list.Items[i]
		p.existing[pvc.Name] = pvc
	}
	if p.live != nil {
		// Match by name. Reordering the CR does not move a claim to another template.
		p.originals = map[string]*core.PersistentVolumeClaim{}
		for i := range live.Spec.VolumeClaimTemplates {
			original := &live.Spec.VolumeClaimTemplates[i]
			p.originals[original.Name] = original
		}
		if err := p.checkSettings(ctx, templates); err != nil {
			return err
		}
		desired.Spec.VolumeClaimTemplates = live.Spec.VolumeClaimTemplates
	}
	for i := range templates {
		t := &templates[i]
		if err := p.planVolume(ctx, t); err != nil {
			return err
		}
		p.noteRetained(t)
	}
	if p.report.state == expansionBlocked && p.scalesOut() {
		// A refused resize never prevents independent template repairs. Do
		// not increase replicas using a size we have just refused.
		return condition.Block(condition.ReasonExpansionBlocked, errors.New(p.report.message))
	}
	return nil
}

func (p *claimPlan) planVolume(ctx context.Context, t *core.PersistentVolumeClaim) error {
	original := p.originals[t.Name]
	managed := t.Annotations[p.manager] == "operator"
	target := t.Spec.Resources.Requests[core.ResourceStorage]
	uid := string(p.owner.GetUID())
	growth := false
	allowed := managed || p.owner.GetAnnotations()[allowExpansion] == "true"
	// Kubernetes creates claims from the template of the StatefulSet. The
	// Operator creates those that need other settings or another size.
	create := managed || p.changed[t.Name]
	if original == nil {
		if !managed && uid != "" {
			metav1.SetMetaDataAnnotation(&t.ObjectMeta, resource.PVCExpansionOwner, uid)
		}
	} else {
		base := original.Spec.Resources.Requests[core.ResourceStorage]
		growth = target.Cmp(base) > 0
		create = create || target.Cmp(base) != 0
		allowed = allowed || (uid != "" && original.Annotations[resource.PVCExpansionOwner] == uid)
	}
	for n := int32(0); n < p.replicas; n++ {
		name := resource.BuildPVCName(p.desired.Name, strconv.Itoa(int(n)), t.Name)
		if dcr, ok := p.owner.(*v1.DorisCluster); ok && isSharedClaim(dcr, name) {
			return p.report.invalid("PVC %s is referenced by sharedPersistentVolumeClaims and cannot be managed as a component claim", name)
		}
		pvc := p.existing[name]
		if pvc == nil && create {
			var err error
			if pvc, err = p.claim(ctx, name); err != nil {
				return err
			}
		}
		// Authorize the write, not the difference from the immutable template.
		if growth && !allowed && pvc != nil && pvc.Spec.Resources.Requests.Storage().Cmp(target) < 0 {
			p.report.record(expansionBlocked, fmt.Sprintf("review outstanding requests and set %s=true on the cluster before expanding legacy PVC %s to %s", allowExpansion, name, target.String()))
			continue
		}
		if pvc == nil {
			if !create {
				continue
			}
			// Pre-create the exact name used by the StatefulSet before scaling.
			// Native claims must keep their normal retention and finalizer behavior.
			next := t.DeepCopy()
			next.Name, next.Namespace, next.Labels = name, p.desired.Namespace, maps.Clone(p.selector)
			if managed {
				next.Finalizers = []string{p.finalizer}
				metav1.SetMetaDataAnnotation(&next.ObjectMeta, resource.PVCCreatedForCluster, uid)
			} else {
				metav1.SetMetaDataAnnotation(&next.ObjectMeta, resource.PVCExpansionOwner, uid)
			}
			p.creates = append(p.creates, next)
			if growth {
				p.report.observe(next, target)
			}
			continue
		}
		if !claimMatches(pvc, p.owner, p.live) {
			return p.report.blocked("PVC %s has a different owner. Verify its identity before changing storage", name)
		}
		if pvc.DeletionTimestamp != nil {
			if managed && p.finish != nil {
				if err := p.finish(ctx, pvc); err != nil {
					return err
				}
			}
			return condition.Wait("WaitPVCDeletion", fmt.Errorf("waiting for deletion of PVC %s/%s", pvc.Namespace, name))
		}
		if pvc.Status.Phase == core.ClaimLost {
			return p.report.blocked("PVC %s has lost its volume", name)
		}
		current := pvc.Spec.Resources.Requests[core.ResourceStorage]
		if current.Cmp(target) > 0 {
			p.report.record(expansionBlocked, fmt.Sprintf("PVC %s already requests %s, above the configured %s. Storage will not be shrunk. Set the size of volume %s in the cluster spec to the size of its claims", name, current.String(), target.String(), t.Name))
			continue
		}
		if current.Cmp(target) < 0 {
			if current.Sign() <= 0 || (!managed && !growth) {
				return p.report.blocked("PVC %s requests %s, below the configured %s. Verify that it belongs to this cluster and enlarge it, or set the size of volume %s in the cluster spec to the size of its claims", name, current.String(), target.String(), t.Name)
			}
			if t.Spec.StorageClassName != nil && !ptr.Equal(t.Spec.StorageClassName, pvc.Spec.StorageClassName) {
				return p.report.blocked("cannot expand PVC %s to %s: it has %s, but volume %s in the cluster spec has %q. Write the storage class of the claims in the cluster spec, or restore the previous size",
					name, target.String(), setting(storageClass, p.claimSettings(pvc)[storageClass]), t.Name, *t.Spec.StorageClassName)
			}
			// WaitForFirstConsumer needs the Pod to schedule before binding.
			// Observe and requeue without holding back the StatefulSet.
			if pvc.Status.Phase == core.ClaimPending {
				p.report.observe(pvc, target)
				continue
			}
			verified, err := p.verifyResizeOwner(ctx, pvc, n, managed)
			if err != nil {
				return err
			}
			if !verified {
				p.report.record(expanding, fmt.Sprintf("waiting for the StatefulSet Pod to verify retained PVC %s before expansion", name))
				continue
			}
			next := pvc.DeepCopy()
			next.Spec.Resources.Requests[core.ResourceStorage] = target
			p.requests = append(p.requests, resizeRequest{next, client.MergeFromWithOptions(pvc, client.MergeFromWithOptimisticLock{})})
		}
		if growth || current.Cmp(target) < 0 {
			p.report.observe(pvc, target)
		}
	}
	return nil
}

// noteRetained records retained claims of absent members that are smaller
// than the template. They are not changed while their member is absent, so
// VolumeExpansion names them instead of reporting them as expanded.
func (p *claimPlan) noteRetained(t *core.PersistentVolumeClaim) {
	target := t.Spec.Resources.Requests[core.ResourceStorage]
	prefix := t.Name + "-" + p.desired.Name + "-"
	var names []string
	for name, pvc := range p.existing {
		ordinal, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if !strings.HasPrefix(name, prefix) || err != nil || strconv.Itoa(ordinal) != strings.TrimPrefix(name, prefix) || int32(ordinal) < p.replicas {
			continue
		}
		if pvc.DeletionTimestamp != nil || !claimMatches(pvc, p.owner, p.live) {
			continue
		}
		if pvc.Spec.Resources.Requests.Storage().Cmp(target) < 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	p.report.deferred = append(p.report.deferred, names...)
}

// Older StatefulSet claims lack a cluster UID. Require the current workload's
// Pod to reference such a claim before modifying storage. Labels alone can
// survive deleting and recreating a cluster under the same name.
func (p *claimPlan) verifyResizeOwner(ctx context.Context, pvc *core.PersistentVolumeClaim, ordinal int32, managed bool) (bool, error) {
	if markedForCluster(pvc, p.owner.GetUID()) {
		return true, nil
	}
	if p.live == nil {
		return false, p.report.blocked("cannot verify PVC %s without an existing StatefulSet", pvc.Name)
	}
	if managed && pvc.Annotations[p.manager] == "operator" {
		return true, nil
	}
	key := client.ObjectKey{Namespace: pvc.Namespace, Name: fmt.Sprintf("%s-%d", p.live.Name, ordinal)}
	var pod core.Pod
	err := p.reader.Get(ctx, key, &pod)
	if apierrors.IsNotFound(err) {
		// A retained native claim can outlive its Pod. Let the StatefulSet
		// recreate that ordinal, then verify its mount on the next reconcile.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if metav1.IsControlledBy(&pod, p.live) {
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name {
				return true, nil
			}
		}
	}
	return false, p.report.blocked("cannot verify that Pod %s of StatefulSet %s uses legacy PVC %s", key.Name, p.live.Name, pvc.Name)
}

func (p *claimPlan) apply(ctx context.Context, c client.Client, rec record.EventRecorder) error {
	// Admission checks StorageClass and quota without granting cluster-wide
	// reads. A race after dry-run is retried from live requests, never rolled back.
	for _, dry := range []bool{true, false} {
		if dry && len(p.requests) == 0 {
			continue
		}
		for _, req := range p.requests {
			var opts []client.PatchOption
			if dry {
				opts = append(opts, client.DryRunAll)
			}
			if err := c.Patch(ctx, req.claim.DeepCopy(), req.patch, opts...); err != nil {
				if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) {
					return p.report.blocked("cannot expand PVC %s (%s). Check StorageClass allowVolumeExpansion, quota, permissions and PVC events", req.claim.Name, apierrors.ReasonForError(err))
				}
				return err
			}
			if !dry && rec != nil {
				rec.Eventf(p.owner, core.EventTypeNormal, PVCUpdate, "Requested %s for PVC %s", req.claim.Spec.Resources.Requests.Storage().String(), req.claim.Name)
			}
		}
		for _, claim := range p.creates {
			var opts []client.CreateOption
			if dry {
				opts = append(opts, client.DryRunAll)
			}
			if err := c.Create(ctx, claim.DeepCopy(), opts...); err != nil {
				if apierrors.IsAlreadyExists(err) {
					return p.report.blocked("PVC %s already exists. Check its labels and ownership", claim.Name)
				}
				return err
			}
			if !dry && rec != nil {
				rec.Eventf(p.owner, core.EventTypeNormal, PVCCreate, "Created PVC %s", claim.Name)
			}
		}
	}
	return nil
}

func claimMatches(pvc *core.PersistentVolumeClaim, owner client.Object, live *apps.StatefulSet) bool {
	for _, key := range []string{resource.PVCCreatedForCluster, resource.PVCExpansionOwner} {
		if uid := pvc.Annotations[key]; uid != "" && uid != string(owner.GetUID()) {
			return false
		}
	}
	for _, ref := range pvc.OwnerReferences {
		if ref.UID == owner.GetUID() || (live != nil && ref.UID == live.UID) {
			continue
		}
		if ptr.Deref(ref.Controller, false) || ref.Kind == "DorisCluster" || ref.Kind == "DorisDisaggregatedCluster" || ref.Kind == "StatefulSet" {
			return false
		}
	}
	return true
}

func isSharedClaim(dcr *v1.DorisCluster, name string) bool {
	for _, external := range dcr.Spec.SharedPersistentVolumeClaims {
		if external.PersistentVolumeClaimName == name {
			return true
		}
	}
	return false
}

func markedForCluster(pvc *core.PersistentVolumeClaim, uid types.UID) bool {
	return uid != "" && (pvc.Annotations[resource.PVCCreatedForCluster] == string(uid) || pvc.Annotations[resource.PVCExpansionOwner] == string(uid))
}
