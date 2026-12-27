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

package sub_controller

import (
	"context"
	"fmt"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func podWithClaim(st *apps.StatefulSet, pvc *core.PersistentVolumeClaim, ordinal int) *core.Pod {
	return &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", st.Name, ordinal), Namespace: st.Namespace,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(st, apps.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: core.PodSpec{NodeName: "node", Volumes: []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{
			PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}}}}
}

// A claim outlives its cluster. The next cluster with the same name uses it, and
// enlarges it if its spec asks for more, without the annotation that clusters of
// earlier releases need.
func TestClaimsOfAnEarlierCluster(t *testing.T) {
	ctx := context.Background()
	for _, managed := range []bool{true, false} {
		for name, mark := range map[string]string{"no mark": "", "created for": resource.PVCCreatedForCluster} {
			t.Run(fmt.Sprintf("operator=%v/%s", managed, name), func(t *testing.T) {
				owner, desired := claimFixture(managed)
				desired.UID = ""
				old := claimAt(desired, 0, 0)
				if mark != "" {
					metav1.SetMetaDataAnnotation(&old.ObjectMeta, mark, "earlier-cluster")
				}
				desired.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse("12Gi")
				c := fake.NewClientBuilder().WithObjects(old).Build()
				d := &SubDefaultController{K8sclient: c}
				live := desired.DeepCopy()
				report, err := d.PrepareClaims(ctx, owner, live)
				if err != nil || report.state != expanding {
					t.Fatalf("a new cluster cannot use the claims of an earlier one: %+v %v", report, err)
				}
				assertClaimSize(t, c, old, "10Gi")

				live.UID = "sts-id"
				for _, o := range []client.Object{live, podWithClaim(live, old, 0)} {
					if err := c.Create(ctx, o); err != nil {
						t.Fatal(err)
					}
				}
				if report, err = d.PrepareClaims(ctx, owner, desired); err != nil || report.state != expanding {
					t.Fatalf("got %+v %v", report, err)
				}
				assertClaimSize(t, c, old, "12Gi")
			})
		}
	}
}

// Release 26.0.1 compares the claim templates of a compute group with the
// cluster spec, and applies no change to a group whose templates have more.
func TestNewStatefulSetHasNoMarkInItsClaimTemplates(t *testing.T) {
	for _, managed := range []bool{true, false} {
		owner, st := claimFixture(managed)
		st.UID = ""
		want := st.DeepCopy().Spec.VolumeClaimTemplates
		if _, err := (&SubDefaultController{K8sclient: fake.NewClientBuilder().Build()}).PrepareClaims(context.Background(), owner, st); err != nil {
			t.Fatal(err)
		}
		if got := st.Spec.VolumeClaimTemplates; !equality.Semantic.DeepEqual(got, want) {
			t.Errorf("operator=%v: got the claim templates %+v, want %+v", managed, got, want)
		}
	}
}

// The data on a deleted claim are gone when the Pod that uses it stops.
func TestDeletedClaim(t *testing.T) {
	const inUse = "PVC default/data-db-be-0 was deleted, and only the running Pod db-be-0 still keeps its volume. The data on it are lost when this Pod stops. " +
		"Save the data that you need, then delete the Pod: it starts again with a new, empty volume. Other changes of this component wait until then"
	for _, tc := range []struct {
		name          string
		members       int32 // the live replicas
		pod, stopping bool
		waiting       bool
		reason, want  string
	}{
		{"in use", 1, true, false, false, condition.ReasonPVCDeleted, inUse},
		{"its Pod stops", 1, true, true, true, "WaitPVCDeletion", "waiting for deletion of PVC default/data-db-be-0, which Pod db-be-0 still uses"},
		// The replicas went from one to none, and back before the Pod stopped.
		{"its Pod was removed", 0, true, false, true, "WaitPVCDeletion", "waiting for deletion of PVC default/data-db-be-0, which Pod db-be-0 still uses"},
		{"without a Pod", 1, false, false, true, "WaitPVCDeletion", "waiting for deletion of PVC default/data-db-be-0"},
	} {
		for _, managed := range []bool{true, false} {
			for _, integrated := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/operator=%v/integrated=%v", tc.name, managed, integrated), func(t *testing.T) {
					owner, live := claimFixture(managed)
					pvc := claimAt(live, 0, 0)
					now := metav1.Now()
					pvc.DeletionTimestamp, pvc.Finalizers = &now, []string{"kubernetes.io/pvc-protection"}
					if managed {
						pvc.Finalizers = append(pvc.Finalizers, resource.PVCFinalizerLegacy)
					}
					pod := podWithClaim(live, pvc, 0)
					if tc.stopping {
						pod.DeletionTimestamp, pod.Finalizers = &now, []string{"hold"}
					}
					desired := live.DeepCopy()
					live.Spec.Replicas = ptr.To(tc.members)
					objects := []client.Object{live, pvc}
					if tc.pod {
						objects = append(objects, pod)
					}
					c := fake.NewClientBuilder().WithObjects(objects...).Build()
					var err error
					if integrated {
						_, err = (&SubDefaultController{K8sclient: c}).PrepareClaims(context.Background(), owner, desired)
					} else {
						ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: owner.ObjectMeta}
						_, err = (&DisaggregatedSubDefaultController{K8sclient: c, APIReader: c}).PrepareClaims(context.Background(), ddc, desired)
					}
					held, ok := condition.From(err)
					if !ok || held.Reason != tc.reason || held.Waiting != tc.waiting || err.Error() != tc.want {
						t.Errorf("got %+v, want %s: %s", err, tc.reason, tc.want)
					}
				})
			}
		}
	}
}
