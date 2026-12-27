/*
Licensed to the Apache Software Foundation (ASF) under one
or more contributor license agreements.  See the NOTICE file
distributed with this work for additional information
regarding copyright ownership.  The ASF licenses this file
to you under the Apache License, Version 2.0 (the
"License"); you may not use this file except in compliance
with the License.  You may obtain a copy of the License at

  http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing,
software distributed under the License is distributed on an
"AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
KIND, either express or implied.  See the License for the
specific language governing permissions and limitations
under the License.
*/

package controller

import (
	"context"
	"maps"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The metadata of an FE say whether Doris removed it. An FE that Doris removed
// cannot start with them again, and an FE that Doris still counts cannot start
// without them. So the claims go when the FE leaves Doris, and only then.

func (w *frontendWorld) claimUIDs() map[string]types.UID {
	w.t.Helper()
	var claims corev1.PersistentVolumeClaimList
	w.must(w.api.List(context.Background(), &claims, client.InNamespace("test")))
	uids := map[string]types.UID{}
	for _, claim := range claims.Items {
		uids[claim.Name] = claim.UID
	}
	return uids
}

func (w *frontendWorld) changeClaims(change func(*corev1.PersistentVolumeClaim)) {
	w.t.Helper()
	var claims corev1.PersistentVolumeClaimList
	w.must(w.api.List(context.Background(), &claims, client.InNamespace("test")))
	for _, claim := range claims.Items {
		change(&claim)
		w.must(w.api.Update(context.Background(), &claim))
	}
}

// recreate deletes the cluster and creates it again. The claims stay.
func (w *frontendWorld) recreate(edit func()) {
	w.t.Helper()
	ctx := context.Background()
	w.must(w.api.Get(ctx, client.ObjectKeyFromObject(w.cluster), w.cluster))
	w.must(w.api.Delete(ctx, w.cluster))
	for _, list := range []client.ObjectList{&corev1.PodList{}, &appsv1.StatefulSetList{}, &corev1.ServiceList{}} {
		w.must(w.api.List(ctx, list, client.InNamespace("test")))
		switch l := list.(type) {
		case *corev1.PodList:
			for i := range l.Items {
				w.must(w.api.Delete(ctx, &l.Items[i]))
			}
		case *appsv1.StatefulSetList:
			for i := range l.Items {
				w.must(w.api.Delete(ctx, &l.Items[i]))
			}
		case *corev1.ServiceList:
			for i := range l.Items {
				w.must(w.api.Delete(ctx, &l.Items[i]))
			}
		}
	}
	w.cluster.SetUID(w.cluster.GetUID() + "-again")
	w.cluster.SetResourceVersion("")
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Status = dorisv1.DorisClusterStatus{}
	case *dv1.DorisDisaggregatedCluster:
		c.Status = dv1.DorisDisaggregatedClusterStatus{}
	}
	edit()
	w.must(w.api.Create(ctx, w.cluster))
	for range 3 {
		w.reconcile()
	}
}

// eachClaimOrigin runs a test with the claims of this release and with those of
// others, which have no mark or the mark of an earlier cluster.
func eachClaimOrigin(t *testing.T, replicas int32, test func(*testing.T, *frontendWorld)) {
	for name, annotations := range map[string]map[string]string{
		"new claims": nil, "claims without a mark": {}, "claims of an earlier cluster": {resource.PVCCreatedForCluster: "earlier"},
	} {
		t.Run(name, func(t *testing.T) {
			eachFrontendWorld(t, replicas, 3, func(t *testing.T, w *frontendWorld) {
				if annotations != nil {
					w.changeClaims(func(pvc *corev1.PersistentVolumeClaim) { pvc.Annotations = maps.Clone(annotations) })
				}
				test(t, w)
			})
		})
	}
}

func TestRemovedFrontendLosesItsClaims(t *testing.T) {
	eachClaimOrigin(t, 5, func(t *testing.T, w *frontendWorld) {
		before := w.claimUIDs()
		w.change(func() { w.setFE(3, 3) })
		w.reconcile()
		w.expectReconciled()
		w.expectFE(3, 0, "d-fe-3", "d-fe-4")
		// The FEs come back before the Operator looks at the cluster again.
		w.change(func() { w.setFE(5, 3) })
		w.reconcile()
		w.expectReconciled()
		w.expectFE(5, 2, "d-fe-3", "d-fe-4")
		after := w.claimUIDs()
		for claim, uid := range before {
			if removed := claim[len(claim)-1] >= '3'; removed == (after[claim] == uid) || after[claim] == "" {
				t.Errorf("%s: its Pod was removed: %t, the claim is the same: %t", claim, removed, after[claim] == uid)
			}
		}
	})
}

// Claims with the names of an FE can belong to someone else.
func TestRemovedFrontendKeepsClaimsOfOthers(t *testing.T) {
	eachFrontendWorld(t, 5, 3, func(t *testing.T, w *frontendWorld) {
		w.changeClaims(func(pvc *corev1.PersistentVolumeClaim) {
			switch pvc.Name[len(pvc.Name)-1] {
			case '3':
				// A user created it before the Pod.
				pvc.Labels = nil
			case '4':
				pvc.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.org/v1", Kind: "Backup", Name: "backup", UID: "backup", Controller: ptr.To(true)}}
			}
		})
		before := w.claimUIDs()
		w.change(func() { w.setFE(3, 3) })
		for range 3 {
			w.reconcile()
		}
		w.expectReconciled()
		w.expectFE(3, 0, "d-fe-3", "d-fe-4")
		if after := w.claimUIDs(); !maps.Equal(after, before) {
			t.Errorf("got the claims %v, want %v", after, before)
		}
	})
}

// A cluster that is created again on its claims can get too few FEs by mistake.
// The claims of the others are still needed: with the right number, the cluster
// works again.
func TestRecreatedClusterWithTooFewFrontends(t *testing.T) {
	eachClaimOrigin(t, 3, func(t *testing.T, w *frontendWorld) {
		before := w.claimUIDs()
		expectClaims := func(when string) {
			t.Helper()
			if after := w.claimUIDs(); !maps.Equal(after, before) {
				t.Errorf("%s: got the claims %v, want %v", when, after, before)
			}
		}
		// Two of three voting FEs are a majority, and one is not.
		for _, replicas := range []int32{2, 1} {
			w.recreate(func() { w.setFE(replicas, replicas); w.setBackend(replicas == 1) })
			expectClaims("with too few FEs")
			if replicas == 1 {
				w.expectBlocked(condition.ReasonWaitFEAvailable, "feSpec.replicas is 1, but PVCs of 3 FEs exist.", "set replicas to 3, and electionNumber to its earlier value")
			} else {
				w.expectReconciled()
			}
			w.change(func() { w.setFE(3, 3); w.setBackend(false) })
			for range 20 {
				w.reconcile()
			}
			w.expectReconciled()
			if t.Failed() {
				return
			}
			w.expectFE(3, w.restarts)
			if st := w.statefulSet(); st.Status.ReadyReplicas != 3 {
				t.Errorf("got %d ready FEs, want 3", st.Status.ReadyReplicas)
			}
			expectClaims("with the right number of FEs")
		}
	})
}
