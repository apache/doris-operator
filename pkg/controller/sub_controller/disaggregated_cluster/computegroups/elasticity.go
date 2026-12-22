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

package computegroups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Use direct reads for the SQL identity, credentials and the MS/FE snapshots.
func (dcgs *DisaggregatedComputeGroupsController) live(p *scaling.Pool) *DisaggregatedComputeGroupsController {
	d := *dcgs
	d.K8sclient = p.Client
	return &d
}

func (dcgs *DisaggregatedComputeGroupsController) observe(ctx context.Context, p *scaling.Pool, task *decommissionAction) (*mysql.DB, *decommissionSnapshot, error) {
	ddc := p.Owner.(*dv1.DorisDisaggregatedCluster)
	groupID := ""
	for _, g := range ddc.Status.ComputeGroupStatuses {
		if g.UniqueId == p.Group.UniqueId && g.StatefulsetName == p.STS.Name {
			groupID = g.ComputeGroupId
		}
	}
	if groupID == "" || p.Status.ComputeGroupID != "" && p.Status.ComputeGroupID != groupID || task.ComputeGroupID != "" && task.ComputeGroupID != groupID {
		return nil, nil, errors.New("missing or changed compute group ID")
	}
	task.ComputeGroupID = groupID
	db, err := dcgs.getMasterSqlClient(ctx, ddc)
	if err != nil {
		return nil, nil, err
	}
	backends, err := db.GetBackendsByComputeGroupId(groupID)
	if err != nil || len(backends) == 0 {
		db.Close()
		return nil, nil, errors.New("cannot verify compute group membership")
	}
	if task.CloudUniqueID == "" {
		var tag struct {
			ID string `json:"cloud_unique_id"`
		}
		if err := json.Unmarshal([]byte(backends[0].Tag), &tag); err != nil {
			db.Close()
			return nil, nil, err
		}
		task.CloudUniqueID = tag.ID
		if task.CloudUniqueID == "" {
			task.CloudUniqueID = fmt.Sprintf("1:%d:operator", ddc.GetInstanceHashId())
		}
	}
	snap, err := dcgs.decommissionSnapshot(ctx, ddc, p.Group, task, db, backends)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	if p.Status.InstanceID != "" && p.Status.InstanceID != task.InstanceID {
		db.Close()
		return nil, nil, errors.New("MS instance ID changed")
	}
	p.Status.ComputeGroupID = groupID
	p.Status.InstanceID = task.InstanceID
	return db, snap, nil
}

