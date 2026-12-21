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

package resource

import (
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestSharedStorageAgainstRenderedTemplate(t *testing.T) {
	for _, tc := range []struct {
		name             string
		role             v1.ComponentType
		mount, pvc, data string
		want             string
	}{
		{"default FE", "fe", "${DORIS_HOME}/doris-meta/", "jars", "", "protected"},
		{"single FE path", "fe", "/meta.v1;a", "jars", "/meta.v1;a", "protected"},
		{"default BE", "be", "$DORIS_HOME/storage", "jars", "", "protected"},
		{"parent", "be", "/data.v1", "jars", "/data.v1/store", "protected"},
		{"child", "be", "/data.SSD/jars", "jars", "/other;/data.SSD,100", "protected"},
		{"cleaned", "be", "/x/../data//", "jars", "/data,medium:ssd", "protected"},
		{"sibling", "be", "/data2", "jars", "/data", ""},
		{"config", "be", "/etc/doris", "jars", "", "protected"},
		{"credential", "be", "/etc/basic_auth", "jars", "", "overlaps volume"},
		{"secret", "fe", "/mysecret", "jars", "", "overlaps volume"},
		{"keytab", "be", "/etc/keytab", "jars", "", "overlaps volume"},
		{"krb5", "be", "/etc/krb5", "jars", "", "overlaps volume"},
		{"managed name", "be", "/drivers", "be-storage", "", "volume name"},
		{"secret name", "fe", "/drivers", "mysecret", "", "volume name"},
		{"CN", "cn", "/drivers", "jars", "/drivers", "protected"},
		{"broker", "broker", "/etc/doris", "jars", "", "protected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc := &v1.DorisCluster{Spec: v1.DorisClusterSpec{
				FeSpec: &v1.FeSpec{}, BeSpec: &v1.BeSpec{}, CnSpec: &v1.CnSpec{}, BrokerSpec: &v1.BrokerSpec{},
				KerberosInfo:                 &v1.KerberosInfo{Krb5ConfigMap: "krb", KeytabSecretName: "keys", KeytabPath: "/elsewhere"},
				AuthSecret:                   "auth",
				SharedPersistentVolumeClaims: []v1.SharedPersistentVolumeClaim{{MountPath: tc.mount, PersistentVolumeClaimName: tc.pvc}},
			}}
			dc.Spec.FeSpec.Secrets = []v1.Secret{{SecretName: "mysecret", MountPath: "/mysecret"}}
			config := map[string]interface{}{}
			if tc.data != "" {
				config["storage_root_path"] = tc.data
				config["meta_dir"] = tc.data
			}
			for _, ro := range []bool{false, true} {
				dc.Spec.SharedPersistentVolumeClaims[0].ReadOnly = ro
				st := NewStatefulSet(dc, config, tc.role)
				st.Spec.Template.Spec.Containers = []core.Container{NewBaseMainContainer(dc, config, tc.role)}
				plan := PlanSharedStorage(dc, tc.role, config)
				err := plan.Validate(&st)
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("readOnly=%v: got %v, want %q", ro, err, tc.want)
				}
			}
		})
	}
}

func TestSharedStorageSelectionAndTemplate(t *testing.T) {
	dc := &v1.DorisCluster{Spec: v1.DorisClusterSpec{BeSpec: &v1.BeSpec{}, SharedPersistentVolumeClaims: []v1.SharedPersistentVolumeClaim{{
		PersistentVolumeClaimName: "data", MountPath: "/drivers", SupportComponents: []v1.ComponentType{"fe"},
	}}}}
	if HasSharedVolume(dc, "be") || HasSharedVolume(dc, "broker") || !HasSharedVolume(dc, "fe") {
		t.Fatal("component selection ignored")
	}
	dc.Spec.SharedPersistentVolumeClaims[0].SupportComponents = nil
	if !HasSharedVolume(dc, "broker") {
		t.Fatal("empty selection should include Broker")
	}
	dc.Spec.BeSpec.PersistentVolumes = []v1.PersistentVolume{{Name: "data"}}
	config := map[string]interface{}{"storage_root_path": "/data.v1/store"}
	plan := PlanSharedStorage(dc, "be", config)
	st := NewStatefulSet(dc, config, "be")
	st.Spec.Template.Spec.Containers = []core.Container{NewBaseMainContainer(dc, config, "be")}
	if err := plan.Validate(&st); err == nil || !strings.Contains(err.Error(), "claim template") {
		t.Fatalf("name collision: %v", err)
	}
	st.Spec.VolumeClaimTemplates[0].Name = "store"
	st.Spec.VolumeClaimTemplates[0].Spec.VolumeMode = ptr.To(core.PersistentVolumeBlock)
	if err := plan.Validate(&st); err == nil || !strings.Contains(err.Error(), "Block") {
		t.Fatalf("block template: %v", err)
	}
	config["storage_root_path"] = "/data.v1/store;/data.SSD,100"
	volumes := ComponentVolumes(&dc.Spec.BeSpec.BaseSpec, config, "be")
	if len(volumes) != 2 || volumes[0].MountPath != "/data.v1/store" || volumes[1].MountPath != "/data.SSD" || volumes[1].Name != "data-data-ssd" {
		t.Fatalf("wrong volumes: %+v", volumes)
	}
}
