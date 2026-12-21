// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
package be

import (
	"encoding/json"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"k8s.io/utils/ptr"
)

func Test_buildBEPodTemplateSpec(t *testing.T) {
	dcrJsonStr := `{
    "apiVersion": "doris.selectdb.com/v1",
        "kind": "DorisCluster",
        "metadata": {
        "annotations": {
            "kubectl.kubernetes.io/last-applied-configuration": "{\"apiVersion\":\"doris.selectdb.com/v1\",\"kind\":\"DorisCluster\",\"metadata\":{\"annotations\":{},\"labels\":{\"app.kubernetes.io/instance\":\"doriscluster-sample\",\"app.kubernetes.io/name\":\"doriscluster\"},\"name\":\"doriscluster-sample\",\"namespace\":\"default\"},\"spec\":{\"beSpec\":{\"image\":\"selectdb/doris.be-ubuntu:2.1.6\",\"replicas\":3},\"feSpec\":{\"image\":\"selectdb/doris.fe-ubuntu:2.1.6\",\"replicas\":3,\"service\":{\"type\":\"NodePort\"}}}}\n"
        },
        "name": "doriscluster-sample",
        "namespace": "default"
    },
    "spec": {
        "beSpec": {
			"baseSpec": {
            	"image": "selectdb/doris.be-ubuntu:2.1.6",
				"replicas": 3
			},
			"enableWorkloadGroup": true
        },
        "feSpec": {
            "image": "selectdb/doris.fe-ubuntu:2.1.6",
                "replicas": 3,
                "service": {
                "type": "NodePort"
            }
        }
    }
}`

	dcr := &v1.DorisCluster{}
	if err := json.Unmarshal([]byte(dcrJsonStr), dcr); err != nil {
		t.Errorf("the buildBEPodTemplateSpec unmarshal failed, err=%s", err.Error())
	}

	be := &Controller{}
	for _, tc := range []struct {
		config map[string]interface{}
		want   int64
	}{
		{nil, 200},
		{map[string]interface{}{resource.GRACE_SHUTDOWN_WAIT_SECONDS: "120", resource.GRACE_SHUTDOWN_POST_DELAY_SECONDS: "45"}, 215},
	} {
		pts, err := be.buildBEPodTemplateSpec(dcr, tc.config)
		if err != nil {
			t.Fatal(err)
		}
		if got := pts.Spec.TerminationGracePeriodSeconds; got == nil || *got != tc.want {
			t.Errorf("config %v: expected %d seconds, got %d", tc.config, tc.want, ptr.Deref(got, -1))
		}
	}
}

func TestBEOnlyAddsHostSpread(t *testing.T) {
	dc := &v1.DorisCluster{Spec: v1.DorisClusterSpec{BeSpec: &v1.BeSpec{}}}
	be := &Controller{}
	for _, enabled := range []*bool{nil, ptr.To(true), ptr.To(false)} {
		dc.Spec.BeSpec.EnableDefaultAffinity = enabled
		pod, err := be.buildBEPodTemplateSpec(dc, nil)
		if err != nil {
			t.Fatal(err)
		}
		a := pod.Spec.Affinity
		if !ptr.Deref(enabled, true) {
			if a != nil {
				t.Fatalf("unexpected BE rules: %+v", a)
			}
			continue
		}
		if a == nil || a.PodAffinity != nil || a.PodAntiAffinity == nil || len(a.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
			t.Fatalf("expected only BE spread: %+v", a)
		}
	}
}
