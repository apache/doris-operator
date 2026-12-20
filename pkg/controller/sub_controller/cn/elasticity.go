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

package cn

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type cnView struct {
	last     *mysql.Backend
	retained string
}

func readView(p *scaling.Pool, backends []*mysql.Backend, retiring bool) (cnView, error) {
	n := *p.STS.Spec.Replicas
	var view cnView
	var retained []string
	seen := map[string]bool{}
	for i := int32(0); i < n; i++ {
		target := retiring && i == n-1
		var member *mysql.Backend
		for _, be := range backends {
			if !p.MatchesHost(p.Pod(i), be.Host) {
				continue
			}
			if member != nil || seen[be.BackendID] {
				return view, errors.New("ambiguous CN membership")
			}
			if err := p.CheckBackend(i, be, target); err != nil {
				return view, err
			}
			member = be
			seen[be.BackendID] = true
		}
		if !target && member == nil {
			err := fmt.Errorf("CN %d (Pod %s-%d) is not registered in FE", i, p.STS.Name, i)
			if p.Joining(i) {
				return view, scaling.Wait("WaitingForRegistration", err)
			}
			return view, err
		}
		if i == n-1 {
			view.last = member
		}
		if i < n-1 {
			retained = append(retained, member.BackendID+":"+scaling.Endpoint(member)+":"+string(p.Pod(i).UID)+":"+p.ContainerID(p.Pod(i)))
		}
	}
	for _, be := range backends {
		if seen[be.BackendID] {
			continue
		}
		if retiring && be.BackendID == p.Status.Action.BackendID {
			a := p.Status.Action
			return view, fmt.Errorf("retiring CN %d (BackendId %s, recorded at %s) now appears at %s, outside its Pod. "+
				"The Operator sends no further SQL for this step. A DBA must check the backend before anything continues", a.Ordinal, be.BackendID, a.Endpoint, scaling.Endpoint(be))
		}
		if !be.Alive || be.SystemDecommissioned || be.BackendID == "" {
			if !be.SystemDecommissioned && be.BackendID != "" && (be.LastHeartbeat == nil || *be.LastHeartbeat == "") {
				// It never sent a heartbeat: still registering, for example
				// the regular BE of a cluster that is being created.
				return view, scaling.Wait("WaitingForRegistration", fmt.Errorf("backend outside this CN pool is still registering: %s", scaling.Describe(be)))
			}
			return view, fmt.Errorf("backend outside this CN pool is not healthy: %s. If it is a leftover of a CN that was removed by hand, a DBA can drop it with ALTER SYSTEM DROPP BACKEND after checking; otherwise repair it. The pool takes no step until then",
				scaling.Describe(be))
		}
		retained = append(retained, be.BackendID+":"+scaling.Endpoint(be))
	}
	sort.Strings(retained)
	view.retained = scaling.Digest(retained)
	if a := p.Status.Action; retiring && view.retained != a.RetainedHash {
		return view, fmt.Errorf("the retained CN or BE members changed during step %d->%d (stage %s): a BackendId, endpoint, Pod UID or container differs from the recorded set. "+
			"The Operator sends no further SQL for this step. A DBA must check SHOW BACKENDS and Pod restarts before anything continues", a.From, a.To, a.Stage)
	}
	return view, nil
}

