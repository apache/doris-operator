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
	"reflect"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestHelmPodExtensions(t *testing.T) {
	const common = `
  extraVolumes:
  - {name: ca, secret: {secretName: minio-ca}}
  - {name: trust, emptyDir: {}}
  initContainers:
  - name: import-ca
    image: jdk:17
    command: ["/bin/sh", "-ec", "prepare"]
    volumeMounts:
    - {name: ca, mountPath: /certs, readOnly: true}
    - {name: trust, mountPath: /work}
  extraVolumeMounts:
  - {name: trust, mountPath: /opt/trust, readOnly: true}
  env:
  - {name: JAVA_TOOL_OPTIONS, value: "-Djavax.net.ssl.trustStore=/opt/trust/cacerts"}
`
	var want dorisv1.PodExtensions
	if err := yaml.Unmarshal([]byte(common), &want); err != nil || want.Empty() {
		t.Fatalf("read test extensions: %v", err)
	}
	dcr := renderTemplate(t, "doris", "templates/doriscluster.yaml", "dorisCluster: {enabledCn: true, enabledBroker: true}\nfeSpec:"+common+"beSpec:"+common+"cnSpec:"+common+"brokerSpec:"+common)
	var cluster dorisv1.DorisCluster
	if err := yaml.Unmarshal(dcr, &cluster); err != nil {
		t.Fatal(err)
	}
	spec := cluster.Spec
	for _, base := range []*dorisv1.BaseSpec{&spec.FeSpec.BaseSpec, &spec.BeSpec.BaseSpec, &spec.CnSpec.BaseSpec, &spec.BrokerSpec.BaseSpec} {
		if !reflect.DeepEqual(base.PodExtensions, want) || len(base.EnvVars) != 1 {
			t.Errorf("unexpected DorisCluster component: %+v", base.PodExtensions)
		}
	}
	ddc := renderDisaggregated(t, "feSpec:"+common+"msSpec:"+common+"computeSpec:"+common+`
computeGroupNames: [custom, inherited, clear]
computeGroupOverrides:
  custom:
    initContainers: [{name: custom, image: job:1}]
    extraVolumes: [{name: scratch, emptyDir: {}}]
    extraVolumeMounts: [{name: scratch, mountPath: /work}]
  clear:
    initContainers: []
    extraVolumes: []
    extraVolumeMounts: []
`)
	for _, got := range []dorisv1.PodExtensions{ddc.FeSpec.PodExtensions, ddc.MetaService.PodExtensions, ddc.ComputeGroups[1].PodExtensions} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("unexpected inherited extensions: %+v", got)
		}
	}
	if len(ddc.FeSpec.EnvVars) != 1 || len(ddc.MetaService.EnvVars) != 1 || len(ddc.ComputeGroups[1].EnvVars) != 1 {
		t.Fatal("missing JVM options")
	}
	g := ddc.ComputeGroups[0]
	if len(g.InitContainers) != 1 || g.InitContainers[0].Name != "custom" || len(g.ExtraVolumes) != 1 || g.ExtraVolumes[0].Name != "scratch" || len(g.ExtraVolumeMounts) != 1 || g.ExtraVolumeMounts[0].Name != "scratch" {
		t.Fatal("group overrides must replace the lists")
	}
	if !ddc.ComputeGroups[2].PodExtensions.Empty() {
		t.Fatal("empty overrides must clear the inherited lists")
	}
}

func TestHelmSharedClaim(t *testing.T) {
	rendered := renderTemplate(t, "doris", "templates/doriscluster.yaml", `
dorisCluster:
  sharedPersistentVolumeClaims:
    - persistentVolumeClaimName: catalog
      mountPath: "${DORIS_HOME}/jdbc_drivers"
      supportComponents: [fe, be]
      readOnly: true
`)
	var cluster dorisv1.DorisCluster
	if err := yaml.Unmarshal(rendered, &cluster); err != nil {
		t.Fatal(err)
	}
	got := cluster.Spec.SharedPersistentVolumeClaims
	if len(got) != 1 || !got[0].ReadOnly || got[0].PersistentVolumeClaimName != "catalog" || got[0].MountPath != "${DORIS_HOME}/jdbc_drivers" || len(got[0].SupportComponents) != 2 {
		t.Fatalf("missing shared claim: %+v", got)
	}
}
