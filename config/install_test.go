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
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/apihelpers"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	scaleResource                = "dorisscaletargets.autoscaling.doris.apache.org"
	dorisClusterResource         = "dorisclusters.doris.selectdb.com"
	disaggregatedClusterResource = "dorisdisaggregatedclusters.disaggregated.cluster.doris.com"
)

// Run the Makefile and kubectl against an isolated API server.
func setupInstaller(t *testing.T) func(string, ...string) string {
	t.Helper()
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

	return func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
}

// A newly created CRD can have status.conditions: null. kubectl 1.26 wait
// treats that as an error, while the typed client sees an empty condition list.
func waitForCRDs(t *testing.T, names ...string) {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := extclient.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		err := wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			crd, err := client.CustomResourceDefinitions().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			return apihelpers.IsCRDConditionTrue(crd, ext.Established), nil
		})
		if err != nil {
			t.Fatalf("waiting for CRD %s to become Established: %v", name, err)
		}
	}
}

// Loading the CRDs directly through envtest would miss both manifest
// selection and apply errors.
func TestInstallDorisCRDs(t *testing.T) {
	run := setupInstaller(t)
	// Use the checked-in manifests without regenerating files in the source tree.
	run("make", "-o", "manifests", "install")
	waitForCRDs(t, dorisClusterResource, disaggregatedClusterResource, scaleResource)
	target := filepath.Join(t.TempDir(), "target.yaml")
	if err := os.WriteFile(target, []byte(`apiVersion: autoscaling.doris.apache.org/v1alpha1
kind: DorisScaleTarget
metadata:
  name: sample
spec:
  replicas: 4
`), 0600); err != nil {
		t.Fatal(err)
	}
	run("kubectl", "create", "-f", target)
	run("kubectl", "patch", scaleResource, "sample", "--type=merge", "--subresource=status", "-p", `{"status":{"replicas":4,"selector":"pool=bi"}}`)
	run("kubectl", "scale", scaleResource+"/sample", "--replicas=2")
	raw := run("kubectl", "get", "--raw", "/apis/autoscaling.doris.apache.org/v1alpha1/namespaces/default/dorisscaletargets/sample/scale")
	if !strings.Contains(raw, `"spec":{"replicas":2}`) || !strings.Contains(raw, `"status":{"replicas":4,"selector":"pool=bi"}`) {
		t.Fatalf("scale lost observed state: %s", raw)
	}
	run("kubectl", "delete", scaleResource, "sample")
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
	run("kubectl", "get", "crd", dorisClusterResource, disaggregatedClusterResource, "-o", "name")
	run("kubectl", "get", disaggregatedClusterResource, "existing", "-o", "name")
}

