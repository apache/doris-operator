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

package migrateapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	migration "github.com/apache/doris-operator/pkg/common/apimigration"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var deployments = appsv1.SchemeGroupVersion.WithResource("deployments")

// Only transfer resource types used by the integrated controller. Pods
// indirectly owned by a StatefulSet retain their StatefulSet reference.
var managed = []schema.GroupVersionResource{
	appsv1.SchemeGroupVersion.WithResource("statefulsets"),
	{Version: "v1", Resource: "services"},
	{Version: "v1", Resource: "configmaps"},
	{Version: "v1", Resource: "secrets"},
	{Version: "v1", Resource: "persistentvolumeclaims"},
	{Version: "v1", Resource: "pods"},
	{Group: "autoscaling", Version: "v1", Resource: "horizontalpodautoscalers"},
}

func (s *session) checkStopped(ctx context.Context, initial bool) error {
	p := s.plan
	raw, err := s.api.Resource(deployments).Namespace(p.OperatorNamespace).Get(ctx, p.Operator, metav1.GetOptions{})
	if err != nil {
		return err
	}
	var dep appsv1.Deployment
	if err = runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &dep); err != nil {
		return err
	}
	if initial {
		p.OperatorUID = dep.UID
	}
	if p.OperatorUID != dep.UID || dep.DeletionTimestamp != nil || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 || dep.Status.Replicas != 0 {
		return fmt.Errorf("stop the original Operator Deployment %s/%s first", p.OperatorNamespace, p.Operator)
	}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return err
	}
	pods, err := s.meta.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(p.OperatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String(), Limit: 1})
	if err != nil {
		return err
	}
	if len(pods.Items) > 0 {
		return fmt.Errorf("wait for Operator Pods to exit")
	}
	return nil
}

type child struct {
	Resource, Name string
	UID            types.UID
	Version        string
	Owner, Claim   bool
}

type dependent struct {
	child
	gvr        schema.GroupVersionResource
	meta       metav1.ObjectMeta
	ownerIndex int
	moved      bool
}

