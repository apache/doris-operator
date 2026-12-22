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

// Build a previous-version schema without checking in another CRD bundle.
func legacyClusterSchema(t *testing.T, source string) []byte {
	t.Helper()
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	var crd ext.CustomResourceDefinition
	if err = yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	fields := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	for role, spec := range fields {
		if role == "computeGroups" {
			spec = *spec.Items.Schema
		}
		delete(spec.Properties, "enableDefaultAffinity")
	}
	if crd.Name == dorisClusterResource {
		fields["beSpec"].Properties["enableFeAffinity"] = ext.JSONSchemaProps{Type: "boolean"}
		fields["brokerSpec"].Properties["kickOffAffinityBe"] = ext.JSONSchemaProps{Type: "boolean"}
	}
	data, err := json.Marshal(crd)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAffinityMigrationBeforeCRDUpgrade(t *testing.T) {
	run := setupInstaller(t)
	dir := t.TempDir()
	legacy := filepath.Join(dir, "old-crd.json")
	if err := os.WriteFile(legacy, legacyClusterSchema(t, "crd/bases/doris.selectdb.com_dorisclusters.yaml"), 0600); err != nil {
		t.Fatal(err)
	}
	installLegacy := func() { run("kubectl", "apply", "--server-side", "-f", legacy) }
	installLegacy()
	waitForCRDs(t, dorisClusterResource)
	// The old schema allows a CR without a spec. It must not block the
	// upgrade or prevent the scanner from finding other affected clusters.
	empty := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(empty, []byte("apiVersion: doris.selectdb.com/v1\nkind: DorisCluster\nmetadata: {name: empty}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("kubectl", "create", "-f", empty)
	run("python3", "tools/affinity-migrate.py")
	run("kubectl", "create", "namespace", "east")
	sample := filepath.Join(dir, "sample.yaml")
	if err := os.WriteFile(sample, []byte(`apiVersion: doris.selectdb.com/v1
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

// A CRD installed by Helm has a different field manager than a kubectl
// install. A conflict on one CRD must not leave others partially upgraded.
func TestHelmOwnedCRDUpgrade(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required")
	}
	run := setupInstaller(t)
	chart := filepath.Join(t.TempDir(), "operator")
	if err := os.CopyFS(chart, os.DirFS("../helm-charts/doris-operator")); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(chart, "Chart.yaml")
	data, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, []byte(strings.ReplaceAll(string(data), "{operatorVersion}", "0.0.0-ci")), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"doris.apache.com_dorisclusters.yaml", "disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml"} {
		file := filepath.Join(chart, "crds", name)
		if err := os.WriteFile(file, legacyClusterSchema(t, file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Leave a third definition absent to prove that the failed dry run
	// cannot accidentally install part of the bundle.
	if err := os.Remove(filepath.Join(chart, "crds", "autoscaling.doris.apache.org_dorisscaletargets.yaml")); err != nil {
		t.Fatal(err)
	}
	run("helm", "install", "operator", chart, "--kubeconfig", os.Getenv("KUBECONFIG"), "--namespace", "default")
	cmd := exec.Command("make", "-o", "manifests", "install")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), `conflict with "helm"`) || !strings.Contains(string(out), ".spec.versions") {
		t.Fatalf("expected Helm ownership conflict, got %v %s", err, out)
	}
	if out := run("kubectl", "get", "crd", scaleResource, "--ignore-not-found", "-o", "name"); strings.TrimSpace(out) != "" {
		t.Fatalf("partial CRD update: %s", out)
	}

	// Helm can own spec.versions via Update or Apply. Model an administrator
	// taking over only the two known schemas after reviewing the dry runs.
	schemas := []string{
		"config/crd/bases/doris.selectdb.com_dorisclusters.yaml",
		"config/crd/bases/disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml",
	}
	for _, file := range schemas {
		run("kubectl", "apply", "--server-side", "--force-conflicts", "--dry-run=server", "-f", file)
		if got := run("kubectl", "get", "-f", file, "-o", "jsonpath={.metadata.generation}"); got != "1" {
			t.Fatalf("preflight changed %s: generation %s", file, got)
		}
	}
	run("python3", "tools/affinity-migrate.py")
	for _, file := range schemas {
		run("kubectl", "apply", "--server-side", "--force-conflicts", "-f", file)
	}
	run("make", "-o", "manifests", "install")
	waitForCRDs(t, scaleResource)
	for _, name := range []string{dorisClusterResource, disaggregatedClusterResource} {
		if got := run("kubectl", "get", "crd", name, "-o", "jsonpath={.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.feSpec.properties.enableDefaultAffinity.default}"); got != "true" {
			t.Fatalf("missing affinity default on %s", name)
		}
	}
}
