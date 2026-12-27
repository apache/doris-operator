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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// edit changes a claim, a claim template or a volume of the cluster spec.
type edit func(*core.PersistentVolumeClaim)

func edits(all ...edit) edit {
	return func(c *core.PersistentVolumeClaim) {
		for _, change := range all {
			change(c)
		}
	}
}

func asIs(*core.PersistentVolumeClaim) {}

func class(name string) edit {
	return func(c *core.PersistentVolumeClaim) { c.Spec.StorageClassName = &name }
}

func size(request string) edit {
	return func(c *core.PersistentVolumeClaim) {
		c.Spec.Resources.Requests[core.ResourceStorage] = quantity.MustParse(request)
	}
}

func annotation(key, value string) edit {
	return func(c *core.PersistentVolumeClaim) { metav1.SetMetaDataAnnotation(&c.ObjectMeta, key, value) }
}

func modes(all ...core.PersistentVolumeAccessMode) edit {
	return func(c *core.PersistentVolumeClaim) { c.Spec.AccessModes = all }
}

func unbound(c *core.PersistentVolumeClaim) {
	c.Status = core.PersistentVolumeClaimStatus{Phase: core.ClaimPending}
}

func terminating(c *core.PersistentVolumeClaim) {
	c.DeletionTimestamp, c.Finalizers = ptr.To(metav1.Now()), []string{"kubernetes.io/pvc-protection"}
}

// claimCase is a StatefulSet with the volumes data and data-log and a cluster
// spec that adds one member.
type claimCase struct {
	managed bool
	// created is the volume data when the StatefulSet was created, and spec is
	// the volume in the cluster spec now.
	created, spec edit
	// claims are the claims of the volume data of the current members. A
	// missing claim is nil.
	claims []edit
}

func (tc claimCase) prepare(t *testing.T) (client.Client, *apps.StatefulSet, ExpansionReport, error) {
	t.Helper()
	owner, live := claimFixture(tc.managed)
	desired := live.DeepCopy()
	live.Spec.Replicas = ptr.To(int32(len(tc.claims)))
	tc.created(&live.Spec.VolumeClaimTemplates[0])
	objects := []client.Object{live}
	for i, change := range tc.claims {
		if change != nil {
			claim := claimAt(live, 0, i)
			change(claim)
			objects = append(objects, claim)
		}
		objects = append(objects, claimAt(live, 1, i))
	}
	c := fake.NewClientBuilder().WithObjects(objects...).Build()
	desired.Spec.Replicas = ptr.To(int32(len(tc.claims) + 1))
	tc.created(&desired.Spec.VolumeClaimTemplates[0])
	tc.spec(&desired.Spec.VolumeClaimTemplates[0])
	report, err := (&SubDefaultController{K8sclient: c}).PrepareClaims(context.Background(), owner, desired)
	return c, live, report, err
}

// added returns the claims of the volume data for the members without one.
func (tc claimCase) added(t *testing.T, c client.Client) []string {
	t.Helper()
	var list core.PersistentVolumeClaimList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	var added []string
	for _, claim := range list.Items {
		var ordinal int
		if _, err := fmt.Sscanf(claim.Name, "data-db-be-%d", &ordinal); err == nil && claim.UID == "" {
			added = append(added, fmt.Sprintf("%d %s %s", ordinal, ptr.Deref(claim.Spec.StorageClassName, "-"), claim.Spec.Resources.Requests.Storage()))
		}
	}
	return added
}

