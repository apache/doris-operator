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

package charts_test

import (
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
)

func TestHelmManagementBindings(t *testing.T) {
	const binding = `
  - kind: DorisCluster
    namespace: analytics
    name: warehouse
    authSecretProviderClass: node-login
    operatorSecretProviderClass: warehouse-login`
	const values = "dorisOperator:\n  managementBindings:"
	second := strings.NewReplacer("DorisCluster", "DorisDisaggregatedCluster", "warehouse-login", "compute-login").Replace(binding)
	out := renderTemplate(t, "doris-operator", "templates/deployment.yaml", values+binding+second)
	var deployment appsv1.Deployment
	if err := yaml.UnmarshalStrict(out, &deployment); err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	if len(pod.Volumes) != 3 || len(pod.Containers[0].VolumeMounts) != 3 {
		t.Fatal("expected two CSI mounts and webhook certificate")
	}
	for i, class := range []string{"warehouse-login", "compute-login"} {
		kind := []string{"DorisCluster", "DorisDisaggregatedCluster"}[i]
		v, m := pod.Volumes[i], pod.Containers[0].VolumeMounts[i]
		if v.CSI == nil || v.CSI.Driver != "secrets-store.csi.k8s.io" || !ptr.Deref(v.CSI.ReadOnly, false) ||
			v.CSI.VolumeAttributes["secretProviderClass"] != class || m.Name != v.Name || !m.ReadOnly ||
			m.MountPath != "/var/run/doris-operator/management/"+kind+"/analytics/warehouse/node-login" {
			t.Errorf("invalid binding for %s", kind)
		}
	}
	for _, invalid := range []string{
		binding + binding,
		strings.ReplaceAll(binding, "analytics", ".."),
		strings.ReplaceAll(binding, "warehouse-login", ""),
		strings.ReplaceAll(binding, "DorisCluster", "Pod"),
		strings.ReplaceAll(binding, "node-login", "other/class"),
	} {
		if err := templateCommand(t, "doris-operator", "templates/deployment.yaml", values+invalid).Run(); err == nil {
			t.Fatalf("accepted invalid management binding %s", invalid)
		}
	}
}

func TestHelmManagementClass(t *testing.T) {
	const dcr = "templates/doriscluster.yaml"
	const values = "dorisCluster:\n  authSecretProviderClass: node-login\n"
	out := renderTemplate(t, "doris", dcr, values+"feSpec:\n  initialRootPasswordSecretProviderClass: root-init\n")
	var cluster dorisv1.DorisCluster
	if err := yaml.Unmarshal(out, &cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Spec.AuthSecretProviderClass != "node-login" || cluster.Spec.FeSpec.InitialRootPasswordSecretProviderClass != "root-init" || cluster.Spec.AuthSecret != "" || cluster.Spec.AdminUser != nil {
		t.Fatal("expected independent CSI sources")
	}
	if renderDisaggregated(t, "authSecretProviderClass: node-login").AuthSecretProviderClass != "node-login" {
		t.Fatal("missing disaggregated management class")
	}
	for _, legacy := range []string{"adminUser: {name: root}", "authSecret: {username: cm9vdA==}", "authSecretName: existing"} {
		if err := templateCommand(t, "doris", dcr, values+"  "+legacy).Run(); err == nil {
			t.Fatalf("accepted %s alongside CSI", legacy)
		}
	}
	if err := templateCommand(t, "doris-disaggregated", "templates/dorisdisaggregatedcluster.yaml", "adminUser: {name: root}\nauthSecretProviderClass: node-login").Run(); err == nil {
		t.Fatal("accepted adminUser alongside CSI")
	}
}
