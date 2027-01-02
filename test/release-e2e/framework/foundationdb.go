//go:build release_e2e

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

package framework

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	databaseLabel     = "foundationdb.org/fdb-cluster-name"
	processClassLabel = "foundationdb.org/fdb-process-class"
)

// databaseStatus is what the tests read from "status json" of fdbcli.
type databaseStatus struct {
	Client struct {
		Database struct {
			Available bool `json:"available"`
		} `json:"database_status"`
	} `json:"client"`
	Cluster struct {
		Data struct {
			State struct {
				Name     string `json:"name"`
				Healthy  bool   `json:"healthy"`
				Replicas int    `json:"min_replicas_remaining"`
			} `json:"state"`
		} `json:"data"`
		Tolerance struct {
			Machines int `json:"max_zone_failures_without_losing_availability"`
		} `json:"fault_tolerance"`
	} `json:"cluster"`
}

// recovering says what a database still lacks, and nothing if it has all copies of its data and can lose a machine.
func (s databaseStatus) recovering() string {
	if s.Client.Database.Available && s.Cluster.Data.State.Healthy && s.Cluster.Tolerance.Machines > 0 {
		return ""
	}
	return fmt.Sprintf("available %t, data %s with %d copies, can lose %d machines", s.Client.Database.Available,
		s.Cluster.Data.State.Name, s.Cluster.Data.State.Replicas, s.Cluster.Tolerance.Machines)
}

// WaitFoundationDB waits until each database that the FoundationDB Operator runs has all copies of its data again and can
// lose a machine. Taking the next machine away earlier can stop the database, and Doris with it. On kind, the tests run
// FoundationDB as one process without that Operator, and there is nothing to wait for.
func (f *Framework) WaitFoundationDB(ctx context.Context, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() (map[string]string, error) {
		pods := &corev1.PodList{}
		if err := f.Client.List(ctx, pods, client.HasLabels{databaseLabel}); err != nil {
			return nil, err
		}
		missing, asked := map[string]string{}, map[string]bool{}
		for _, pod := range pods.Items {
			name := pod.Namespace + "/" + pod.Labels[databaseLabel]
			if asked[name] {
				continue
			}
			if !podReady(&pod) {
				missing[name] = "no Pod is ready"
				continue
			}
			asked[name] = true
			delete(missing, name)
			out, err := f.Kubectl(ctx, "-n", pod.Namespace, "exec", pod.Name, "-c", "foundationdb", "--", "fdbcli", "--exec", "status json", "--timeout", "10")
			if err != nil {
				missing[name] = err.Error()
				continue
			}
			var status databaseStatus
			if err := json.Unmarshal([]byte(out), &status); err != nil {
				return nil, fmt.Errorf("status of %s: %w", name, err)
			}
			if lacks := status.recovering(); lacks != "" {
				missing[name] = lacks
			}
		}
		return missing, nil
	}).WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "databases that lack copies of their data")
}
