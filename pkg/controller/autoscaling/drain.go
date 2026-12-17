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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	core "k8s.io/api/core/v1"
)

func Endpoint(be *mysql.Backend) string {
	return net.JoinHostPort(be.Host, strconv.Itoa(be.HeartbeatPort))
}

// Match only addresses of the selected Pod. A prefix match would accept
// another namespace's identically named backend.
func (p *Pool) MatchesHost(pod *core.Pod, host string) bool {
	if pod == nil || host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		if pod.Status.PodIP != host {
			return false
		}
		for _, other := range p.Pods {
			if other.UID != pod.UID && other.Status.PodIP == host {
				return false
			}
		}
		return true
	}
	fqdn := pod.Name + "." + p.STS.Spec.ServiceName + "." + pod.Namespace
	return host == fqdn || host == fqdn+".svc" || host == fqdn+".svc.cluster.local"
}

type BackendStatus struct {
	QueryDisabled *bool  `json:"isQueryDisabled"`
	LoadDisabled  *bool  `json:"isLoadDisabled"`
	Fragments     *int64 `json:"currentFragmentNum"`
}

func ReadStatus(be *mysql.Backend) (BackendStatus, error) {
	var s BackendStatus
	if be == nil || json.Unmarshal([]byte(be.Status), &s) != nil || s.QueryDisabled == nil || s.LoadDisabled == nil || s.Fragments == nil {
		return s, errors.New("missing backend scheduling or fragment status")
	}
	return s, nil
}

func (p *Pool) CheckBackend(i int32, be *mysql.Backend, retiring bool) error {
	if be == nil || !p.MatchesHost(p.Pod(i), be.Host) || be.BackendID == "" || be.HeartbeatPort <= 0 || !be.Alive || be.LastHeartbeat == nil || *be.LastHeartbeat == "" || be.HeartbeatFailureCounter != 0 {
		return fmt.Errorf("backend %d is not healthy or has an ambiguous identity", i)
	}
	if _, err := strconv.ParseUint(be.BackendID, 10, 64); err != nil {
		return errors.New("invalid BackendId")
	}
	status, err := ReadStatus(be)
	if err != nil {
		return err
	}
	if !retiring && (be.SystemDecommissioned || *status.QueryDisabled || *status.LoadDisabled) {
		return fmt.Errorf("backend %d is not serving", i)
	}
	if p.Group == nil && (be.NodeRole != "computation" || be.TabletNum != 0) {
		return fmt.Errorf("CN %d must have NodeRole=computation and TabletNum=0", i)
	}
	if retiring {
		a := p.Status.Action
		if a.BackendID != be.BackendID || a.Endpoint != Endpoint(be) {
			return errors.New("backend identity changed")
		}
	}
	return nil
}

var probeClient = &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func counters(ctx context.Context, host string, port int, path string, idle bool, names ...string) error {
	if net.ParseIP(host) == nil || port < 1 || port > 65535 {
		return errors.New("invalid BE metrics endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, strconv.Itoa(port))+path, nil)
	if err != nil {
		return err
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("BE metrics returned %s", resp.Status)
	}
	return readCounters(io.LimitReader(resp.Body, 16<<20), idle, names...)
}

func readCounters(r io.Reader, idle bool, names ...string) error {
	found := map[string]bool{}
	scan := bufio.NewScanner(r)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) < 2 || fields[0] == "#" {
			continue
		}
		metric, _, _ := strings.Cut(fields[0], "{")
		metric = strings.TrimSuffix(strings.TrimPrefix(metric, "doris_be_"), ":")
		for _, name := range names {
			if metric != name {
				continue
			}
			// BRPC renders "name : value". Prometheus renders "name value".
			value := fields[1]
			if len(fields) == 3 && value == ":" {
				value = fields[2]
			}
			v, err := strconv.ParseFloat(value, 64)
			if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) || idle && v != 0 {
				return fmt.Errorf("waiting for zero %s", name)
			}
			found[name] = true
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if !found[name] {
			return fmt.Errorf("missing BE counter %s", name)
		}
	}
	return nil
}

// BE metrics and bvars are separate in Doris 4.1. A missing signal must
// never be interpreted as an idle writer or an empty WAL.
func CheckDrainSignals(ctx context.Context, pod *core.Pod, be *mysql.Backend) error {
	return checkDrain(ctx, pod, be, false)
}

func checkDrain(ctx context.Context, pod *core.Pod, be *mysql.Backend, idle bool) error {
	s, err := ReadStatus(be)
	if err != nil {
		return err
	}
	if *s.Fragments < 0 || idle && *s.Fragments != 0 {
		return errors.New("waiting for query fragments")
	}
	if err := counters(ctx, pod.Status.PodIP, be.HttpPort, "/metrics", idle, "streaming_load_current_processing", "load_channel_count"); err != nil {
		return err
	}
	// BRPC serves HTML to Go clients unless console mode is explicit.
	for _, key := range []string{"fragment_executing_count", "wal_total_count"} {
		if err := counters(ctx, pod.Status.PodIP, be.BrpcPort, "/vars/"+key+"?console=1", idle, key); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pool) Drained(ctx context.Context, be *mysql.Backend) (bool, error) {
	a := p.Status.Action
	if err := checkDrain(ctx, p.Pod(a.Ordinal), be, true); err != nil {
		a.IdleSince = nil
		a.Heartbeat = ""
		return false, err
	}
	heartbeat := *be.LastHeartbeat
	if a.IdleSince == nil || heartbeat < a.Heartbeat {
		a.IdleSince = p.timestamp()
		a.Heartbeat = heartbeat
		return false, nil
	}
	return heartbeat > a.Heartbeat && p.now.Sub(a.IdleSince.Time) >= 2*Poll, nil
}