func (cn *Controller) observe(ctx context.Context, p *scaling.Pool, retiring bool) (*mysql.DB, []cnView, error) {
	dcr := p.Owner.(*v1.DorisCluster)
	if dcr.Spec.FeSpec == nil || dcr.Spec.CnSpec == nil || dcr.Spec.CnSpec.FeAddress != nil && len(dcr.Spec.CnSpec.FeAddress.Endpoints.Address) > 0 {
		return nil, nil, errors.New("expected FE and CN specs")
	}
	live := New(p.Client, cn.K8srecorder)
	config, err := live.GetConfig(ctx, &dcr.Spec.CnSpec.ConfigMapInfo, dcr.Namespace)
	if err != nil {
		return nil, nil, err
	}
	if !resource.IsComputationNode(config) {
		return nil, nil, errors.New("cnSpec requires be_node_role=computation")
	}
	var user, password string
	if dcr.Spec.AuthSecretProviderClass != "" {
		user, password, err = resource.ReadManagementCSI(dcr)
	} else {
		var secret *core.Secret
		secret, err = k8s.GetManagementSecret(ctx, p.Client, dcr.Namespace, dcr.Spec.AuthSecret)
		if err == nil {
			user, password = v1.GetClusterSecret(dcr, secret)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	fe, err := live.getFeConfig(ctx, &dcr.Spec.FeSpec.ConfigMapInfo, dcr.Namespace)
	if err != nil {
		return nil, nil, err
	}
	tls, name := live.FindSecretTLSConfig(fe, dcr)
	var secret *core.Secret
	if tls != nil {
		secret, err = k8s.GetSecret(ctx, p.Client, dcr.Namespace, name)
		if err != nil || secret == nil {
			return nil, nil, errors.New("cannot load FE TLS credentials")
		}
	}
	cfg := mysql.DBConfig{User: user, Password: password, Database: "mysql", Host: v1.GenerateExternalServiceName(dcr, v1.Component_FE) + "." + dcr.Namespace, Port: strconv.Itoa(int(resource.GetPort(fe, resource.QUERY_PORT))), Timeout: 10 * time.Second}
	master, err := mysql.NewDorisMasterSqlDB(cfg, tls, secret)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*mysql.DB, []cnView, error) { master.Close(); return nil, nil, err }
	fes, err := master.ShowFrontends()
	if err != nil {
		return fail(err)
	}
	var views []cnView
	masters := 0
	for _, frontend := range fes {
		if !frontend.Alive {
			return fail(errors.New("waiting for all registered FEs"))
		}
		db := master
		if !frontend.IsMaster {
			cfg.Host = frontend.Host
			cfg.Port = strconv.Itoa(frontend.QueryPort)
			db, err = mysql.NewDorisSqlDB(cfg, tls, secret)
			if err != nil {
				return fail(err)
			}
		} else {
			masters++
		}
		backends, queryErr := db.ShowScaleBackends()
		if db != master {
			db.Close()
		}
		if queryErr != nil {
			return fail(queryErr)
		}
		view, err := readView(p, backends, retiring)
		if err != nil {
			return fail(err)
		}
		if frontend.IsMaster {
			views = append([]cnView{view}, views...)
		} else {
			views = append(views, view)
		}
	}
	if masters != 1 {
		return fail(errors.New("cannot verify FE master"))
	}
	for _, view := range views {
		if views[0].retained != view.retained || !retiring && view.last.BackendID != views[0].last.BackendID {
			return fail(errors.New("FE views disagree about backend identities"))
		}
	}
	return master, views, nil
}

func automaticDrop(db *mysql.DB) error {
	var rows []struct {
		Value string `db:"Value"`
	}
	if err := db.USelect(&rows, "ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission'"); err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].Value != "true" {
		return errors.New("CN retirement requires drop_backend_after_decommission=true")
	}
	return nil
}

func (cn *Controller) Inspect(ctx context.Context, p *scaling.Pool) error {
	db, views, err := cn.observe(ctx, p, false)
	if err != nil {
		return err
	}
	defer db.Close()
	p.Last, p.RetainedHash = views[0].last, views[0].retained
	p.Status.ServingReplicas = *p.STS.Spec.Replicas
	if a := p.Status.Action; a != nil && a.Stage == "Verifying" {
		p.Stage("Completed")
	}
	if p.Policy != nil && p.Policy.ScaleIn.Enabled {
		p.CheckShrink = shrinkCheck(ctx, p, db)
	}
	return nil
}

// Inspect owns the SQL connection. Capture the prerequisite before it
// closes, and report a failure only if a scale-in is actually requested.
func shrinkCheck(ctx context.Context, p *scaling.Pool, db *mysql.DB) func() error {
	configErr := automaticDrop(db)
	return func() error {
		if configErr != nil {
			return configErr
		}
		return scaling.CheckDrainSignals(ctx, p.Pod(*p.STS.Spec.Replicas-1), p.Last)
	}
}

// Both flags must initially be false (CheckBackend). Do not take over an
// existing maintenance disable, or try to undo a partial third-party change.
// Save the stage before sending its statement.
func changeScheduling(ctx context.Context, p *scaling.Pool, db *mysql.DB, disabled bool) error {
	if disabled {
		p.Stage("Disabling")
	} else {
		p.Stage("Restoring")
	}
	if err := p.Save(ctx); err != nil {
		return err
	}
	return sendScheduling(ctx, p, db, disabled)
}

// sendScheduling sends the statement of the saved stage. A failed guard or
// statement, or an Operator restart, can leave the stage saved without the
// change on any FE. The stage then sends the statement again, which is
// idempotent. A failure stays in the status until a later send succeeds.
func sendScheduling(ctx context.Context, p *scaling.Pool, db *mysql.DB, disabled bool) error {
	id, err := strconv.ParseUint(p.Status.Action.BackendID, 10, 64)
	if err != nil {
		return err
	}
	if err := p.Guard(ctx); err != nil {
		return err
	}
	_, err = db.Exec(fmt.Sprintf(`ALTER SYSTEM MODIFY BACKEND "%d" SET ("disable_query"="%t","disable_load"="%t")`, id, disabled, disabled))
	return err
}

