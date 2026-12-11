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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// startAPIServer starts a test API server with the Doris CRDs of this
// repository. edit can change a CRD before the server installs it.
func startAPIServer(t *testing.T, edit func(file string, crd map[string]interface{})) client.Client {
	t.Helper()
	dir := t.TempDir()
	for _, file := range []string{"doris.selectdb.com_dorisclusters.yaml", "disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml"} {
		raw, err := os.Open(filepath.Join("..", "..", "..", "..", "config", "crd", "bases", file))
		if err != nil {
			t.Fatal(err)
		}
		crd := map[string]interface{}{}
		err = yaml.NewYAMLOrJSONDecoder(raw, 4096).Decode(&crd)
		raw.Close()
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(file, crd)
		}
		data, err := json.Marshal(crd)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strings.TrimSuffix(file, ".yaml")+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{dir}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme, err := preflightScheme()
	if err != nil {
		t.Fatal(err)
	}
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func createNamespace(t *testing.T, api client.Client, name string, labels map[string]string) {
	t.Helper()
	if err := api.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
		t.Fatal(err)
	}
}

// A new Operator can run with the CRDs of an earlier release, because Helm
// does not upgrade CRDs. The dry-run then rejects the fields that the
// installed CRD does not declare instead of dropping them.
func TestDryRunRejectsFieldsThatTheInstalledCRDDoesNotDeclare(t *testing.T) {
	api := startAPIServer(t, func(file string, crd map[string]interface{}) {
		if file != "doris.selectdb.com_dorisclusters.yaml" {
			return
		}
		versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
		for _, version := range versions {
			unstructured.RemoveNestedField(version.(map[string]interface{}),
				"schema", "openAPIV3Schema", "properties", "spec", "properties", "beSpec", "properties", "systemInitMode")
		}
		if err := unstructured.SetNestedSlice(crd, versions, "spec", "versions"); err != nil {
			t.Fatal(err)
		}
	})
	createNamespace(t, api, "test", nil)
	ctx := context.Background()
	const cluster = `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe, replicas: 1}
  beSpec: {image: example/be, replicas: 1, systemInitMode: NodePrepared}
`
	for _, existing := range []bool{false, true} {
		if existing {
			old, err := decodeManifest(strings.NewReader(strings.Replace(cluster, ", systemInitMode: NodePrepared", "", 1)))
			if err != nil {
				t.Fatal(err)
			}
			if err := api.Create(ctx, old.object); err != nil {
				t.Fatal(err)
			}
		}
		m, err := decodeManifest(strings.NewReader(cluster))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = dryRunCluster(ctx, api, m.object)
		var results report
		if err != nil {
			results.manifestRejected(m.object.GetKind(), err)
		}
		want := "the installed DorisCluster CRD does not declare spec.beSpec.systemInitMode; correct the field names, or upgrade the Doris CRDs to the Operator's release first (Helm does not upgrade CRDs)"
		if len(results) != 1 || results[0].Status != blocked || results[0].Message != want {
			t.Fatalf("existing=%v: %+v (%v)", existing, results, err)
		}
	}
	// Without strict validation the API server accepts the manifest and
	// drops the field.
	m, err := decodeManifest(strings.NewReader(strings.Replace(cluster, "name: demo", "name: other", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Create(ctx, m.object, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedString(m.object.Object, "spec", "beSpec", "systemInitMode"); found {
		t.Fatal("the test CRD declares systemInitMode")
	}
}
