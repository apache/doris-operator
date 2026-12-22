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

package autoscaling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	gomysql "github.com/go-sql-driver/mysql"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func GroupProperties(db *mysql.DB, p *Pool) (string, error) {
	var tags map[string]string
	if err := json.Unmarshal([]byte(p.Last.Tag), &tags); err != nil {
		return "", err
	}
	name := tags["compute_group_name"]
	if name == "" || tags["compute_group_id"] != p.Status.ComputeGroupID {
		return "", errors.New("cannot bind group name to compute group ID")
	}
	var groups []struct {
		Name       string `db:"Name"`
		Properties string `db:"Properties"`
	}
	if err := db.USelect(&groups, "SHOW COMPUTE GROUPS"); err != nil {
		return "", err
	}
	for _, g := range groups {
		if g.Name != name {
			continue
		}
		for _, item := range strings.Split(strings.Trim(g.Properties, "{}"), ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
			if ok && k == "balance_type" {
				p.Status.BalanceType = v
				return name, nil
			}
		}
		var conf []struct {
			Value string `db:"Value"`
		}
		if err := db.USelect(&conf, "ADMIN SHOW FRONTEND CONFIG LIKE 'cloud_warm_up_for_rebalance_type'"); err != nil {
			return "", err
		}
		if len(conf) == 1 {
			p.Status.BalanceType = conf[0].Value
			return name, nil
		}
	}
	return "", errors.New("cannot verify compute group balance policy")
}

// tablesRecheck bounds how often the Explicit list is checked while a
// scale-out is pending.
const tablesRecheck = time.Minute

// CheckWarmupTables checks the Explicit warmup list against FE while the HPA
// recommends more members than the pool has, so that a missing table or
// partition stops the scale-out before a member is added. Only a definite FE
// answer counts. A failed connection leaves the check to the warmup step.
func (p *Pool) CheckWarmupTables(ctx context.Context, db *mysql.DB) {
	p.warmupProblem = ""
	if p.Policy == nil || p.Policy.Warmup == nil || p.Policy.Warmup.Mode != "Explicit" || p.STS == nil || p.STS.Spec.Replicas == nil {
		return
	}
	// The status still has the recommendation of the previous pass. A step
	// can start in the pass in which the HPA raises it, so read the target.
	p.refreshRecommendation(ctx)
	if p.Status.RecommendedReplicas <= *p.STS.Spec.Replicas {
		return
	}
	tables := p.Policy.Warmup.Tables
	hash := Digest(tables)
	if p.engine != nil {
		if problem, ok := p.engine.checkedTables(p.memoKey, hash, p.now); ok {
			p.warmupProblem = problem
			return
		}
	}
	problem, definite := missingWarmupTable(db, tables)
	if !definite {
		return
	}
	if p.engine != nil {
		p.engine.rememberTables(p.memoKey, hash, problem, p.now)
	}
	p.warmupProblem = problem
}

// missingWarmupTable names the first entry of the list that FE does not have.
// definite is false when FE could not answer.
func missingWarmupTable(db *mysql.DB, tables []api.Table) (problem string, definite bool) {
	for i, t := range tables {
		name := t.Database + "." + t.Table
		if t.Partition != "" {
			name += " partition " + t.Partition
		}
		if !identifier.MatchString(t.Database) || !identifier.MatchString(t.Table) || t.Partition != "" && !identifier.MatchString(t.Partition) {
			return fmt.Sprintf("warmup.tables[%d] %s has an invalid identifier", i, name), true
		}
		var found []string
		err := db.Select(&found, fmt.Sprintf("SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = '%s' AND TABLE_NAME = '%s'", t.Database, t.Table))
		if err != nil {
			return answerOrUnknown(i, name, err)
		}
		if len(found) == 0 {
			return fmt.Sprintf("warmup.tables[%d]: FE has no table %s.%s", i, t.Database, t.Table), true
		}
		if t.Partition == "" {
			continue
		}
		rows, err := db.Queryx(fmt.Sprintf("SHOW PARTITIONS FROM `%s`.`%s` WHERE PartitionName = '%s'", t.Database, t.Table, t.Partition))
		if err != nil {
			return answerOrUnknown(i, name, err)
		}
		exists := rows.Next()
		err = rows.Err()
		rows.Close()
		if err != nil {
			return answerOrUnknown(i, name, err)
		}
		if !exists {
			return fmt.Sprintf("warmup.tables[%d]: table %s.%s has no partition %s", i, t.Database, t.Table, t.Partition), true
		}
	}
	return "", true
}