func (cn *Controller) Advance(ctx context.Context, p *scaling.Pool, approved bool) error {
	a := p.Status.Action
	db, views, err := cn.observe(ctx, p, true)
	if err != nil {
		a.AbsentSince = nil
		a.IdleSince = nil
		return err
	}
	defer db.Close()
	return advance(ctx, p, db, views, approved)
}

// advance takes the master view first, as observe returns it.
func advance(ctx context.Context, p *scaling.Pool, db *mysql.DB, views []cnView, approved bool) error {
	a := p.Status.Action
	last := views[0].last
	absent, disabled, enabled := true, true, true
	for _, view := range views {
		if view.last == nil {
			disabled, enabled = false, false
			continue
		}
		absent = false
		s, err := scaling.ReadStatus(view.last)
		if err != nil {
			return err
		}
		disabled = disabled && *s.QueryDisabled && *s.LoadDisabled
		enabled = enabled && !*s.QueryDisabled && !*s.LoadDisabled
		if view.last.SystemDecommissioned && a.Stage != "Submitted" && a.Stage != "Decommissioning" {
			return errors.New("unexpected manual CN retirement")
		}
	}
	// Ready Pods can still include the CN that is no longer accepting work.
	p.Status.ServingReplicas = a.To
	if enabled && a.Stage != "Submitted" && a.Stage != "Decommissioning" {
		p.Status.ServingReplicas = a.From
	}
	if !absent {
		a.AbsentSince = nil
	}
	switch a.Stage {
	case "Draining":
		if !approved {
			p.Status.Action = nil
			p.Status.Phase = "Cancelled"
			return nil
		}
		if !enabled {
			return errors.New("CN scheduling flags changed")
		}
		if err := automaticDrop(db); err != nil {
			return err
		}
		return changeScheduling(ctx, p, db, true)
	case "Restoring":
		if enabled {
			p.Status.Action = nil
			p.Status.Phase = "Cancelled"
			return nil
		}
		// No FE shows the restore yet.
		if disabled {
			return sendScheduling(ctx, p, db, false)
		}
		return nil
	case "Disabling", "WaitingForDrain":
		// Decide before waiting for the flags. Otherwise Paused cannot
		// cancel a disable that never takes effect.
		if !approved {
			return changeScheduling(ctx, p, db, false)
		}
		if enabled && a.Stage == "Disabling" {
			// No FE shows the disable yet. Check the prerequisite again.
			if err := automaticDrop(db); err != nil {
				return err
			}
			return sendScheduling(ctx, p, db, true)
		}
		if enabled {
			// Every FE showed the disable before. Do not override the
			// change: Paused restores the flags and cancels.
			return errors.New("CN scheduling flags changed")
		}
		if !disabled {
			return scaling.Wait("WaitingForFESync", errors.New("waiting for disabled CN scheduling on all FEs"))
		}
		p.Stage("WaitingForDrain")
		if err := automaticDrop(db); err != nil {
			return err
		}
		ready, err := p.Drained(ctx, last)
		if err != nil || !ready {
			return err
		}
		p.Stage("Submitted")
		if err := p.Save(ctx); err != nil {
			return err
		}
		if err := p.Guard(ctx); err != nil {
			return err
		}
		if err := db.DecommissionBE([]*mysql.Backend{last}); err != nil {
			return errors.New("SubmissionUnknown: inspect CN retirement on master")
		}
		p.Stage("Decommissioning")
		return p.Save(ctx)
	case "Submitted":
		if last == nil || !last.SystemDecommissioned {
			return errors.New("SubmissionUnknown: no evidence of successful CN retirement")
		}
		p.Stage("Decommissioning")
		return nil
	case "Decommissioning":
		if !absent {
			return nil
		}
		if a.AbsentSince == nil {
			now := metav1.Now()
			a.AbsentSince = &now
			return nil
		}
		if time.Since(a.AbsentSince.Time) < 2*scaling.Poll {
			return nil
		}
		if err := p.Guard(ctx); err != nil {
			return err
		}
		before := p.STS.DeepCopy()
		p.STS.Spec.Replicas = &a.To
		return p.Client.Patch(ctx, p.STS, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	}
	return errors.New("unknown CN retirement phase")
}