// Inspect metadata without collecting the contents of unrelated Secrets.
func (s *session) inventory(ctx context.Context) ([]dependent, error) {
	var result []dependent
	for _, gvr := range managed {
		api := s.meta.Resource(gvr).Namespace(s.plan.Namespace)
		opts := metav1.ListOptions{Limit: 250}
		for {
			list, err := api.List(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("list %s: %w", gvr.Resource, err)
			}
			for _, item := range list.Items {
				d, err := s.plan.identify(gvr, item.ObjectMeta)
				if err != nil {
					return nil, fmt.Errorf("%s/%s: %w", gvr.Resource, item.Name, err)
				}
				if d != nil {
					result = append(result, *d)
				}
			}
			opts.Continue = list.GetContinue()
			if opts.Continue == "" {
				break
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Resource != result[j].Resource {
			return result[i].Resource < result[j].Resource
		}
		return result[i].Name < result[j].Name
	})
	return result, nil
}

func (p *plan) identify(gvr schema.GroupVersionResource, m metav1.ObjectMeta) (*dependent, error) {
	d := &dependent{child: child{Resource: gvr.Resource, Name: m.Name, UID: m.UID, Version: m.ResourceVersion}, gvr: gvr, meta: m}
	for i, ref := range m.OwnerReferences {
		old := ref.UID == p.SourceUID
		next := p.TargetUID != "" && ref.UID == p.TargetUID
		if !old && !next {
			if ref.Name == p.Name && ref.Kind == "DorisCluster" && (ref.APIVersion == migration.Legacy.GroupVersion().String() || ref.APIVersion == migration.Current.GroupVersion().String()) {
				return nil, fmt.Errorf("unexpected DorisCluster UID %s", ref.UID)
			}
			continue
		}
		expected := migration.Legacy
		if next {
			expected = migration.Current
		}
		if d.Owner || ref.Kind != "DorisCluster" || ref.Name != p.Name || ref.APIVersion != expected.GroupVersion().String() {
			return nil, fmt.Errorf("ambiguous owner reference")
		}
		d.Owner, d.ownerIndex, d.moved = true, i, next
	}
	if gvr.Resource == "persistentvolumeclaims" {
		marker := m.Annotations[resource.PVCCreatedForCluster]
		if marker != "" {
			next := p.TargetUID != "" && marker == string(p.TargetUID)
			if marker == string(p.SourceUID) || next {
				if d.Owner && d.moved != next {
					return nil, fmt.Errorf("claim and owner disagree")
				}
				d.Claim, d.moved = true, next
			} else if d.Owner {
				return nil, fmt.Errorf("foreign claim marker")
			}
		}
	}
	if !d.Owner && !d.Claim {
		return nil, nil
	}
	if m.DeletionTimestamp != nil {
		return nil, fmt.Errorf("deletion in progress")
	}
	if owner := metav1.GetControllerOf(&m); owner != nil && (!d.Owner || owner.UID != m.OwnerReferences[d.ownerIndex].UID) {
		return nil, fmt.Errorf("another controller owns the object")
	}
	if gvr.Resource == "horizontalpodautoscalers" {
		return nil, fmt.Errorf("disable autoscaling before migration")
	}
	return d, nil
}

func (s *session) checkWorkloads(ctx context.Context, objects []dependent) error {
	for _, d := range objects {
		volumeMap := d.Resource == "configmaps" && strings.HasPrefix(d.Name, "doris-volume-migration-")
		if d.Resource != "statefulsets" && !volumeMap {
			continue
		}
		obj, err := s.api.Resource(d.gvr).Namespace(s.plan.Namespace).Get(ctx, d.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if obj.GetResourceVersion() != d.Version {
			return fmt.Errorf("%s changed during preflight", d.Name)
		}
		if volumeMap {
			raw, _, _ := unstructured.NestedString(obj.Object, "data", "progress.json")
			var state map[string]any
			if json.Unmarshal([]byte(raw), &state) != nil || state["attempt"] != nil {
				return fmt.Errorf("check volume migration %s before proceeding", d.Name)
			}
			continue
		}
		var st appsv1.StatefulSet
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &st); err != nil {
			return err
		}
		if st.Spec.Replicas == nil || st.Status.ReadyReplicas != *st.Spec.Replicas || st.Status.Replicas != *st.Spec.Replicas ||
			st.Status.ObservedGeneration != st.Generation || st.Status.CurrentRevision != st.Status.UpdateRevision {
			return fmt.Errorf("StatefulSet %s has not settled", d.Name)
		}
	}
	return nil
}

// Refuse to proceed if any recorded dependent disappeared, was replaced,
// acquired a different owner or changed between planning and a write.
func (s *session) inspect(ctx context.Context, writing bool) ([]dependent, error) {
	current, err := s.inventory(ctx)
	if err != nil {
		return nil, err
	}
	if len(current) != len(s.plan.Children) {
		return nil, fmt.Errorf("dependent inventory changed")
	}
	for i, d := range current {
		expected := s.plan.Children[i]
		intent := s.plan.InFlight
		if !writing || (intent != nil && intent.UID == d.UID && intent.ToNew == d.moved) {
			expected.Version = d.Version
		}
		if d.child != expected {
			return nil, fmt.Errorf("%s/%s changed since plan, inspect the handoff before proceeding", d.Resource, d.Name)
		}
	}
	if writing && s.plan.InFlight != nil {
		for i, d := range current {
			s.plan.Children[i].Version = d.Version
		}
		s.plan.InFlight = nil
		if err := s.save(false); err != nil {
			return nil, err
		}
	}
	return current, nil
}

// A single merge patch changes only the matching owner and/or claim marker.
// Both UID and resourceVersion protect against replacement and concurrent edits.
func (s *session) move(ctx context.Context, d dependent, toNew bool) (string, error) {
	target, uid := migration.Current, s.plan.TargetUID
	if !toNew {
		target, uid = migration.Legacy, s.plan.SourceUID
	}
	m := map[string]any{"uid": d.UID, "resourceVersion": d.Version}
	if d.Owner {
		refs := d.meta.OwnerReferences
		refs[d.ownerIndex].UID = uid
		refs[d.ownerIndex].APIVersion = target.GroupVersion().String()
		m["ownerReferences"] = refs
	}
	if d.Claim {
		m["annotations"] = map[string]string{resource.PVCCreatedForCluster: string(uid)}
	}
	patch, err := json.Marshal(map[string]any{"metadata": m})
	if err != nil {
		return "", err
	}
	changed, err := s.meta.Resource(d.gvr).Namespace(s.plan.Namespace).Patch(ctx, d.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return "", err
	}
	return changed.ResourceVersion, nil
}
