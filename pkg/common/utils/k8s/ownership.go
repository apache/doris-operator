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

package k8s

import (
	"fmt"
	"slices"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ValidateResourceOwnership accepts legacy non-controller owners while refusing
// to adopt an object belonging to another cluster or controller.
func ValidateResourceOwnership(desired, existing client.Object) error {
	refs := desired.GetOwnerReferences()
	if len(refs) == 0 {
		return nil
	}
	owner := refs[0]
	if controller := metav1.GetControllerOf(desired); controller != nil {
		owner = *controller
	}
	// Objects constructed before admission may not have an owner UID yet.
	if owner.UID == "" {
		return nil
	}
	return validateOwnerReference(owner, existing)
}

// ValidateResourceOwner protects operations that run before the desired child
// is constructed, such as FE SQL scale-down and CG graceful transitions.
func ValidateResourceOwner(owner, existing client.Object) error {
	if owner.GetUID() == "" {
		return nil
	}
	return validateOwnerReference(metav1.OwnerReference{Name: owner.GetName(), UID: owner.GetUID()}, existing)
}
func validateOwnerReference(expected metav1.OwnerReference, existing client.Object) error {
	if other := metav1.GetControllerOf(existing); other != nil && other.UID != expected.UID {
		return fmt.Errorf("resource %s/%s is controlled by %s %s (%s), refusing to overwrite it", existing.GetNamespace(), existing.GetName(), other.Kind, other.Name, other.UID)
	}
	for _, ref := range existing.GetOwnerReferences() {
		if ref.UID == expected.UID && ref.Name == expected.Name {
			return nil
		}
	}
	return fmt.Errorf("resource %s/%s is not owned by %s (%s), refusing to adopt it", existing.GetNamespace(), existing.GetName(), expected.Name, expected.UID)
}

// LostOwner reports an object of cluster that has no owner, as "kubectl delete
// --cascade=orphan" and restored backups leave behind. It still has the label of
// the cluster and a name that the Operator generates. An object of the user with
// copied labels has another name.
func LostOwner(cluster, child client.Object) bool {
	if len(child.GetOwnerReferences()) != 0 || !child.GetDeletionTimestamp().IsZero() {
		return false
	}
	var label string
	var names []string
	switch cluster := cluster.(type) {
	case *dorisv1.DorisCluster:
		label = dorisv1.OwnerReference
		names = append(names, resource.CNAutoscalerName(cluster))
		for _, component := range []dorisv1.ComponentType{dorisv1.Component_FE, dorisv1.Component_BE, dorisv1.Component_CN, dorisv1.Component_Broker} {
			names = append(names, dorisv1.GenerateComponentStatefulSetName(cluster, component),
				dorisv1.GenerateInternalCommunicateServiceName(cluster, component), dorisv1.GenerateExternalServiceName(cluster, component))
		}
	case *dv1.DorisDisaggregatedCluster:
		label = dv1.DorisDisaggregatedClusterName
		if id := child.GetLabels()[dv1.DorisDisaggregatedComputeGroupUniqueId]; id != "" {
			// The group may be gone from the cluster definition.
			group := &dv1.ComputeGroup{UniqueId: id}
			names = append(names, cluster.GetCGStatefulsetName(group), cluster.GetCGServiceName(group), cluster.GetCGExternalServiceName(group))
		} else {
			names = append(names, cluster.GetMSStatefulsetName(), cluster.GetMSServiceName(),
				cluster.GetFEStatefulsetName(), cluster.GetFEServiceName(), cluster.GetFEInternalServiceName())
		}
	}
	return child.GetLabels()[label] == cluster.GetName() && slices.Contains(names, child.GetName())
}

// ValidateServiceOwnership also checks compute group identity. DDC components
// share a single owner UID. After one group is removed its Service can still
// occupy a name requested by another component until cleanup completes.
func ValidateServiceOwnership(desired, existing *corev1.Service) error {
	if err := ValidateResourceOwnership(desired, existing); err != nil {
		return err
	}
	if desired.Spec.Selector[dv1.DorisDisaggregatedClusterName] == "" {
		return nil
	}
	key := dv1.DorisDisaggregatedComputeGroupUniqueId
	want := desired.Spec.Selector[key]
	for _, id := range []string{existing.Labels[key], existing.Spec.Selector[key]} {
		// Earlier Operators let two spellings of one group write the same Service.
		if id != "" && !dv1.SameCGName(id, want) {
			return fmt.Errorf("Service %s/%s belongs to compute group %q, refusing to repurpose it", desired.Namespace, desired.Name, id)
		}
	}
	return nil
}