func checkMembers(p *scaling.Pool, snap *decommissionSnapshot, retire bool) error {
	n := *p.STS.Spec.Replicas
	ids := map[string]bool{}
	retained := []string{}
	p.Status.ServingReplicas = 0
	for i := int32(0); i < n; i++ {
		target := retire && i == n-1
		be := snap.Backends[i]
		node, ok := snap.Nodes[i]
		if ok {
			host := node.Host
			if host == "" {
				host = node.IP
			}
			if !p.MatchesHost(p.Pod(i), host) || be != nil && node.HeartbeatPort != be.HeartbeatPort {
				return fmt.Errorf("MS endpoint mismatch for backend %d", i)
			}
			if !target && node.Status != ms.Running {
				err := fmt.Errorf("backend %d is not RUNNING in MS (%s)", i, node.Status)
				// A member that someone retires is never joining.
				retiring := node.Status == ms.Decommissioning || node.Status == ms.Decommissioned
				if !retiring && p.Joining(i) {
					return scaling.Wait("WaitingForRegistration", err)
				}
				return fmt.Errorf("%w. If someone is retiring it by hand, the Operator does not take over or widen that retirement; it waits until the member runs again or the manual retirement is finished", err)
			}
		} else if !target {
			err := fmt.Errorf("backend %d missing in MS", i)
			if p.Joining(i) {
				return scaling.Wait("WaitingForRegistration", err)
			}
			return err
		}
		if be != nil {
			if ids[be.BackendID] {
				return errors.New("duplicate BackendId")
			}
			ids[be.BackendID] = true
			if err := p.CheckBackend(i, be, target); err != nil {
				return err
			}
			if err := bindDecommissionTarget(&decommissionTarget{Ordinal: i}, snap); err != nil {
				return err
			}
		} else if !target {
			err := fmt.Errorf("backend %d missing on master", i)
			if p.Joining(i) {
				return scaling.Wait("WaitingForRegistration", err)
			}
			return err
		}
		for _, view := range snap.FEViews {
			b := view[i]
			if b == nil && target {
				continue
			}
			if err := p.CheckBackend(i, b, target); err != nil {
				return err
			}
			if !target && b.BackendID != be.BackendID {
				return errors.New("inconsistent retained member")
			}
		}
		if i < n-1 {
			retained = append(retained, be.BackendID, scaling.Endpoint(be), node.CloudUniqueID, string(p.Pod(i).UID), p.ContainerID(p.Pod(i)))
		}
		if !target {
			p.Status.ServingReplicas++
		}
	}
	for _, view := range snap.FEViews {
		for i := range view {
			if i < 0 || i >= n {
				return errors.New("unexpected FE member")
			}
		}
	}
	for i := range snap.Nodes {
		if i < 0 || i >= n {
			return errors.New("unexpected MS member")
		}
	}
	p.Last = snap.Backends[n-1]
	p.CloudID = snap.Nodes[n-1].CloudUniqueID
	p.RetainedHash = scaling.Digest(retained)
	if a := p.Status.Action; retire && p.RetainedHash != a.RetainedHash {
		return fmt.Errorf("a retained member of %s changed during step %d->%d (stage %s): its BackendId, endpoint, MS node, Pod UID or container differs from the recorded set. "+
			"The Operator sends no further SQL for this step. A DBA must check ordinals 0 to %d in SHOW BACKENDS, the MS node list and Pod restarts before anything continues",
			p.STS.Name, a.From, a.To, a.Stage, n-2)
	}
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) Inspect(ctx context.Context, p *scaling.Pool) error {
	var task decommissionAction
	db, snap, err := dcgs.live(p).observe(ctx, p, &task)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := checkMembers(p, snap, false); err != nil {
		return err
	}
	group, err := scaling.GroupProperties(db, p)
	if err != nil {
		return err
	}
	a := p.Status.Action
	if a == nil {
		p.CheckWarmupTables(ctx, db)
	}
	if a != nil && a.Stage != "Planned" {
		counts := make([]int64, len(snap.Backends))
		for i, b := range snap.Backends {
			counts[i] = b.TabletNum
		}
		return p.VerifyGroup(ctx, db, group, counts)
	}
	p.CheckShrink = func() error { return scaling.CheckDrainSignals(ctx, p.Pod(*p.STS.Spec.Replicas-1), p.Last) }
	return nil
}

