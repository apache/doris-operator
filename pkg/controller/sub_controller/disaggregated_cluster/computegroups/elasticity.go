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
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	gomysql "github.com/go-sql-driver/mysql"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			retained = append(retained, be.BackendID, scaling.Endpoint(be), node.CloudUniqueID)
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
		return fmt.Errorf("another backend took the place of a member of %s that stays", p.STS.Name)
	}
	return nil
}

// fragmentLimit is how long the query fragments of a node may delay its removal
// after Doris has moved its tablets away.
const fragmentLimit = 5 * time.Minute

func (dcgs *DisaggregatedComputeGroupsController) Inspect(ctx context.Context, p *scaling.Pool) error {
	// Ask every FE, as each step does. A missing privilege then stops the pool
	// before anything changes.
	task := decommissionAction{Source: "Auto"}
	db, snap, err := dcgs.live(p).observe(ctx, p, &task)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := checkMembers(p, snap, false); err != nil {
		return err
	}
	if a := p.Status.Action; a != nil && a.Stage != "Planned" {
		var counts []int64
		for i := int32(0); i < *p.STS.Spec.Replicas; i++ {
			counts = append(counts, snap.Backends[i].TabletNum)
		}
		return p.VerifyBalance(db, counts)
	}
	p.CheckShrink = func() error { return scaling.CheckDrainSignals(ctx, p.Pod(*p.STS.Spec.Replicas-1), p.Last) }
	return nil
}

// Registered reports whether the master FE or MS has a backend of the ordinal.
func (dcgs *DisaggregatedComputeGroupsController) Registered(ctx context.Context, p *scaling.Pool, ordinal int32) (bool, error) {
	var task decommissionAction
	db, snap, err := dcgs.live(p).observe(ctx, p, &task)
	if err != nil {
		return false, err
	}
	db.Close()
	_, inMS := snap.Nodes[ordinal]
	return inMS || snap.Backends[ordinal] != nil, nil
}

// Advance uses the same journal and rules as a manual decommission, independent
// of the cluster-wide manual switch. Unlike that, it waits until every FE has
// forgotten the backend. Before the statement is sent, anything unexpected ends
// the step. Afterwards only the backend that leaves matters.
func (dcgs *DisaggregatedComputeGroupsController) Advance(ctx context.Context, p *scaling.Pool, refusal string) error {
	d := dcgs.live(p)
	a := p.Status.Action
	est := p.STS
	raw := est.Annotations[decommissionActionAnnotation]
	cancel := func(why string) error {
		if raw != "" {
			if err := d.finishDecommissionAction(ctx, est, a.From); err != nil {
				return err
			}
		}
		p.Cancel(why)
		return nil
	}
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
	}
	sent := raw != "" && task.Targets[0].Phase != decommissionPrepared
	switch {
	case !sent && refusal != "":
		return cancel(refusal)
	case !sent && a.Stage != "Draining":
		p.Stage("Draining") // The next pass checks whether the step is still wanted.
		return nil
	case sent:
		p.Stage("Decommissioning")
	}
	p.NoteRestart()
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
	if !sent {
		if err := checkMembers(p, snap, true); err != nil {
			return cancel(err.Error())
		}
		if err := p.Guard(ctx); err != nil {
			return err
		}
	}
	if raw == "" {
		t := decommissionTarget{Ordinal: a.Ordinal, Phase: decommissionPrepared}
		if err := bindDecommissionTarget(&t, snap); err != nil {
			return err
		}
		if t.BackendID != a.BackendID || t.CloudUniqueID != a.CloudUniqueID {
			return cancel(fmt.Sprintf("another backend took the place of backend %d", a.Ordinal))
		}
		task.Targets = []decommissionTarget{t}
		return save()
	}

	now := time.Now()
	t := &task.Targets[0]
	node, inMS := snap.Nodes[a.Ordinal]
	be := snap.Backends[a.Ordinal]
	other := inMS && node.CloudUniqueID != t.CloudUniqueID || be != nil && be.BackendID != t.BackendID
	switch {
	case !sent:
	case node.Status == ms.Running && (t.CompletedAt != nil || other):
		return cancel(fmt.Sprintf("backend %d started again after it had left Doris, and has joined anew", a.Ordinal))
	case node.Status == ms.Running && t.Phase == decommissionSubmitted && !submissionSeen(be, snap, a.Ordinal) && !t.unclear(snap, now):
		// Doris has not taken the statement. The next pass checks whether the
		// step is still wanted, and sends it again.
		var refused error
		if t.SubmitError != "" {
			refused = scaling.Blocked("StatementFailed", t.refusal(snap))
		}
		*t = decommissionTarget{Ordinal: a.Ordinal, Phase: decommissionPrepared}
		p.Stage("Draining")
		if err := save(); err != nil {
			return err
		}
		return refused
	case other:
		// MS can remove a node and add it again to change its state.
		t.CloudUniqueID, t.BackendID = "", ""
	}
	if err := task.waitsForPod(est.Name, snap); err != nil {
		return scaling.Wait("WaitingForPods", fmt.Errorf("no backend can take over the work: %w", err))
	}
	if node.Status == ms.Decommissioned && t.CompletedAt != nil && be != nil {
		ready, err := p.Drained(ctx, be, t.CompletedAt.Add(fragmentLimit))
		if err != nil || !ready {
			p.Status.Reason = "WaitingForDrain"
			return err
		}
	}
	p.Status.Reason = "WaitingForMS"
	if t.Phase == decommissionWaitFESync {
		p.Status.Reason = "WaitingForFESync"
	}
	if t.Phase == decommissionDropping {
		p.Status.Reason = "VerifyingRemoval"
	}
	before := t.Phase
	done, err := advanceDecommission(&task, snap, now, db, save)
	if t.Phase != decommissionPrepared {
		p.Stage("Decommissioning")
	}
	if before != t.Phase {
		a.LastProgress = metav1.Now()
	}
	var answer *gomysql.MySQLError
	if err != nil && !condition.Transient(err) && (t.SubmitError != "" || errors.As(err, &answer)) {
		return scaling.Blocked("StatementFailed", err)
	}
	if err != nil || !done {
		return err
	}
	// The next pass recognizes the lower count by the saved stage.
	if err := p.Save(ctx); err != nil {
		return err
	}
	return d.finishDecommissionAction(ctx, est, a.To)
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
