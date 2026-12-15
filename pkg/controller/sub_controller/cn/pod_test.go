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
package cn

import (
	"encoding/json"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"k8s.io/utils/ptr"
)

func Test_buildCnPodTemplateSpec(t *testing.T) {
	dcrJsonStr := `{
    "apiVersion": "doris.selectdb.com/v1",
    "kind": "DorisCluster",
    "metadata": {
        "name": "doriscluster-sample",
        "namespace": "default"
    },
    "spec": {
        "cnSpec": {
            "image": "selectdb/doris.be-ubuntu:2.1.6",
            "replicas": 3
        },
        "feSpec": {
            "image": "selectdb/doris.fe-ubuntu:2.1.6",
            "replicas": 3
        }
    }
}`

	dcr := &v1.DorisCluster{}
	if err := json.Unmarshal([]byte(dcrJsonStr), dcr); err != nil {
		t.Errorf("the buildCnPodTemplateSpec unmarshal failed, err=%s", err.Error())
	}

	cn := &Controller{}
	for _, tc := range []struct {
		config map[string]interface{}
		want   int64
	}{
		{nil, 200},
		{map[string]interface{}{resource.GRACE_SHUTDOWN_WAIT_SECONDS: "120", resource.GRACE_SHUTDOWN_POST_DELAY_SECONDS: "45"}, 215},
	} {
		pts, err := cn.buildCnPodTemplateSpec(dcr, tc.config)
		if err != nil {
			t.Fatal(err)
		}
		if got := pts.Spec.TerminationGracePeriodSeconds; got == nil || *got != tc.want {
			t.Errorf("config %v: expected %d seconds, got %d", tc.config, tc.want, ptr.Deref(got, -1))
		}
	}
}
