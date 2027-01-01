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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	core "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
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

// Describe summarizes a backend for status messages.
func Describe(be *mysql.Backend) string {
	if be == nil {
		return "not registered"
	}
	heartbeat := "none"
	if be.LastHeartbeat != nil && *be.LastHeartbeat != "" {
		heartbeat = *be.LastHeartbeat
	}
	return fmt.Sprintf("BackendId %s at %s, alive=%t, decommissioned=%t, last heartbeat %s, heartbeat failures %d",
		be.BackendID, Endpoint(be), be.Alive, be.SystemDecommissioned, heartbeat, be.HeartbeatFailureCounter)
}

func (p *Pool) CheckBackend(i int32, be *mysql.Backend, retiring bool) error {
	registering := be == nil || !be.Alive || be.LastHeartbeat == nil || *be.LastHeartbeat == "" || be.HeartbeatFailureCounter != 0
	if registering && !retiring && p.Joining(i) {
		return Wait("WaitingForRegistration", fmt.Errorf("backend %d (Pod %s-%d) is still registering: %s", i, p.STS.Name, i, Describe(be)))
	}
	if registering || !p.MatchesHost(p.Pod(i), be.Host) || be.BackendID == "" || be.HeartbeatPort <= 0 {
		return fmt.Errorf("backend %d is not healthy or has an ambiguous identity: %s", i, Describe(be))
	}
	if _, err := strconv.ParseUint(be.BackendID, 10, 64); err != nil {
		return errors.New("invalid BackendId")
	}
	status, err := ReadStatus(be)
	if err != nil {
		return err
	}
	if !retiring {
		var off []string
		if be.SystemDecommissioned {
			off = append(off, "decommissioned")
		}
		if *status.QueryDisabled {
			off = append(off, "with queries disabled")
		}
		if *status.LoadDisabled {
			off = append(off, "with loads disabled")
		}
		if len(off) > 0 {
			err := fmt.Errorf("backend %d (BackendId %s at %s) is not serving: FE shows it %s", i, be.BackendID, Endpoint(be), strings.Join(off, ", "))
			if be.SystemDecommissioned {
				return fmt.Errorf("%w. If someone is retiring it by hand, the Operator does not take over or widen that retirement; it waits until the member serves again or the manual retirement is finished", err)
			}
			return err
		}
	}
	if p.Group == nil && (be.NodeRole != "computation" || be.TabletNum != 0) {
		return fmt.Errorf("CN %d must have NodeRole=computation and TabletNum=0", i)
	}
	if retiring {
		a := p.Status.Action
		if a.BackendID != be.BackendID || a.Endpoint != Endpoint(be) {
			return fmt.Errorf("backend %d has registered again: it had BackendId %s at %s when step %d->%d began, and now it has BackendId %s at %s",
				i, a.BackendID, a.Endpoint, a.From, a.To, be.BackendID, Endpoint(be))
		}
	}
	return nil
}

var probeClient = &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// loadRequests is the total of Stream Load requests that a backend received.
// The gauges only show work in progress at the moment of a check; the total
// also shows a short load that started and ended between two checks.
const loadRequests = "streaming_load_requests_total"

func counters(ctx context.Context, host string, port int, path string, idle bool, names ...string) (map[string]float64, error) {
	if net.ParseIP(host) == nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid BE metrics endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, strconv.Itoa(port))+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("BE metrics returned %s", resp.Status)
	}
	return readCounters(io.LimitReader(resp.Body, 16<<20), idle, names...)
}

// readCounters returns the named BE metrics. While idle, every gauge must be
// zero; the request total is only read.
func readCounters(r io.Reader, idle bool, names ...string) (map[string]float64, error) {
	found := map[string]float64{}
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
			if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
				return nil, fmt.Errorf("invalid BE counter %s value %q", name, value)
			}
			if idle && v != 0 && name != loadRequests {
				return nil, Wait("WaitingForDrain", fmt.Errorf("waiting for zero %s (now %v)", name, v))
			}
			found[name] = v
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, ok := found[name]; !ok {
			return nil, fmt.Errorf("missing BE counter %s", name)
		}
	}
	return found, nil
}

// BE metrics and bvars are separate in Doris 4.1. A missing signal must
// never be interpreted as an idle writer or an empty WAL.
func CheckDrainSignals(ctx context.Context, pod *core.Pod, be *mysql.Backend) error {
	_, err := checkDrain(ctx, pod, be, false)
	return err
}

// fragmentsLeft is the number of query fragments that are the only work of a
// backend.
type fragmentsLeft int64

func (n fragmentsLeft) Error() string {
	return fmt.Sprintf("waiting for %d query fragments to finish", int64(n))
}

