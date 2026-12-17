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
				return fmt.Errorf("backend %d is not RUNNING in MS", i)
			}
		} else if !target {
			return fmt.Errorf("backend %d missing in MS", i)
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
			return fmt.Errorf("backend %d missing on master", i)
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
	if retire && p.RetainedHash != p.Status.Action.RetainedHash {
		return errors.New("retained member identity changed")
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
			return errors.New("journal backend identity changed")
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
			return errors.New("retiring identity changed")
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
	if t.Phase == decommissionSubmitted && node.Status == ms.Running {
		p.Status.Reason = "SubmissionUnknown"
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