// The cluster spec describes the volumes as they are, although the StatefulSet
// still has the settings of the day when it was created. New members get
// volumes like the others.
func TestClaimsThatMatchTheClusterSpec(t *testing.T) {
	const iops = "example.com/iops"
	unlabeled := func(c *core.PersistentVolumeClaim) { c.Labels = nil }
	for name, tc := range map[string]struct {
		claimCase
		added []string
	}{
		"nothing changed":                  {claimCase{false, class("old"), asIs, []edit{asIs, asIs}}, nil},
		"nothing changed, Operator claims": {claimCase{true, class("old"), asIs, []edit{asIs, asIs}}, []string{"2 old 10Gi"}},
		"default class written later":      {claimCase{false, asIs, class("standard"), []edit{class("standard"), class("standard")}}, []string{"2 standard 10Gi"}},
		"all claims replaced":              {claimCase{false, class("old"), class("new"), []edit{class("new"), class("new")}}, []string{"2 new 10Gi"}},
		"all Operator claims replaced":     {claimCase{true, class("old"), class("new"), []edit{class("new"), class("new")}}, []string{"2 new 10Gi"}},
		"replaced by claims of the user":   {claimCase{false, class("old"), class("new"), []edit{edits(class("new"), unlabeled), edits(class("new"), unlabeled)}}, []string{"2 new 10Gi"}},
		"one claim is missing":             {claimCase{false, class("old"), class("new"), []edit{class("new"), nil}}, []string{"1 new 10Gi", "2 new 10Gi"}},
		"first member":                     {claimCase{false, class("old"), class("new"), nil}, []string{"0 new 10Gi"}},
		"annotated by hand":                {claimCase{false, asIs, annotation(iops, "3000"), []edit{annotation(iops, "3000"), annotation(iops, "3000")}}, []string{"2 - 10Gi"}},
		"another order of access modes":    {claimCase{false, modes(core.ReadWriteOnce, core.ReadOnlyMany), modes(core.ReadOnlyMany, core.ReadWriteOnce), []edit{asIs, asIs}}, nil},
		"different claims":                 {claimCase{false, class("old"), asIs, []edit{asIs, class("new")}}, nil},
		"enlarged by hand":                 {claimCase{false, asIs, size("20Gi"), []edit{size("20Gi"), size("20Gi")}}, []string{"2 - 20Gi"}},
		"enlarged claims of the user":      {claimCase{false, asIs, size("20Gi"), []edit{edits(size("20Gi"), unlabeled), size("20Gi")}}, []string{"2 - 20Gi"}},
		"enlarged and replaced":            {claimCase{false, class("old"), edits(class("new"), size("20Gi")), []edit{edits(class("new"), size("20Gi")), edits(class("new"), size("20Gi"))}}, []string{"2 new 20Gi"}},
		"replaced by smaller claims":       {claimCase{false, asIs, size("5Gi"), []edit{size("5Gi"), size("5Gi")}}, []string{"2 - 5Gi"}},
		"Operator claims are smaller":      {claimCase{true, asIs, size("5Gi"), []edit{size("5Gi"), size("5Gi")}}, []string{"2 - 5Gi"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, live, report, err := tc.prepare(t)
			if err != nil || report.state == expansionBlocked {
				t.Fatalf("the Operator refuses the cluster spec: %v %+v", err, report)
			}
			if got := tc.claimCase.added(t, c); !slices.Equal(got, tc.added) {
				t.Errorf("new claims %q, want %q", got, tc.added)
			}
			for i, change := range tc.claims {
				if change == nil {
					continue
				}
				want := claimAt(live, 0, i)
				change(want)
				assertClaimSize(t, c, want, want.Spec.Resources.Requests.Storage().String())
			}
		})
	}
}

