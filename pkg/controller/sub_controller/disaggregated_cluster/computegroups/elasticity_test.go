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
	"strings"
	"testing"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	ms "github.com/apache/doris-operator/pkg/common/utils/metaservice"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	appv1 "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// A member whose Pod became Ready a moment ago waits while it registers, but
// a member that someone is retiring is never treated as joining.
func TestManualRetirementIsNeverJoining(t *testing.T) {
	sts := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "ddc-cg1", Namespace: "ns"}, Spec: appv1.StatefulSetSpec{Replicas: ptr.To[int32](1), ServiceName: "ddc-cg1"}}
	for _, tc := range []struct {
		status  ms.NodeStatus
		readyAt time.Time
		wait    bool
	}{
		{"", time.Now(), true},
		{ms.Decommissioning, time.Now(), false},
		{ms.Decommissioned, time.Now(), false},
		{"", time.Now().Add(-10 * time.Minute), false},
	} {
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ddc-cg1-0", Namespace: "ns", UID: "u0"},
			Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(tc.readyAt)}}}}
		p := &scaling.Pool{STS: sts, Pods: map[string]*core.Pod{"ddc-cg1-0": pod}, Status: &api.PoolStatus{Key: "cg/cg1"}}
		snap := &decommissionSnapshot{Nodes: map[int32]ms.Node{0: {CloudUniqueID: "be-0", Host: "ddc-cg1-0.ddc-cg1.ns.svc.cluster.local", HeartbeatPort: 9050, Status: tc.status}}}
		err := checkMembers(p, snap, false)
		reason, wait := scaling.WaitReason(err)
		if err == nil || wait != tc.wait || wait && reason != "WaitingForRegistration" || tc.status != "" && !strings.Contains(err.Error(), "retiring it by hand") {
			t.Errorf("status %q, ready %s ago: %v", tc.status, time.Since(tc.readyAt).Round(time.Minute), err)
		}
	}
}

// A DECOMMISSION recorded as submitted but visible neither in MS nor in any
// FE may never have been sent: the step blocks and says how to continue.
// Any FE that shows it decommissioned is evidence of a submission.
func TestUnknownDecommissionSubmissionNeedsEvidence(t *testing.T) {
	target := &mysql.Backend{Host: "ddc-cg1-2.ddc-cg1.ns.svc.cluster.local", HeartbeatPort: 9050}
	seen := *target
	seen.SystemDecommissioned = true
	if submissionSeen(target, &decommissionSnapshot{FEViews: []map[int32]*mysql.Backend{{2: target}}}, 2) {
		t.Fatal("no FE shows the submission")
	}
	if !submissionSeen(&seen, &decommissionSnapshot{}, 2) {
		t.Fatal("the master shows it")
	}
	if !submissionSeen(target, &decommissionSnapshot{FEViews: []map[int32]*mysql.Backend{{2: target}, {2: &seen}}}, 2) {
		t.Fatal("an observer shows it")
	}
	err := unknownSubmission(&api.Action{From: 3, To: 2, Ordinal: 2, Endpoint: "ddc-cg1-2.ddc-cg1.ns.svc.cluster.local:9050"})
	if reason, ok := scaling.BlockReason(err); !ok || reason != "SubmissionUnknown" ||
		!strings.Contains(err.Error(), `ALTER SYSTEM DECOMMISSION BACKEND "ddc-cg1-2.ddc-cg1.ns.svc.cluster.local:9050"`) || !strings.Contains(err.Error(), "does not send it again") {
		t.Fatalf("got %v", err)
	}
}