func answerOrUnknown(i int, name string, err error) (string, bool) {
	answer := new(gomysql.MySQLError)
	if errors.As(err, &answer) && !mayHaveReachedMaster(answer.Message) {
		return fmt.Sprintf("warmup.tables[%d] %s: FE answered %s", i, name, answer.Error()), true
	}
	return "", false
}

func warmupSQL(group string, t api.Table) (string, error) {
	if !identifier.MatchString(group) || !identifier.MatchString(t.Database) || !identifier.MatchString(t.Table) || t.Partition != "" && !identifier.MatchString(t.Partition) {
		return "", errors.New("invalid warmup identifier")
	}
	query := fmt.Sprintf("WARM UP COMPUTE GROUP `%s` WITH TABLE `%s`.`%s`", group, t.Database, t.Table)
	if t.Partition != "" {
		query += " PARTITION `" + t.Partition + "`"
	}
	return query, nil
}

// The configured adapter owns baseline, error budget and latency thresholds.
// Exactly one fresh value of one attests to the pool's performance window.
func (p *Pool) performance(ctx context.Context) error {
	one := resource.MustParse("1")
	ratio, ts, err := p.measure(ctx, v2.MetricSpec{External: &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{Name: "doris_compute_group_performance_verified", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"cluster": p.Owner.GetName(), "compute_group_id": p.Status.ComputeGroupID}}},
		Target: v2.MetricTarget{Type: v2.ValueMetricType, Value: &one}}})
	if err == nil && p.Status.Action != nil && !ts.After(p.Status.Action.LastProgress.Time) {
		err = Wait("WaitingForPerformance", errors.New("the latest window started before this stage"))
	}
	if err != nil {
		// The adapter omits the series until a complete window exists. Any
		// other failure, such as a missing permission, needs a change.
		if _, ok := waiting(err); ok || errors.Is(err, errNoSamples) {
			return Wait("WaitingForPerformance", fmt.Errorf("WarmupUnverified: waiting for a fresh successful performance window (%s)", err.Error()))
		}
		return Blocked("WarmupUnverified", fmt.Errorf("cannot read the performance window: %w", err))
	}
	if ratio != 1 {
		return Blocked("WarmupUnverified", fmt.Errorf("the performance window of compute group %s is not successful (value %v)", p.Status.ComputeGroupID, ratio))
	}
	return nil
}

// warmupEnded handles a one-time warmup job that ended without FINISHED or
// that FE no longer lists. The step has already added its members, and the
// Operator never submits the job again. Paused ends the step without the
// remaining warmup; otherwise the pool stays blocked and says so.
func (p *Pool) warmupEnded(what string) error {
	if p.abandonWarmup(what) {
		return nil
	}
	a := p.Status.Action
	return Blocked("WarmupFailed", fmt.Errorf("%s during step %d->%d; the Operator does not submit it again. Set mode to Paused to keep %d replicas without the remaining warmup",
		what, a.From, a.To, a.To))
}

// submitWarmup sends one WARM UP statement and returns the JobId. FE creates
// no job for a statement that it rejects, such as one with an unknown table or
// partition. Any other failure leaves the result unknown, including an error
// from forwarding the statement to the master FE or a timeout: the master may
// have created the job.
func (p *Pool) submitWarmup(db *mysql.DB, query string) (string, error) {
	a := p.Status.Action
	var jobs []struct {
		ID string `db:"JobId"`
	}
	err := db.USelect(&jobs, query)
	answer := new(gomysql.MySQLError)
	switch {
	case errors.As(err, &answer) && !mayHaveReachedMaster(answer.Message):
		return "", Blocked("WarmupFailed", fmt.Errorf("FE rejected %s during step %d->%d: %s. %s",
			query, a.From, a.To, answer.Error(), rejectedWayOut(a.To)))
	case errors.As(err, &answer):
		return "", p.submissionUnknown(fmt.Sprintf("FE answered %q, which does not show whether the master FE created the job", answer.Error()))
	case err != nil:
		return "", p.submissionUnknown(fmt.Sprintf("the submission got no answer from FE: %v", err))
	}
	if len(jobs) != 1 {
		return "", p.submissionUnknown(fmt.Sprintf("the submission returned %d rows instead of one JobId", len(jobs)))
	}
	if id, err := strconv.ParseUint(jobs[0].ID, 10, 64); err != nil || id == 0 {
		return "", p.submissionUnknown("the submission returned an invalid JobId")
	}
	return jobs[0].ID, nil
}

