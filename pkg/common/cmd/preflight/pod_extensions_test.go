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

package preflight

import (
	"context"
	"strings"
	"testing"
)

func TestPreflightPodExtensions(t *testing.T) {
	const common = `
    securityContext: {runAsUser: 10001, runAsGroup: 10001}
    extraVolumes:
    - name: ca
      secret: {secretName: minio-ca}
    - name: trust
      emptyDir: {}
    initContainers:
    - name: import-ca
      image: jdk:17
      volumeMounts:
      - {name: ca, mountPath: /certs, readOnly: true}
      - {name: trust, mountPath: /work}
    extraVolumeMounts:
    - {name: trust, mountPath: /opt/trust, readOnly: true}`
	for _, tc := range []struct {
		name, manifest string
		count          int
	}{
		{"integrated", `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: test, namespace: doris}
spec:
  feSpec:
    initialRootPasswordSecretProviderClass: root-init
    image: doris:fe` + common + `
  beSpec:
    image: doris:be
    enableWorkloadGroup: true` + common + `
  cnSpec:
    image: doris:cn` + common + `
  brokerSpec:
    image: doris:broker` + common, 4},
		{"disaggregated", `apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: test, namespace: doris}
spec:
  metaService:
    image: doris:ms
    fdb: {address: "desc:id@127.0.0.1:4500"}` + common + `
  feSpec:
    image: doris:fe
    systemInitialization: {initImage: legacy:1, command: ["true"]}` + common + `
  computeGroups:
  - uniqueId: compute-1
    image: doris:be` + common, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := decodeManifest(strings.NewReader(tc.manifest))
			if err != nil {
				t.Fatal(err)
			}
			components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
			if err != nil || len(components) != tc.count {
				t.Fatalf("got %d components: %v", len(components), err)
			}
			for _, c := range components {
				if c.renderErr != nil {
					t.Fatalf("%s: %v", c.name, c.renderErr)
				}
				pod := c.admissionPod().Spec
				n := len(pod.InitContainers)
				if n == 0 || pod.InitContainers[n-1].Name != "import-ca" || len(pod.InitContainers[n-1].VolumeMounts) != 2 {
					t.Fatalf("%s: user init must run last with only declared mounts", c.name)
				}
				if c.name == "spec.feSpec" {
					prev := "prepare-initial-root-password"
					if tc.name == "disaggregated" {
						prev = "init"
					}
					if n < 2 || pod.InitContainers[n-2].Name != prev {
						t.Fatalf("expected %s before import-ca", prev)
					}
				}
				if c.name == "spec.beSpec" && !hasHelper(pod) {
					t.Fatal("expected Workload Group helper")
				}
				main := pod.Containers[0]
				last := main.VolumeMounts[len(main.VolumeMounts)-1]
				if last.Name != "trust" || !last.ReadOnly || last.MountPath != "/opt/trust" {
					t.Fatalf("%s: missing shared output", c.name)
				}
				if probe := c.probePod("true"); len(probe.Spec.InitContainers) != 0 || len(probe.Spec.Volumes) != 0 {
					t.Fatalf("%s: preflight must not run custom inits or mount their secrets", c.name)
				}
			}
		})
	}
}

func TestDefaultInitResourcesInAdmissionPod(t *testing.T) {
	const backend = `
    image: doris:be
    securityContext: {runAsUser: 0, runAsGroup: 0}
    systemInitialization: {command: ["true"], requests: {cpu: 25m}}
    defaultSystemInitResources:
      requests: {cpu: 100m}
      limits: {memory: 128Mi}
`
	for _, manifest := range []string{
		`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: doris}
spec:
  feSpec:
    image: doris:fe
    securityContext: {runAsUser: 0, runAsGroup: 0}
  beSpec:` + backend + "  cnSpec:" + backend,
		`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: demo, namespace: doris}
spec:
  metaService:
    image: doris:ms
    securityContext: {runAsUser: 0, runAsGroup: 0}
    fdb: {address: "desc:id@127.0.0.1:4500"}
  feSpec:
    image: doris:fe
    securityContext: {runAsUser: 0, runAsGroup: 0}
  computeGroups:
  - uniqueId: cg1` + backend + `  - uniqueId: prepared` + backend + "    systemInitMode: NodePrepared\n",
	} {
		m, err := decodeManifest(strings.NewReader(manifest))
		if err != nil {
			t.Fatal(err)
		}
		components, _, err := buildComponents(context.Background(), testTemplateClient(t), m.object)
		if err != nil {
			t.Fatal(err)
		}
		checked := 0
		for _, c := range components {
			if c.renderErr != nil {
				t.Fatalf("%s: %v", c.name, c.renderErr)
			}
			if !c.be {
				continue
			}
			checked++
			pod := c.admissionPod().Spec
			init := nodeInit(pod)
			if c.name == "spec.computeGroups[prepared]" {
				if init != nil {
					t.Fatal("budget enabled default-init on a prepared node")
				}
			} else if init == nil || init.Resources.Requests.Cpu().MilliValue() != 100 || init.Resources.Limits.Memory().String() != "128Mi" {
				t.Fatalf("%s: missing budget on default-init: %+v", c.name, init)
			}
			found := false
			for _, i := range pod.InitContainers {
				if i.Name == "init" {
					found = i.Resources.Requests.Cpu().MilliValue() == 25 && len(i.Resources.Limits) == 0
				}
			}
			if !found {
				t.Fatalf("%s: changed custom initializer", c.name)
			}
		}
		if checked != 2 {
			t.Fatalf("expected two backends, got %d", checked)
		}
	}
}
