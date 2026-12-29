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

package sub_controller

import (
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
)

// Doris reads the certificate paths without the spaces around them.
func TestFindSecretTLSConfigTrimsPaths(t *testing.T) {
	config, err := resource.ParseDorisConfig([]byte("enable_tls = true\ntls_ca_certificate_path = /etc/tls/ca.crt  \n"+
		"tls_certificate_path = /etc/tls/tls.crt\t\ntls_private_key_path = /etc/tls/tls.key \n"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	want := mysql.TLSConfig{CAFileName: "ca.crt", ClientCertFileName: "tls.crt", ClientKeyFileName: "tls.key"}
	check := func(got *mysql.TLSConfig, secret string) {
		t.Helper()
		if got == nil || *got != want || secret != "certificates" {
			t.Errorf("got %+v from Secret %q", got, secret)
		}
	}
	integrated := &v1.DorisCluster{Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{BaseSpec: v1.BaseSpec{Secrets: []v1.Secret{{SecretName: "certificates", MountPath: "/etc/tls"}}}}}}
	check((&SubDefaultController{}).FindSecretTLSConfig(config, integrated))
	disaggregated := &dv1.DorisDisaggregatedCluster{Spec: dv1.DorisDisaggregatedClusterSpec{FeSpec: dv1.FeSpec{CommonSpec: dv1.CommonSpec{Secrets: []dv1.Secret{{SecretName: "certificates", MountPath: "/etc/tls"}}}}}}
	check((&DisaggregatedSubDefaultController{}).FindSecretTLSConfig(config, disaggregated))
}

// The certificates can stay in fe.conf while TLS is off. Doris reads the switch without
// regard to its case.
func TestFindSecretTLSConfigNeedsTheSwitch(t *testing.T) {
	for value, want := range map[string]bool{"": false, "enable_tls = false\n": false, "enable_tls = FALSE \n": false, "enable_tls = true\n": true, "enable_tls = True \n": true} {
		config, err := resource.ParseDorisConfig([]byte(value+"tls_ca_certificate_path = /etc/tls/ca.crt\ntls_certificate_path = /etc/tls/tls.crt\ntls_private_key_path = /etc/tls/tls.key\n"), "", false)
		if err != nil {
			t.Fatal(err)
		}
		integrated, _ := (&SubDefaultController{}).FindSecretTLSConfig(config, &v1.DorisCluster{})
		disaggregated, _ := (&DisaggregatedSubDefaultController{}).FindSecretTLSConfig(config, &dv1.DorisDisaggregatedCluster{})
		if integrated != nil != want || disaggregated != nil != want {
			t.Errorf("%q: got %v and %v, want TLS: %t", value, integrated, disaggregated, want)
		}
	}
}
