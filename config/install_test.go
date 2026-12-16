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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Exercise the Makefile against an isolated API server. Loading the CRDs
// directly through envtest would miss both manifest selection and apply errors.
func TestInstallDorisCRDs(t *testing.T) {
	env := &envtest.Environment{UseExistingCluster: ptr.To(false)}
	if _, err := env.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	admin, err := env.AddUser(envtest.User{Name: "installer", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := admin.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("PATH", filepath.Dir(env.ControlPlane.KubectlPath)+string(os.PathListSeparator)+os.Getenv("PATH"))

	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}

	const doris = "dorisclusters.doris.selectdb.com"
	const ddc = "dorisdisaggregatedclusters.disaggregated.cluster.doris.com"
	// Use the checked-in manifests without regenerating files in the source tree.
	run("make", "-o", "manifests", "install")
	run("kubectl", "wait", "--for=condition=Established", "crd/"+doris, "crd/"+ddc)
	instance := filepath.Join(t.TempDir(), "ddc.yaml")
	if err := os.WriteFile(instance, []byte(`apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata:
  name: existing
`), 0600); err != nil {
		t.Fatal(err)
	}
	run("kubectl", "create", "-f", instance)
	run("make", "-o", "manifests", "install")
	if out := run("kubectl", "kustomize", "config/controller"); strings.Contains(out, "kind: CustomResourceDefinition") {
		t.Fatal("removing the controller would also remove the Doris CRDs")
	}

	// A single DDC must prevent deletion of either definition.
	cmd := exec.Command("make", "-o", "manifests", "uninstall")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Refusing to uninstall") {
		t.Fatalf("expected uninstall to refuse removal, got %v\n%s", err, out)
	}
	run("kubectl", "get", "crd", doris, ddc, "-o", "name")
	run("kubectl", "get", ddc, "existing", "-o", "name")
}