// Only the user can correct these cluster specs, so the message names what they
// have to restore. The Operator then continues.
func TestClaimsThatDifferFromTheClusterSpec(t *testing.T) {
	const iops = "example.com/iops"
	const correct = ". Kubernetes cannot change these settings. Restore them in the cluster spec"
	const again = ". If the new settings are the right ones, delete StatefulSet db-be and its Pending claims, which have no storage yet. The Operator creates them again"
	selector := func(c *core.PersistentVolumeClaim) {
		c.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"disk": "a"}}
	}
	operator := edits(annotation(resource.PVCManagerAnnotationLegacy, "operator"), annotation("app.doris.components/hash", "1"))
	for name, tc := range map[string]struct {
		claimCase
		want string
	}{
		"storage class":                 {claimCase{false, class("old"), class("new"), []edit{asIs, asIs}}, `volume data has storage class "old" instead of "new"` + correct},
		"storage class, Operator":       {claimCase{true, class("old"), class("new"), []edit{asIs, asIs}}, `volume data has storage class "old" instead of "new"` + correct},
		"one member is new":             {claimCase{true, class("old"), class("new"), []edit{asIs, class("new")}}, `volume data has storage class "old" instead of "new" (except PVC data-db-be-1)` + correct},
		"all claims have another class": {claimCase{false, class("old"), class("new"), []edit{class("other"), class("other")}}, `volume data has storage class "other" instead of "new"` + correct},
		"each claim has another class": {claimCase{false, class("old"), class("new"), []edit{class("a"), class("b"), class("c"), class("d"), class("e")}},
			`volume data has storage class "old" instead of "new" (except PVC data-db-be-0, data-db-be-1, data-db-be-2 and 2 more)` + correct},
		"storage class removed": {claimCase{false, class("old"), func(c *core.PersistentVolumeClaim) { c.Spec.StorageClassName = nil }, []edit{asIs}}, `volume data has storage class "old" instead of none` + correct},
		"static provisioning":   {claimCase{false, asIs, class("new"), []edit{asIs}}, `volume data has no storage class instead of "new"` + correct},
		"annotation added":      {claimCase{false, asIs, annotation(iops, "3000"), []edit{asIs}}, `volume data has no annotation example.com/iops instead of "3000"` + correct},
		"annotation changed":    {claimCase{false, annotation(iops, "100"), annotation(iops, "3000"), []edit{asIs}}, `volume data has annotation example.com/iops "100" instead of "3000"` + correct},
		"long annotation":       {claimCase{false, annotation(iops, strings.Repeat("a", 5000)), annotation(iops, "3000"), []edit{asIs}}, `volume data has annotation example.com/iops "` + strings.Repeat("a", 79) + `..." instead of "3000"` + correct},
		"access modes":          {claimCase{false, asIs, modes(core.ReadWriteMany), []edit{asIs}}, `volume data has access modes [ReadWriteOnce] instead of [ReadWriteMany]` + correct},
		"volume mode":           {claimCase{false, asIs, func(c *core.PersistentVolumeClaim) { c.Spec.VolumeMode = ptr.To(core.PersistentVolumeBlock) }, []edit{asIs}}, `volume data has volume mode Filesystem instead of Block` + correct},
		"another field":         {claimCase{false, asIs, selector, []edit{asIs}}, `volume data has no persistentVolumeClaimSpec.selector instead of {"matchLabels":{"disk":"a"}}` + correct},
		"provisioner":           {claimCase{false, asIs, operator, []edit{asIs}}, `volume data has provisioner StatefulSet instead of Operator` + correct},
		"two settings":          {claimCase{false, class("old"), edits(class("new"), annotation(iops, "3000")), []edit{asIs}}, `volume data has no annotation example.com/iops instead of "3000", storage class "old" instead of "new"` + correct},
		"the class is mistyped": {claimCase{false, class("fsat"), class("fast"), []edit{unbound, unbound}}, `volume data has storage class "fsat" instead of "fast"` + correct + again},
		"a volume is chosen": {claimCase{false, class("old"), class("new"), []edit{edits(unbound, func(c *core.PersistentVolumeClaim) { c.Spec.VolumeName = "pv" })}},
			`volume data has storage class "old" instead of "new"` + correct},
		"some claims have files": {claimCase{false, class("old"), class("new"), []edit{asIs, unbound}}, `volume data has storage class "old" instead of "new"` + correct},
	} {
		t.Run(name, func(t *testing.T) {
			c, live, report, err := tc.prepare(t)
			held, ok := condition.From(err)
			if !ok || held.Reason != condition.ReasonInvalidConfiguration || report.state != expansionBlocked {
				t.Fatalf("not reported as a wrong configuration: %v %+v", err, report)
			}
			if want := "the cluster spec does not match the existing claims of StatefulSet db-be: " + tc.want; err.Error() != want {
				t.Errorf("got  %s\nwant %s", err, want)
			}
			if !condition.NamesStatefulSet(err.Error(), live.Name) {
				t.Errorf("the message does not name StatefulSet %s: %v", live.Name, err)
			}
			if added := tc.claimCase.added(t, c); len(added) != 0 {
				t.Errorf("created the claims %q", added)
			}
			tc.spec = asIs
			if _, _, report, err := tc.prepare(t); err != nil || report.state == expansionBlocked {
				t.Errorf("the Operator refuses the restored settings: %v %+v", err, report)
			}
		})
	}
}

// Volumes with the same mistake share one part of the message.
func TestClaimSettingsOfSeveralVolumes(t *testing.T) {
	owner, live := claimFixture(false)
	desired := live.DeepCopy()
	for i := range live.Spec.VolumeClaimTemplates {
		class("old")(&live.Spec.VolumeClaimTemplates[i])
		class("new")(&desired.Spec.VolumeClaimTemplates[i])
	}
	c := fake.NewClientBuilder().WithObjects(live, claimAt(live, 0, 0), claimAt(live, 1, 0)).Build()
	_, err := (&SubDefaultController{K8sclient: c}).PrepareClaims(context.Background(), owner, desired)
	if err == nil || !strings.Contains(err.Error(), `: volumes data, data-log have storage class "old" instead of "new". `) {
		t.Fatalf("got %v", err)
	}
}

// A claim that the user is replacing does not count. The Operator waits until it
// is gone.
func TestClaimsBeingReplaced(t *testing.T) {
	tc := claimCase{false, class("old"), class("new"), []edit{class("new"), terminating}}
	_, _, _, err := tc.prepare(t)
	if held, ok := condition.From(err); !ok || held.Reason != "WaitPVCDeletion" || !held.Waiting {
		t.Fatalf("got %v", err)
	}
}

