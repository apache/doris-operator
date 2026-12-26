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
	data, err := json.Marshal(crd)
	if err != nil {
		t.Fatal(err)
	}
	return data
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
	// A cluster of an earlier release that uses the deprecated switches.
	waitForCRDs(t, dorisClusterResource)
	cluster := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(cluster, []byte(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: existing}
spec:
  beSpec: {image: doris:be, enableFeAffinity: true}
  brokerSpec: {image: doris:broker, kickOffAffinityBe: false}
`), 0600); err != nil {
		t.Fatal(err)
	}
	run("kubectl", "apply", "-f", cluster)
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
	// The upgrade keeps both switches and still accepts the old manifest.
	if out := run("kubectl", "apply", "-f", cluster); !strings.Contains(out, "unchanged") {
		t.Fatalf("the upgrade changed the existing cluster: %s", out)
	}
}
