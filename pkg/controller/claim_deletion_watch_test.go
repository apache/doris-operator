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

package controller

import (
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// The status of a cluster changes as soon as the user deletes a PVC that a Pod
// still uses. Kubernetes gives the PVCs of a StatefulSet the labels of its
// selector, and so does the Operator.
func TestClaimDeletionReconcilesItsCluster(t *testing.T) {
	dcr := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-be", Namespace: "test"}}
	for _, component := range []dorisv1.ComponentType{dorisv1.Component_FE, dorisv1.Component_BE, dorisv1.Component_CN, dorisv1.Component_Broker} {
		labels := dorisv1.GenerateStatefulSetSelector(dcr, component)
		if got := dorisClusterOfClaim(labels); got != dcr.Name {
			t.Errorf("DorisCluster %s: got %q from %v", component, got, labels)
		}
		if got := disaggregatedClusterOfClaim(labels); got != "" {
			t.Errorf("the PVC of a DorisCluster belongs to the disaggregated cluster %q", got)
		}
	}
	labels := map[string]string{dv1.DorisDisaggregatedClusterName: "ddc"}
	if got := disaggregatedClusterOfClaim(labels); got != "ddc" {
		t.Errorf("DorisDisaggregatedCluster: got %q", got)
	}
	for _, other := range []map[string]string{labels, nil, {dorisv1.OwnerReference: "my-be"}, {dorisv1.OwnerReference: "my-be", dorisv1.ComponentLabelKey: "cn"}} {
		if got := dorisClusterOfClaim(other); got != "" {
			t.Errorf("a PVC with the labels %v belongs to the DorisCluster %q", other, got)
		}
	}

	live := &corev1.PersistentVolumeClaim{}
	deleted := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: ptr.To(metav1.Now())}}
	for _, tc := range []struct {
		before, after *corev1.PersistentVolumeClaim
		want          bool
	}{{live, deleted, true}, {live, live, false}, {deleted, deleted, false}} {
		if got := claimDeletion.Update(event.UpdateEvent{ObjectOld: tc.before, ObjectNew: tc.after}); got != tc.want {
			t.Errorf("deleted before=%t, after=%t: got %t", tc.before == deleted, tc.after == deleted, got)
		}
	}
	if claimDeletion.Create(event.CreateEvent{Object: live}) || claimDeletion.Delete(event.DeleteEvent{Object: deleted}) {
		t.Error("a PVC that comes or is gone reconciles the cluster")
	}
}