func TestDeployManagerBinding(t *testing.T) {
	run := setupInstaller(t)

	// Use envtest's embedded Kustomize without downloading tools or editing
	// the image in the checkout. Both deploy and the upgrade use real kubectl.
	kustomize := filepath.Join(t.TempDir(), "kustomize")
	if err := os.WriteFile(kustomize, []byte(`#!/bin/sh
case "$1" in
  edit) exit 0 ;;
  build) exec kubectl kustomize "$2" ;;
  *) exit 1 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	deploy := []string{"-o", "manifests", "-o", "kustomize", "KUSTOMIZE=" + kustomize, "deploy"}

	const binding = "doris-operator-manager-rolebinding"
	const role = "doris-operator-manager-doris"
	const namespace = "doris-operator-system"
	const account = "doris-operator-controller-manager"
	checkBinding := func() string {
		t.Helper()
		got := run("kubectl", "get", "clusterrolebinding", binding,
			"-o", "jsonpath={.roleRef.kind}/{.roleRef.name}{range .subjects[*]} {.kind}/{.namespace}/{.name}{end}")
		if want := "ClusterRole/" + role + " ServiceAccount/" + namespace + "/" + account; got != want {
			t.Fatalf("manager binding = %q, want %q", got, want)
		}
		return run("kubectl", "get", "clusterrolebinding", binding, "-o", "jsonpath={.metadata.uid}")
	}
	checkPermissions := func() {
		t.Helper()
		as := "--as=system:serviceaccount:" + namespace + ":" + account
		for _, resource := range []string{dorisClusterResource, disaggregatedClusterResource} {
			run("kubectl", "auth", "can-i", "list", resource, "-A", as)
			run("kubectl", "auth", "can-i", "watch", resource, "-A", as)
		}
		run("kubectl", "auth", "can-i", "create", "statefulsets.apps", as)
		checkRestrictedAccess(t, namespace, account)
	}

	run("make", deploy...)
	checkBinding()
	waitForCRDs(t, dorisClusterResource, disaggregatedClusterResource)
	checkPermissions()
	run("kubectl", "get", "clusterrole", role)
	run("kubectl", "get", "serviceaccount", account, "-n", namespace)
	if got := run("kubectl", "get", "deployment", account, "-n", namespace,
		"-o", "jsonpath={.spec.template.spec.serviceAccountName}"); got != account {
		t.Fatalf("controller uses ServiceAccount %q, want %q", got, account)
	}

	// Reproduce the old installation, including a name collision with an
	// unrelated ClusterRole. Upgrading must leave that role untouched.
	run("kubectl", "create", "clusterrole", "manager-role", "--verb=list", "--resource=namespaces")
	run("kubectl", "delete", "clusterrolebinding", binding)
	run("kubectl", "create", "clusterrolebinding", binding, "--clusterrole=manager-role",
		"--serviceaccount="+namespace+":"+account)
	run("kubectl", "label", "clusterrolebinding", binding, "app.kubernetes.io/part-of=doris-operator")
	run("make", deploy...)
	uid := checkBinding()
	checkPermissions()
	run("kubectl", "get", "clusterrole", "manager-role")
	run("make", deploy...)
	if checkBinding() != uid {
		t.Fatal("redeploy replaced a correct manager binding")
	}

	// A customized legacy binding requires an explicit decision about who
	// should receive the manager's permissions.
	run("kubectl", "delete", "clusterrolebinding", binding)
	run("kubectl", "create", "clusterrolebinding", binding, "--clusterrole=manager-role",
		"--serviceaccount="+namespace+":"+account, "--user=other")
	run("kubectl", "label", "clusterrolebinding", binding, "app.kubernetes.io/part-of=doris-operator")
	before := run("kubectl", "get", "clusterrolebinding", binding, "-o", "json")
	cmd := exec.Command("make", deploy...)
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Refusing to replace") {
		t.Fatalf("expected deploy to refuse a customized binding, got %v\n%s", err, out)
	}
	if got := run("kubectl", "get", "clusterrolebinding", binding, "-o", "json"); got != before {
		t.Fatal("deploy changed a customized manager binding")
	}
}

// Older quickstarts installed only DorisCluster, even though operator.yaml
// starts both controllers. Applying the release bundle must repair that
// installation in place and be safe to repeat.
func TestUpgradeSingleCRDInstall(t *testing.T) {
	run := setupInstaller(t)
	run("kubectl", "create", "-f", "config/crd/bases/doris.apache.com_dorisclusters.yaml")
	uid := func() string {
		return run("kubectl", "get", "crd", dorisClusterResource, "-o", "jsonpath={.metadata.uid}")
	}
	before := uid()
	for i := 0; i < 2; i++ {
		run("kubectl", "apply", "--server-side", "-f", "config/crd/bases/crds.yaml")
		waitForCRDs(t, dorisClusterResource, disaggregatedClusterResource)
		if uid() != before {
			t.Fatal("applying the CRD bundle replaced the existing DorisCluster definition")
		}
		run("kubectl", "get", disaggregatedClusterResource, "--all-namespaces")
	}
}

// The installer creates the bindings. The running Operator must have no
// authority to change them, even when it manages every namespace.
func checkRestrictedAccess(t *testing.T, namespace, account string) {
	t.Helper()
	as := "--as=system:serviceaccount:" + namespace + ":" + account
	for _, permission := range []struct{ verb, resource string }{
		{"create", "clusterrolebindings.rbac.authorization.k8s.io"},
		{"delete", "clusterrolebindings.rbac.authorization.k8s.io"},
		{"update", "rolebindings.rbac.authorization.k8s.io"},
		{"update", "validatingwebhookconfigurations.admissionregistration.k8s.io"},
		{"update", "mutatingwebhookconfigurations.admissionregistration.k8s.io"},
		{"create", "serviceaccounts"},
		{"update", "secrets"},
	} {
		cmd := exec.Command("kubectl", "auth", "can-i", permission.verb, permission.resource, "-n", namespace, as)
		// kubectl also exits nonzero for transport and discovery errors.
		out, err := cmd.Output()
		if err == nil || strings.TrimSpace(string(out)) != "no" {
			t.Fatalf("expected denial of %s %s for %s, got %q (%v)", permission.verb, permission.resource, account, out, err)
		}
	}
}

func TestStandaloneOperatorAccess(t *testing.T) {
	for _, manifest := range []string{"operator.yaml", "disaggregated-operator.yaml", "operator-sign-ns.yaml"} {
		t.Run(manifest, func(t *testing.T) {
			run := setupInstaller(t)
			run("kubectl", "apply", "--server-side", "-f", "config/crd/bases/crds.yaml")
			run("kubectl", "apply", "-f", "config/operator/"+manifest)
			const namespace = "doris"
			account := run("kubectl", "get", "deployment", "doris-operator", "-n", namespace,
				"-o", "jsonpath={.spec.template.spec.serviceAccountName}")
			as := "--as=system:serviceaccount:" + namespace + ":" + account
			run("kubectl", "auth", "can-i", "create", "statefulsets.apps", "-n", namespace, as)
			run("kubectl", "auth", "can-i", "get", "secrets", "-n", namespace, as)
			run("kubectl", "auth", "can-i", "update", "leases.coordination.k8s.io", "-n", namespace, as)
			// The operator sets blockOwnerDeletion on objects owned by either kind of cluster. Where
			// OwnerReferencesPermissionEnforcement is on, as on OpenShift, that needs this permission.
			for _, owner := range []string{dorisClusterResource, disaggregatedClusterResource} {
				run("kubectl", "auth", "can-i", "update", owner, "--subresource=finalizers", "-n", namespace, as)
			}
			checkRestrictedAccess(t, namespace, account)

			volumes := run("kubectl", "get", "deployment", "doris-operator", "-n", namespace, "-o",
				"jsonpath={.spec.template.spec.volumes[*].secret.secretName}")
			if volumes != "" {
				t.Fatalf("disabled webhook still depends on Secret %s", volumes)
			}
			objects := run("kubectl", "get", "validatingwebhookconfigurations,mutatingwebhookconfigurations,services,secrets",
				"-n", namespace, "-o", "name")
			if strings.TrimSpace(objects) != "" {
				t.Fatalf("unexpected webhook resources in a fresh installation: %s", objects)
			}
		})
	}
}
