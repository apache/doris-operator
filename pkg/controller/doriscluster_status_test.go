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

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestKeepTransitionTimes(t *testing.T) {
	storedTime := metav1.NewTime(time.Date(2026, 11, 4, 16, 16, 59, 0, time.UTC))
	newTime := metav1.NewTime(time.Date(2026, 11, 4, 16, 17, 30, 123, time.UTC))
	condition := func(phase dorisv1.ComponentPhase, at metav1.Time) dorisv1.ComponentCondition {
		return dorisv1.ComponentCondition{Phase: phase, LastTransitionTime: at}
	}
	stored := dorisv1.DorisClusterStatus{
		FEStatus:     &dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Available, storedTime)},
		BEStatus:     &dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Initializing, storedTime)},
		CnStatus:     &dorisv1.CnStatus{ComponentStatus: dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Initializing, storedTime)}},
		BrokerStatus: &dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Initializing, storedTime)},
	}
	status := dorisv1.DorisClusterStatus{
		FEStatus:     &dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Available, newTime)},
		BEStatus:     &dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Available, newTime)},
		CnStatus:     &dorisv1.CnStatus{ComponentStatus: dorisv1.ComponentStatus{ComponentCondition: condition(dorisv1.Initializing, newTime)}},
		BrokerStatus: nil,
	}

	keepTransitionTimes(&status, &stored)

	for _, check := range []struct {
		component string
		got       metav1.Time
		want      metav1.Time
	}{
		{"FE kept its phase", status.FEStatus.ComponentCondition.LastTransitionTime, storedTime},
		{"BE changed its phase", status.BEStatus.ComponentCondition.LastTransitionTime, newTime},
		{"CN kept its phase", status.CnStatus.ComponentCondition.LastTransitionTime, storedTime},
	} {
		if !check.got.Equal(&check.want) {
			t.Errorf("%s: LastTransitionTime=%v, want %v", check.component, check.got, check.want)
		}
	}
}

func TestUpdateDorisClusterStatus(t *testing.T) {
	ctx := context.Background()
	storedTime := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	for _, tc := range []struct {
		name                    string
		fe, be                  dorisv1.ComponentPhase
		changePhase, changeHash bool
	}{
		{name: "unchanged while starting", fe: dorisv1.Available, be: dorisv1.Initializing},
		{name: "unchanged and available", fe: dorisv1.Available, be: dorisv1.Available},
		{name: "FE became available", fe: dorisv1.Initializing, be: dorisv1.Initializing, changePhase: true},
		// Forgetting the new hash would trigger the BE restart again on the next pass.
		{name: "BE configuration changed while FE starts", fe: dorisv1.Initializing, be: dorisv1.Available, changeHash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := availableDorisCluster()
			stored.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
			stored.Status.FEStatus.ComponentCondition = dorisv1.ComponentCondition{Phase: tc.fe, LastTransitionTime: storedTime}
			stored.Status.BEStatus = &dorisv1.ComponentStatus{
				ComponentCondition:     dorisv1.ComponentCondition{Phase: tc.be, LastTransitionTime: storedTime},
				CoreConfigMapHashValue: "old",
				RunningMembers:         []string{"be-0", "be-1"},
			}
			c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(stored).WithObjects(stored).Build()
			r := &DorisClusterReconciler{Client: c}
			key := client.ObjectKeyFromObject(stored)
			if err := c.Get(ctx, key, stored); err != nil {
				t.Fatal(err)
			}
			desired := stored.DeepCopy()
			desired.Status.FEStatus.ComponentCondition.LastTransitionTime = metav1.Now()
			desired.Status.BEStatus.ComponentCondition.LastTransitionTime = metav1.Now()
			desired.Status.BEStatus.RunningMembers = []string{"be-1", "be-0"}
			if tc.changePhase {
				desired.Status.FEStatus.ComponentCondition.Phase = dorisv1.Available
			}
			if tc.changeHash {
				desired.Status.BEStatus.CoreConfigMapHashValue = "new"
			}
			if err := r.updateDorisClusterStatus(ctx, desired); err != nil {
				t.Fatal(err)
			}
			after := &dorisv1.DorisCluster{}
			if err := c.Get(ctx, key, after); err != nil {
				t.Fatal(err)
			}
			if wrote := after.ResourceVersion != stored.ResourceVersion; wrote != (tc.changePhase || tc.changeHash) {
				t.Fatalf("unexpected status write=%v", wrote)
			}
			fe := after.Status.FEStatus.ComponentCondition
			timeChanged := !fe.LastTransitionTime.Equal(&storedTime)
			if fe.Phase != desired.Status.FEStatus.ComponentCondition.Phase || timeChanged != tc.changePhase {
				t.Errorf("unexpected FE condition: %+v", fe)
			}
			if got := after.Status.BEStatus.CoreConfigMapHashValue; got != desired.Status.BEStatus.CoreConfigMapHashValue {
				t.Errorf("BE configuration hash=%s", got)
			}
		})
	}
}

func TestDorisClusterRetryWhileStarting(t *testing.T) {
	blocked := condition.Block(condition.ReasonInvalidConfiguration, errors.New("invalid configuration"))
	waitForFE := condition.Wait(condition.ReasonWaitFEAvailable, errors.New("waiting for FE"))
	for _, tc := range []struct {
		name         string
		fePhase      dorisv1.ComponentPhase
		feErr, beErr error
		backoff      bool
	}{
		{name: "waiting for Pods", fePhase: dorisv1.Available},
		{name: "only blocked BE", fePhase: dorisv1.Available, beErr: blocked, backoff: true},
		{name: "FE starting independently of blocked BE", fePhase: dorisv1.Initializing, beErr: blocked},
		{name: "BE depends on blocked FE", fePhase: dorisv1.Initializing, feErr: blocked, beErr: waitForFE, backoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dcr := availableDorisCluster()
			dcr.Spec.BeSpec = &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(1))}}
			dcr.Status.FEStatus.ComponentCondition.Phase = tc.fePhase
			dcr.Status.BEStatus = &dorisv1.ComponentStatus{ComponentCondition: dorisv1.ComponentCondition{Phase: dorisv1.Initializing}}
			c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithStatusSubresource(dcr).WithObjects(dcr).Build()
			r := &DorisClusterReconciler{Client: c, Recorder: record.NewFakeRecorder(10), Scs: map[string]sc.SubController{
				"fe": scriptedDcrController{"feController", &tc.feErr, new(int), nil},
				"be": scriptedDcrController{"beController", &tc.beErr, new(int), nil},
			}}
			for i := 0; i < 3; i++ {
				result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dcr)})
				want := heldWaitRequeue
				if tc.backoff {
					want = heldBlockRequeueMin << i
				}
				if err != nil || result.RequeueAfter != want {
					t.Fatalf("pass %d: retry=%v err=%v, want %v", i, result.RequeueAfter, err, want)
				}
			}
		})
	}
}
