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
	"reflect"
	"slices"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/api/doris/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

func disAggregatedInconsistentStatus(ests *dv1.DorisDisaggregatedClusterStatus, ddc *dv1.DorisDisaggregatedCluster) bool {
	return reflect.DeepEqual(ests, &ddc.Status)
}

// Each pass rebuilds the component conditions. Only a phase change
// starts a new transition time.
func keepTransitionTimes(status *v1.DorisClusterStatus, stored *v1.DorisClusterStatus) {
	keepTransitionTime(status.FEStatus, stored.FEStatus)
	keepTransitionTime(status.BEStatus, stored.BEStatus)
	if status.CnStatus != nil && stored.CnStatus != nil {
		keepTransitionTime(&status.CnStatus.ComponentStatus, &stored.CnStatus.ComponentStatus)
	}
	keepTransitionTime(status.BrokerStatus, stored.BrokerStatus)
}

func keepTransitionTime(status *v1.ComponentStatus, stored *v1.ComponentStatus) {
	if status == nil || stored == nil || status.ComponentCondition.Phase != stored.ComponentCondition.Phase {
		return
	}
	status.ComponentCondition.LastTransitionTime = stored.ComponentCondition.LastTransitionTime
}

// Compare the whole status, including the configuration hashes used to
// trigger restarts. Pod list order is incidental. Both inputs are private
// copies for this status update.
func sameDorisClusterStatus(desired, stored *v1.DorisClusterStatus) bool {
	sortMembers := func(c *v1.ComponentStatus) {
		if c == nil {
			return
		}
		slices.Sort(c.CreatingMembers)
		slices.Sort(c.RunningMembers)
		slices.Sort(c.FailedMembers)
	}
	for _, status := range []*v1.DorisClusterStatus{desired, stored} {
		sortMembers(status.FEStatus)
		sortMembers(status.BEStatus)
		if status.CnStatus != nil {
			sortMembers(&status.CnStatus.ComponentStatus)
		}
		sortMembers(status.BrokerStatus)
	}
	return equality.Semantic.DeepEqual(desired, stored)
}
