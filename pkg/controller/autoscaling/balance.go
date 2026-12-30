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
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
)

// balanceTime is how long the tablets of a compute group stay balanced before
// its step ends.
const balanceTime = 3 * time.Minute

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

// VerifyBalance ends a committed step of a compute group once Doris has kept its
// tablets balanced for a while. New tables and partitions change the counts all
// the time, so only an imbalance starts the time again.
func (p *Pool) VerifyBalance(db *mysql.DB, counts []int64) error {
	a := p.Status.Action
	p.Stage("Balancing")
	ok, err := groupBalanced(db, counts)
	if err != nil {
		a.StableSince = nil
		return err
	}
	if !ok {
		a.StableSince = nil
		return Wait("WaitingForBalance", fmt.Errorf("the tablets of the compute group are not balanced yet: its backends have %d", counts))
	}
	if a.StableSince == nil {
		a.StableSince = p.timestamp()
	}
	if p.now.Sub(a.StableSince.Time) >= balanceTime {
		p.Stage("Completed")
	}
	return nil
}