func TestVolumeNamesOfTheClusterSpec(t *testing.T) {
	for name, tc := range map[string]struct {
		change func([]core.PersistentVolumeClaim) []core.PersistentVolumeClaim
		want   string
	}{
		"removed": {func(v []core.PersistentVolumeClaim) []core.PersistentVolumeClaim { return v[:1] }, "volume data"},
		"renamed": {func(v []core.PersistentVolumeClaim) []core.PersistentVolumeClaim {
			v[0].Name = "disk1"
			return v
		}, "volumes data-log, disk1"},
		"added": {func(v []core.PersistentVolumeClaim) []core.PersistentVolumeClaim {
			next := v[0].DeepCopy()
			next.Name = "disk1"
			return append(v, *next)
		}, "volumes data, data-log, disk1"},
		"none": {func([]core.PersistentVolumeClaim) []core.PersistentVolumeClaim { return nil }, "no volumes"},
	} {
		t.Run(name, func(t *testing.T) {
			owner, live := claimFixture(false)
			desired := live.DeepCopy()
			desired.Spec.VolumeClaimTemplates = tc.change(desired.Spec.VolumeClaimTemplates)
			c := fake.NewClientBuilder().WithObjects(live, claimAt(live, 0, 0), claimAt(live, 1, 0)).Build()
			d := &SubDefaultController{K8sclient: c}
			_, err := d.PrepareClaims(context.Background(), owner, desired)
			want := "StatefulSet db-be has volumes data, data-log, but the cluster spec and the configuration file describe " + tc.want +
				". Kubernetes cannot add, rename or remove volumes of a StatefulSet. Restore the volumes in the cluster spec or the data directories in the configuration file"
			if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonInvalidConfiguration || err.Error() != want {
				t.Fatalf("got  %v\nwant %s", err, want)
			}
			if _, err := d.PrepareClaims(context.Background(), owner, live.DeepCopy()); err != nil {
				t.Fatalf("the Operator refuses the restored volumes: %v", err)
			}
		})
	}
}

// A size that differs from the claims does not hold back other changes, but the
// Operator adds no member with it. The messages say what to correct.
func TestClaimSizesThatDifferFromTheClusterSpec(t *testing.T) {
	const correct = " Set the size of volume data in the cluster spec to the size of its claims"
	const restore = ". Write the storage class of the claims in the cluster spec, or restore the previous size"
	for name, tc := range map[string]struct {
		claimCase
		hard bool // stops the component, even if it adds no member
		want string
	}{
		"enlarged by hand":        {claimCase{false, asIs, asIs, []edit{size("20Gi"), size("20Gi")}}, false, "PVC data-db-be-0 already requests 20Gi, above the configured 10Gi. Storage will not be shrunk." + correct},
		"smaller cluster spec":    {claimCase{false, asIs, size("5Gi"), []edit{asIs, asIs}}, false, "PVC data-db-be-0 already requests 10Gi, above the configured 5Gi. Storage will not be shrunk." + correct},
		"smaller, Operator":       {claimCase{true, asIs, size("5Gi"), []edit{asIs, asIs}}, false, "PVC data-db-be-0 already requests 10Gi, above the configured 5Gi. Storage will not be shrunk." + correct},
		"larger cluster spec":     {claimCase{false, asIs, size("20Gi"), []edit{size("20Gi"), asIs}}, false, "review outstanding requests and set doris.apache.org/allow-volume-expansion=true on the cluster before expanding legacy PVC data-db-be-1 to 20Gi"},
		"one claim is smaller":    {claimCase{false, asIs, asIs, []edit{asIs, size("5Gi")}}, true, "PVC data-db-be-1 requests 5Gi, below the configured 10Gi. Verify that it belongs to this cluster and enlarge it, or set the size of volume data in the cluster spec to the size of its claims"},
		"growing another disk":    {claimCase{true, class("old"), size("20Gi"), []edit{class("new")}}, true, `cannot expand PVC data-db-be-0 to 20Gi: it has storage class "new", but volume data in the cluster spec has "old"` + restore},
		"growing an unknown disk": {claimCase{true, class("old"), size("20Gi"), []edit{func(c *core.PersistentVolumeClaim) { c.Spec.StorageClassName = nil }}}, true, `cannot expand PVC data-db-be-0 to 20Gi: it has no storage class, but volume data in the cluster spec has "old"` + restore},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, report, err := tc.prepare(t)
			if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonExpansionBlocked || err.Error() != tc.want || report.message != tc.want {
				t.Fatalf("got  %v %+v\nwant %s", err, report, tc.want)
			}
			if added := tc.claimCase.added(t, c); len(added) != 0 {
				t.Errorf("created the claims %q", added)
			}
			// The same cluster spec without the new member.
			var live apps.StatefulSet
			owner, desired := claimFixture(tc.managed)
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(desired), &live); err != nil {
				t.Fatal(err)
			}
			desired.Spec.Replicas = live.Spec.Replicas
			tc.created(&desired.Spec.VolumeClaimTemplates[0])
			tc.spec(&desired.Spec.VolumeClaimTemplates[0])
			report, err = (&SubDefaultController{K8sclient: c}).PrepareClaims(context.Background(), owner, desired)
			if (err != nil) != tc.hard || report.message != tc.want {
				t.Errorf("without a new member: got %v %+v", err, report)
			}
		})
	}
}
