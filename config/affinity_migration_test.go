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

package config_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// Exercise the upgrade guard with a served v1 schema that still exposes
// the old fields. Only write to the test API server created by setupInstaller.
func TestAffinityMigrationBeforeCRDUpgrade(t *testing.T) {
	run := setupInstaller(t)
	dir := t.TempDir()
	legacy := filepath.Join(dir, "old-crd.json")
	raw, err := os.ReadFile("crd/bases/doris.selectdb.com_dorisclusters.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd ext.CustomResourceDefinition
	if err = yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	fields := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	for role, key := range map[string]string{"beSpec": "enableFeAffinity", "brokerSpec": "kickOffAffinityBe"} {
		props := fields[role].Properties
		delete(props, "enableDefaultAffinity")
		props[key] = ext.JSONSchemaProps{Type: "boolean"}
	}
	data, err := json.Marshal(crd)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(legacy, data, 0600); err != nil {
		t.Fatal(err)
	}
	installLegacy := func() { run("kubectl", "apply", "--server-side", "-f", legacy) }
	installLegacy()
	run("kubectl", "wait", "--for=condition=Established", "crd/"+dorisClusterResource)
	run("kubectl", "create", "namespace", "east")
	sample := filepath.Join(dir, "sample.yaml")
	if err = os.WriteFile(sample, []byte(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: db, namespace: east}
spec:
  beSpec:
    image: doris:be
    replicas: 2
    enableFeAffinity: true
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 7
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector: {matchLabels: {team: sales}}
  brokerSpec:
    image: doris:broker
    kickOffAffinityBe: false
`), 0600); err != nil {
		t.Fatal(err)
	}
	run("kubectl", "create", "-f", sample)
	spec := func() string {
		return run("kubectl", "get", dorisClusterResource, "db", "-n", "east", "-o", "jsonpath={.spec}")
	}
	original := spec()
	cmd := exec.Command("make", "-o", "manifests", "install")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "east/db") || !strings.Contains(string(out), "kickOffAffinityBe") {
		t.Fatalf("upgrade should stop before applying the schema: %v %s", err, out)
	}
	plans := filepath.Join(dir, "backup")
	run("python3", "tools/affinity-migrate.py", "--plan", plans)
	plan := filepath.Join(plans, "east", "db")
	info, err := os.Stat(filepath.Join(plan, "original.json"))
	if err != nil || info.Mode().Perm() != 0600 || spec() != original {
		t.Fatal("expected private backup and unchanged CR")
	}
	patch := func(file string) {
		run("kubectl", "-n", "east", "patch", dorisClusterResource, "db", "--type=json", "--patch-file", filepath.Join(plan, file))
	}
	patch("migrate.json")
	run("make", "-o", "manifests", "install")
	run("kubectl", "-n", "east", "patch", dorisClusterResource, "db", "--type=merge", "--subresource=status", "-p", `{"status":{"conditions":[{"type":"Reconciled","status":"True","reason":"Reconciled","lastTransitionTime":"2026-12-21T00:00:00Z","message":"test status write"}]}}`)
	converted := spec()
	if strings.Contains(converted, "enableFeAffinity") || strings.Contains(converted, "kickOffAffinityBe") || !strings.Contains(converted, "db-fe") || !strings.Contains(converted, "sales") {
		t.Fatalf("unexpected placement after migration: %s", converted)
	}
	installLegacy()
	patch("rollback.json")
	if spec() != original {
		t.Fatal("rollback changed the original spec")
	}
}