// mayHaveReachedMaster reports an FE error that does not prove that the
// statement failed: forwarding to the master FE, a timeout or a lost
// connection behind FE.
func mayHaveReachedMaster(message string) bool {
	m := strings.ToLower(message)
	for _, word := range []string{"forward", "timeout", "timed out", "connect"} {
		if strings.Contains(m, word) {
			return true
		}
	}
	return false
}

// rejectedWayOut tells how to end a step whose warmup statement FE rejected.
// The step keeps the tables of its policy, so a corrected list applies only
// to the next step.
func rejectedWayOut(replicas int32) string {
	return fmt.Sprintf("The Operator does not send it again. Set mode to Paused to keep %d replicas without the remaining warmup, and correct warmup.tables before the next step", replicas)
}

// rejection repeats FE's answer to the rejected warmup statement from the
// previous status message, or names the statement when that message is gone.
func (p *Pool) rejection(group string) string {
	if strings.HasPrefix(p.lastMessage, "FE rejected ") {
		return p.lastMessage
	}
	a := p.Status.Action
	statement := "the WARM UP statement"
	if w := a.Warmup; w != nil && int(a.TableIndex) < len(w.Tables) {
		if q, err := warmupSQL(group, w.Tables[a.TableIndex]); err == nil {
			statement = q
		}
	}
	return fmt.Sprintf("FE rejected %s during step %d->%d; its answer is in the first ElasticityBlocked Warning event and the Operator log. %s",
		statement, a.From, a.To, rejectedWayOut(a.To))
}

// submissionUnknown blocks a step whose warmup submission has no recorded
// JobId. The Operator never submits it again.
func (p *Pool) submissionUnknown(cause string) error {
	a := p.Status.Action
	return Blocked("SubmissionUnknown", fmt.Errorf("the result of a warmup submission is unknown (%s) during step %d->%d; check the FE audit log for WARM UP COMPUTE GROUP. The Operator does not send it again. Set mode to Paused to keep %d replicas without the remaining warmup",
		cause, a.From, a.To, a.To))
}

// abandonWarmup ends the step at its committed count when the pool is Paused,
// without the remaining tables and without the performance check, which only
// gates further steps.
func (p *Pool) abandonWarmup(what string) bool {
	if mode(p.Policy) != api.Paused {
		return false
	}
	a := p.Status.Action
	if a.Warmup != nil {
		a.TableIndex = int32(len(a.Warmup.Tables))
	}
	a.JobID = ""
	p.Stage("Completed")
	if p.engine != nil && p.engine.recorder != nil {
		p.engine.recorder.Eventf(p.Owner, core.EventTypeNormal, "ElasticityWarmupAbandoned", "%s %s; step %d->%d ends at %d replicas without the remaining warmup because the pool is Paused",
			p.Status.Key, what, a.From, a.To, a.To)
	}
	return true
}

// Match CloudTabletRebalancer.isTransferValid in Doris 4.1.5. FE uses
// integer division before applying the configured percentage and can
// also stop when the absolute gap is small.
func balanced(counts []int64, gap int64, fraction float64) bool {
	if len(counts) == 0 || gap <= 0 || fraction < 0 || fraction > 1 || math.IsNaN(fraction) {
		return false
	}
	low, high, total := counts[0], counts[0], int64(0)
	for _, n := range counts {
		if n < 0 || n > math.MaxInt64-total {
			return false
		}
		low, high, total = min(low, n), max(high, n), total+n
	}
	mean := float64(total / int64(len(counts)))
	return high-low < gap || float64(high) < mean*(1+fraction) && float64(low) > mean*(1-fraction)
}