// checkDrain returns the Stream Load request total of an idle backend.
func checkDrain(ctx context.Context, pod *core.Pod, be *mysql.Backend, idle bool) (int64, error) {
	s, err := ReadStatus(be)
	if err != nil {
		return 0, err
	}
	if *s.Fragments < 0 {
		return 0, errors.New("invalid query fragment count")
	}
	values, err := counters(ctx, pod.Status.PodIP, be.HttpPort, "/metrics", idle, "streaming_load_current_processing", "load_channel_count", loadRequests)
	if err != nil {
		return 0, err
	}
	// BRPC serves HTML to Go clients unless console mode is explicit.
	if _, err := counters(ctx, pod.Status.PodIP, be.BrpcPort, "/vars/wal_total_count?console=1", idle, "wal_total_count"); err != nil {
		return 0, err
	}
	fragments, err := counters(ctx, pod.Status.PodIP, be.BrpcPort, "/vars/fragment_executing_count?console=1", false, "fragment_executing_count")
	if err != nil {
		return 0, err
	}
	loads := int64(values[loadRequests])
	if n := max(*s.Fragments, int64(fragments["fragment_executing_count"])); idle && n != 0 {
		return loads, Wait("WaitingForDrain", fragmentsLeft(n))
	}
	return loads, nil
}

// running reports whether the main container of a Pod runs now.
func running(pod *core.Pod, key string) bool {
	return slices.ContainsFunc(pod.Status.ContainerStatuses, func(c core.ContainerStatus) bool {
		return c.Name == mainContainer(key) && c.State.Running != nil
	})
}

// directQuiet is how long a retiring backend must stay idle after work came
// back to it once it had been idle. FE no longer schedules the backend at that
// point, so the work may come from a client that writes to it directly.
const directQuiet = 5 * time.Minute

// Drained reports whether the backend that leaves has no work left. FE sends no
// loads to a node of a compute group that it decommissions, but still sends it
// query fragments that read no tablets, such as those of INSERT INTO ... VALUES.
// They hold up the step only until the given time. The BE waits for the rest when
// it stops.
func (p *Pool) Drained(ctx context.Context, be *mysql.Backend, fragmentsUntil time.Time) (bool, error) {
	a := p.Status.Action
	pod := p.Pod(a.Ordinal)
	if pod == nil || !running(pod, p.Status.Key) {
		return true, nil // It is down, and no new work comes to it.
	}
	loads, err := checkDrain(ctx, pod, be, true)
	var fragments error
	if p.Group != nil && errors.As(err, new(fragmentsLeft)) {
		fragments, err = err, nil
	}
	if err == nil && a.IdleSince != nil && a.LoadRequests != nil && loads != *a.LoadRequests {
		err = Wait("WaitingForDrain", fmt.Errorf("the Stream Load request total changed from %d to %d between two idle checks", *a.LoadRequests, loads))
	}
	if err != nil {
		if _, busy := waiting(err); busy && a.IdleSince != nil {
			// Work after an idle observation is not left over from before
			// the drain.
			a.TrafficAt = p.timestamp()
		}
		a.IdleSince = nil
		a.Heartbeat = ""
		a.LoadRequests = nil
		if a.TrafficAt != nil {
			return false, p.directTraffic(err.Error())
		}
		return false, err
	}
	a.LoadRequests = &loads
	heartbeat := ptr.Deref(be.LastHeartbeat, "")
	if a.IdleSince == nil || heartbeat < a.Heartbeat {
		a.IdleSince = p.timestamp()
		a.Heartbeat = heartbeat
		if a.TrafficAt != nil {
			return false, p.directTraffic("idle again")
		}
		return false, fragments
	}
	quiet := 2 * Poll
	if a.TrafficAt != nil {
		quiet = directQuiet
	}
	if heartbeat > a.Heartbeat && p.now.Sub(a.IdleSince.Time) >= quiet && (fragments == nil || !p.now.Before(fragmentsUntil)) {
		return true, nil
	}
	if a.TrafficAt != nil {
		return false, p.directTraffic("idle again")
	}
	return false, fragments
}

// directTraffic blocks the drain after work came back to the retiring backend.
func (p *Pool) directTraffic(now string) error {
	a := p.Status.Action
	resume := "once it has been idle for " + directQuiet.String()
	if a.IdleSince != nil {
		resume = "at " + a.IdleSince.Add(directQuiet).UTC().Format(time.RFC3339) + " if it stays idle"
	}
	return Blocked("DirectTrafficSuspected", fmt.Errorf("work came back to retiring backend %d (%s) at %s after it had been idle (now: %s). "+
		"FE no longer sends loads to this backend, so a client may be sending them to it directly; stop such clients. The drain continues %s",
		a.Ordinal, a.Endpoint, a.TrafficAt.UTC().Format(time.RFC3339), now, resume))
}
