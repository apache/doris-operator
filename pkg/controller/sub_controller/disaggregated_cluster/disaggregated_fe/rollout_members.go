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

package disaggregated_fe

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// The ordinal determines voting eligibility, never leadership. Keep the
// members in ordinal order regardless of the order of either API response.
type feMember struct {
	pod     *corev1.Pod
	row     *mysql.Frontend
	journal int64
}

type feGroup struct {
	members []feMember
	master  *feMember
}

func feHostMatches(host string, pod *corev1.Pod, service string) bool {
	if host == "" {
		return false
	}
	if host == pod.Status.PodIP || host == pod.Name {
		return true
	}
	// Accept custom cluster domains but not a different Service or namespace.
	base := pod.Name + "." + service + "." + pod.Namespace
	return host == base || host == base+".svc" || strings.HasPrefix(host, base+".svc.")
}

func feStart(row *mysql.Frontend) string {
	start := strings.TrimSpace(ptr.Deref(row.LastStartTime, ""))
	if strings.EqualFold(start, "NULL") || start == "\\N" {
		return ""
	}
	return start
}

// Require a complete, unambiguous view from the current master. A stale
// observer outside the set cannot vote, but an extra voter changes quorum.
func frontendGroup(pods []*corev1.Pod, rows []*mysql.Frontend, service string, voters int32) (*feGroup, error) {
	if voters < 1 || int(voters) > len(pods) || voters == 2 {
		return nil, fmt.Errorf("cannot safely restart a voter with electionNumber=%d and %d FE Pods", voters, len(pods))
	}
	g := &feGroup{members: make([]feMember, len(pods))}
	for i, pod := range pods {
		g.members[i].pod = pod
	}
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("empty SHOW FRONTENDS row")
		}
		idx := -1
		for i, pod := range pods {
			if feHostMatches(row.Host, pod, service) {
				if idx >= 0 {
					return nil, fmt.Errorf("ambiguous FE address for %s", pod.Name)
				}
				idx = i
			}
		}
		if idx < 0 {
			if row.Role == mysql.FE_OBSERVE_ROLE && !row.IsMaster {
				continue
			}
			return nil, fmt.Errorf("unmapped voting member or master in SHOW FRONTENDS")
		}
		m := &g.members[idx]
		expectedRole := mysql.FE_FOLLOWER_ROLE
		if idx >= int(voters) {
			expectedRole = mysql.FE_OBSERVE_ROLE
		}
		if m.row != nil || row.Role != expectedRole || row.EditLogPort != editLogPort(m.pod) {
			return nil, fmt.Errorf("duplicate or unexpected membership for %s", m.pod.Name)
		}
		if !row.Alive || !row.Join || feStart(row) == "" {
			return nil, fmt.Errorf("waiting for %s to be alive and joined with a start time", m.pod.Name)
		}
		id, err := strconv.ParseInt(row.ReplayedJournalId, 10, 64)
		if err != nil || id < 0 {
			return nil, fmt.Errorf("invalid replayed journal ID for %s", m.pod.Name)
		}
		m.row, m.journal = row, id
		if row.IsMaster {
			if g.master != nil || row.Role != mysql.FE_FOLLOWER_ROLE || row.CurrentConnected != "Yes" || row.ClusterId == "" {
				return nil, fmt.Errorf("cannot confirm a unique, connected voting master")
			}
			g.master = m
		}
	}
	for _, m := range g.members {
		if m.row == nil {
			return nil, fmt.Errorf("waiting for %s in SHOW FRONTENDS", m.pod.Name)
		}
	}
	if g.master == nil {
		return nil, fmt.Errorf("waiting for FE master election")
	}
	return g, nil
}

func editLogPort(pod *corev1.Pod) int {
	for _, c := range pod.Spec.Containers {
		if c.Name == resource.DISAGGREGATED_FE_MAIN_CONTAINER_NAME {
			for _, p := range c.Ports {
				if p.Name == resource.GetPortKey(resource.EDIT_LOG_PORT) {
					return int(p.ContainerPort)
				}
			}
		}
	}
	return int(resource.GetDefaultPort(resource.EDIT_LOG_PORT))
}

// Observers occupy the high ordinals. Among outdated voters, defer the
// current master even when all the lower ordinals still need an update.
func (g *feGroup) next(revision string) *feMember {
	var master *feMember
	for i := len(g.members) - 1; i >= 0; i-- {
		m := &g.members[i]
		if m.pod.Labels[appsv1.ControllerRevisionHashLabelKey] == revision {
			continue
		}
		if !m.row.IsMaster {
			return m
		}
		master = m
	}
	return master
}

// Use a fixed point from the master. Its current journal keeps advancing
// even while healthy followers report progress via periodic heartbeats.
func (g *feGroup) votersCaughtUp(position int64) error {
	for _, m := range g.members {
		if m.row.Role == mysql.FE_FOLLOWER_ROLE && m.journal < position {
			return fmt.Errorf("waiting for voter %s to replay journal %d", m.pod.Name, position)
		}
	}
	return nil
}
