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
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// Keep the members in ordinal order regardless of the order of either API response.
type feMember struct {
	pod     *corev1.Pod
	row     *mysql.Frontend
	journal int64
}

type feGroup struct {
	members []feMember
	master  *feMember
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
			if sc.FrontendInPod(row.Host, pod, service) {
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
		if m.row != nil || row.EditLogPort != editLogPort(m.pod) {
			return nil, fmt.Errorf("duplicate or unexpected membership for %s", m.pod.Name)
		}
		// Doris can list a running observer as not joined, for as long as it runs.
		joined := row.Join || row.Role == mysql.FE_OBSERVE_ROLE
		if !row.Alive || !joined || feStart(row) == "" {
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
	// The roles are the ones that Doris has registered. How many FEs vote has to
	// match electionNumber, which of them vote does not.
	var voting, observing []string
	for _, m := range g.members {
		if m.row == nil {
			return nil, fmt.Errorf("waiting for %s in SHOW FRONTENDS", m.pod.Name)
		}
		if m.row.Role == mysql.FE_FOLLOWER_ROLE {
			voting = append(voting, m.pod.Name)
		} else {
			observing = append(observing, m.pod.Name)
		}
	}
	if len(voting) != int(voters) {
		vote := fmt.Sprintf("%d FEs vote (%s)", len(voting), strings.Join(voting, ", "))
		if len(voting) == 1 {
			vote = fmt.Sprintf("only %s votes", voting[0])
		}
		switch len(observing) {
		case 0:
		case 1:
			vote += fmt.Sprintf(", and %s does not", observing[0])
		default:
			vote += fmt.Sprintf(", and %s do not", strings.Join(observing, ", "))
		}
		return nil, blockFE("electionNumber = %d, but in Doris %s. electionNumber does not change the role of an FE that has joined. "+
			"Set it to %d, or first change the roles as described in %s", voters, vote, len(voting), roleHelp)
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

// next returns the outdated FE to replace: the observers go first, then the voters,
// and the master last, each group from the highest ordinal down. The roles are the
// ones in Doris, because electionNumber can have changed since the FEs joined.
func (g *feGroup) next(revision string) *feMember {
	var observer, voter, master *feMember
	for i := range g.members {
		switch m := &g.members[i]; {
		case !outdatedFE(m.pod, revision):
		case m.row.IsMaster:
			master = m
		case m.row.Role == mysql.FE_OBSERVE_ROLE:
			observer = m
		default:
			voter = m
		}
	}
	return cmp.Or(observer, voter, master)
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