// Advance uses the same journal and all-FE synchronization protocol as a
// manual decommission, independent of the cluster-wide manual switch.
func (dcgs *DisaggregatedComputeGroupsController) Advance(ctx context.Context, p *scaling.Pool, approved bool) error {
	d := dcgs.live(p)
	a := p.Status.Action
	est := p.STS
	raw := est.Annotations[decommissionActionAnnotation]
	task := decommissionAction{Source: "Auto", ActionID: a.ID, FromReplicas: a.From, Replicas: a.To, ComputeGroupID: p.Status.ComputeGroupID}
	if raw != "" {
		task = decommissionAction{}
		if err := json.Unmarshal([]byte(raw), &task); err != nil {
			return err
		}
		if err := task.validate(a.To, a.From, p.Status.ComputeGroupID); err != nil {
			return err
		}
		if task.Source != "Auto" || task.ActionID != a.ID || task.InstanceID != p.Status.InstanceID {
			return errors.New("decommission journal and parent disagree")
		}
		t := task.Targets[0]
		if t.BackendID != a.BackendID || t.CloudUniqueID != a.CloudUniqueID {
			return fmt.Errorf("the decommission journal of %s names BackendId %s (MS node %s), but step %d->%d recorded BackendId %s (MS node %s). "+
				"The Operator sends no further SQL for this step. A DBA must check the journal annotation %s and the backend before anything continues",
				est.Name, t.BackendID, t.CloudUniqueID, a.From, a.To, a.BackendID, a.CloudUniqueID, decommissionActionAnnotation)
		}
	} else if a.Stage != "Draining" {
		return errors.New("automatic decommission journal missing")
	}
	if raw == "" || task.Targets[0].Phase == decommissionPrepared {
		if !approved {
			if raw != "" {
				before := est.DeepCopy()
				delete(est.Annotations, decommissionActionAnnotation)
				if err := p.Client.Patch(ctx, est, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
					return err
				}
			}
			p.Status.Action = nil
			p.Status.Phase = "Cancelled"
			return nil
		}
	} else {
		p.Stage("Decommissioning")
	}
	save := func() error { return d.saveDecommissionAction(ctx, est, &task) }
	db, snap, err := d.observe(ctx, p, &task)
	if err != nil {
		if raw != "" {
			t := &task.Targets[0]
			if t.AbsentSince != nil || t.CompletedAt != nil && t.Phase != decommissionDropping {
				t.AbsentSince = nil
				if t.Phase != decommissionDropping {
					t.CompletedAt = nil
				}
				if saveErr := save(); saveErr != nil {
					return saveErr
				}
			}
		}
		a.IdleSince = nil
		return err
	}
	defer db.Close()
	if err := checkMembers(p, snap, true); err != nil {
		return err
	}
	if raw == "" {
		t := decommissionTarget{Ordinal: a.Ordinal, Phase: decommissionPrepared}
		if err := bindDecommissionTarget(&t, snap); err != nil {
			return err
		}
		if t.BackendID != a.BackendID || t.CloudUniqueID != a.CloudUniqueID {
			return fmt.Errorf("retiring backend %d is now BackendId %s (MS node %s), but step %d->%d recorded BackendId %s (MS node %s). "+
				"The Operator sends no SQL for this step. A DBA must check whether the backend registered again before anything continues",
				a.Ordinal, t.BackendID, t.CloudUniqueID, a.From, a.To, a.BackendID, a.CloudUniqueID)
		}
		task.Targets = []decommissionTarget{t}
	}
	t := &task.Targets[0]
	node := snap.Nodes[a.Ordinal]
	if t.Phase == decommissionPrepared {
		if node.Status != ms.Running || p.Last == nil || p.Last.SystemDecommissioned {
			return errors.New("target is already retiring or missing")
		}
		for _, view := range snap.FEViews {
			if b := view[a.Ordinal]; b == nil || b.SystemDecommissioned {
				return errors.New("FE target changed before submission")
			}
		}
		if err := p.Guard(ctx); err != nil {
			return err
		}
		if raw == "" {
			return save()
		}
	}
	if node.Status == ms.Decommissioned && t.CompletedAt != nil && p.Last != nil {
		ready, err := p.Drained(ctx, p.Last)
		if err != nil || !ready {
			p.Status.Reason = "WaitingForDrain"
			return err
		}
	}
	p.Status.Reason = "WaitingForMS"
	if t.Phase == decommissionSubmitted && node.Status == ms.Running && !submissionSeen(p.Last, snap, a.Ordinal) {
		// The intent was saved before the statement, so the Operator may have
		// stopped in between. It never sends the statement again.
		p.Stage("Decommissioning")
		return unknownSubmission(a)
	}
	if t.Phase == decommissionWaitFESync {
		p.Status.Reason = "WaitingForFESync"
	}
	if t.Phase == decommissionDropping {
		p.Status.Reason = "VerifyingRemoval"
	}
	before := t.Phase
	sql := guardedSQL{db: db, check: func() error { return p.Guard(ctx) }}
	done, err := advanceDecommission(&task, snap, time.Now(), sql, save)
	if t.Phase != decommissionPrepared {
		p.Stage("Decommissioning")
	}
	if before != t.Phase {
		a.LastProgress = metav1.Now()
	}
	if err != nil || !done {
		return err
	}
	if err := p.Guard(ctx); err != nil {
		return err
	}
	return d.finishDecommissionAction(ctx, est, a.To)
}

type guardedSQL struct {
	db    *mysql.DB
	check func() error
}

func (g guardedSQL) DecommissionBE(nodes []*mysql.Backend) error {
	if err := g.check(); err != nil {
		return err
	}
	return g.db.DecommissionBE(nodes)
}
func (g guardedSQL) DropBE(nodes []*mysql.Backend) error {
	if err := g.check(); err != nil {
		return err
	}
	return g.db.DropBE(nodes)
}

// submissionSeen reports whether the master or any FE already shows the
// retiring backend as decommissioned. Old FE versions mark FE first while MS
// still shows RUNNING.
func submissionSeen(master *mysql.Backend, snap *decommissionSnapshot, ordinal int32) bool {
	if master != nil && master.SystemDecommissioned {
		return true
	}
	for _, view := range snap.FEViews {
		if b := view[ordinal]; b != nil && b.SystemDecommissioned {
			return true
		}
	}
	return false
}

// unknownSubmission blocks a step whose DECOMMISSION was recorded but is not
// visible in MS or FE.
func unknownSubmission(a *api.Action) error {
	return scaling.Blocked("SubmissionUnknown", fmt.Errorf("the DECOMMISSION of backend %d (%s) was recorded during step %d->%d, but neither MS nor FE shows it, so the statement may never have been sent. "+
		"The Operator does not send it again. Check the FE audit log for ALTER SYSTEM DECOMMISSION BACKEND \"%s\"; if it is absent, a DBA can submit that statement once and the step continues",
		a.Ordinal, a.Endpoint, a.From, a.To, a.Endpoint))
}