func groupBalanced(db *mysql.DB, counts []int64) (bool, error) {
	var rows []struct {
		Key   string `db:"Key"`
		Value string `db:"Value"`
	}
	if err := db.USelect(&rows, "ADMIN SHOW FRONTEND CONFIG LIKE 'cloud_rebalance_%threshold'"); err != nil {
		return false, err
	}
	config := map[string]string{}
	for _, r := range rows {
		config[r.Key] = r.Value
	}
	gap, err := strconv.ParseInt(config["cloud_rebalance_number_threshold"], 10, 64)
	if err != nil || gap <= 0 {
		return false, errors.New("invalid cloud_rebalance_number_threshold")
	}
	fraction, err := strconv.ParseFloat(config["cloud_rebalance_percent_threshold"], 64)
	if err != nil || math.IsNaN(fraction) || fraction < 0 || fraction > 1 {
		return false, errors.New("invalid cloud_rebalance_percent_threshold")
	}
	return balanced(counts, gap, fraction), nil
}

func (p *Pool) VerifyGroup(ctx context.Context, db *mysql.DB, group string, counts []int64) error {
	a := p.Status.Action
	if a.Stage == "SubmittingWarmup" {
		if p.abandonWarmup("the result of a warmup submission is unknown (no JobId was recorded)") {
			return nil
		}
		return p.submissionUnknown("no JobId was recorded")
	}
	if a.Stage == "WarmupRejected" {
		if p.abandonWarmup("FE rejected the warmup statement") {
			return nil
		}
		return Blocked("WarmupFailed", errors.New(p.rejection(group)))
	}
	if a.Stage == "Verifying" || a.Stage == "Balancing" {
		p.Stage("Balancing")
		ok, err := groupBalanced(db, counts)
		if err != nil || !ok {
			a.StableSince = nil
			p.Status.Reason = "WaitingForBalance"
			return err
		}
		hash := Digest(counts)
		if a.BalanceHash != hash || a.StableSince == nil {
			a.BalanceHash = hash
			a.StableSince = p.timestamp()
			return nil
		}
		if p.now.Sub(a.StableSince.Time) < 3*time.Minute {
			return nil
		}
		p.Stage("VerifyingService")
	}
	w := a.Warmup
	if a.To > a.From && w != nil && w.Mode == "Explicit" && int(a.TableIndex) < len(w.Tables) {
		if a.JobID == "" {
			query, err := warmupSQL(group, w.Tables[a.TableIndex])
			if err != nil {
				return err
			}
			p.Stage("SubmittingWarmup")
			if err := p.Save(ctx); err != nil {
				return err
			}
			if err := p.Guard(ctx); err != nil {
				return err
			}
			id, err := p.submitWarmup(db, query)
			if reason, ok := BlockReason(err); ok && reason == "WarmupFailed" {
				// FE created no job. The stage records that, so later passes
				// report the rejection and never an unknown submission.
				p.Stage("WarmupRejected")
				if err := p.Save(ctx); err != nil {
					return err
				}
			}
			if err != nil {
				return err
			}
			a.JobID = id
			p.Stage("Warming")
			return p.Save(ctx)
		}
		id, err := strconv.ParseUint(a.JobID, 10, 64)
		if err != nil {
			return err
		}
		var jobs []struct {
			ID     string `db:"JobId"`
			Status string `db:"Status"`
		}
		if err := db.USelect(&jobs, fmt.Sprintf("SHOW WARM UP JOB WHERE ID = %d", id)); err != nil {
			return err
		}
		if len(jobs) != 1 || jobs[0].ID != a.JobID {
			return p.warmupEnded(fmt.Sprintf("warmup job %d is no longer listed by FE", id))
		}
		switch jobs[0].Status {
		case "FINISHED":
			a.TableIndex++
			a.JobID = ""
			p.Stage("VerifyingService")
		case "PENDING", "RUNNING":
			p.Stage("Warming")
		default:
			return p.warmupEnded(fmt.Sprintf("warmup job %d is %s", id, jobs[0].Status))
		}
		return nil
	}
	if w != nil && w.VerifyPerformance {
		if err := p.performance(ctx); err != nil {
			return err
		}
	}
	p.Stage("Completed")
	return nil
}
