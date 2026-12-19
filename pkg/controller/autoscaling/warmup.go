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
	v2 "k8s.io/api/autoscaling/v2"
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
	if err != nil || ratio != 1 || p.Status.Action != nil && !ts.After(p.Status.Action.LastProgress.Time) {
		return errors.New("WarmupUnverified: no fresh successful performance window")
	}
	return nil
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
		return errors.New("SubmissionUnknown: verify the warmup submission in FE audit logs")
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
			var jobs []struct {
				ID string `db:"JobId"`
			}
			if err := db.USelect(&jobs, query); err != nil || len(jobs) != 1 {
				return errors.New("SubmissionUnknown: warmup returned no unique JobId")
			}
			if id, err := strconv.ParseUint(jobs[0].ID, 10, 64); err != nil || id == 0 {
				return errors.New("SubmissionUnknown: invalid JobId")
			}
			a.JobID = jobs[0].ID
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
			return errors.New("missing warmup job")
		}
		switch jobs[0].Status {
		case "FINISHED":
			a.TableIndex++
			a.JobID = ""
			p.Stage("VerifyingService")
		case "PENDING", "RUNNING":
			p.Stage("Warming")
		default:
			return fmt.Errorf("warmup job %d in state %s", id, jobs[0].Status)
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
