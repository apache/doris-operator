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

package resource

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func managementCluster() *dorisv1.DorisCluster {
	return &dorisv1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "analytics", Name: "warehouse"},
		Spec:       dorisv1.DorisClusterSpec{AuthSecretProviderClass: "node-login"},
	}
}

func writeLoginFile(t *testing.T, dir, key, value string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManagementCSIBindingAndRotation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "DorisCluster/analytics/warehouse/node-login")
	dcr := managementCluster()
	ddc := &dv1.DorisDisaggregatedCluster{ObjectMeta: dcr.ObjectMeta}
	ddc.Spec.AuthSecretProviderClass = dcr.Spec.AuthSecretProviderClass
	ddc.Kind = "DorisCluster"
	check := func(c client.Object, user, password string) {
		t.Helper()
		gotUser, gotPassword, err := readManagementCSI(root, c)
		if gotUser != user || gotPassword != password || (err != nil) != (user == "") {
			t.Fatalf("unexpected credentials or binding error for %T %s/%s: %v", c, c.GetNamespace(), c.GetName(), err)
		}
	}
	check(dcr, "", "")
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	// Model the CSI driver's atomic symlink swap.
	writeLoginFile(t, dir+"/..one", "username", "root\n")
	writeLoginFile(t, dir+"/..one", "password", "old\n")
	link("..one", "..data")
	link("..data/username", "username")
	link("..data/password", "password")
	check(dcr, "root", "old")
	writeLoginFile(t, dir+"/..two", "username", "node_mgr")
	writeLoginFile(t, dir+"/..two", "password", "new-$@:/#")
	link("..two", "..new")
	if err := os.Rename(dir+"/..new", dir+"/..data"); err != nil {
		t.Fatal(err)
	}
	check(dcr, "node_mgr", "new-$@:/#")
	check(ddc, "", "")
	other := filepath.Join(root, "DorisDisaggregatedCluster/analytics/warehouse/node-login")
	writeLoginFile(t, other, "username", "another")
	writeLoginFile(t, other, "password", "another-password")
	check(ddc, "another", "another-password")
	for _, change := range []func(*dorisv1.DorisCluster){
		func(c *dorisv1.DorisCluster) { c.Namespace = "other" },
		func(c *dorisv1.DorisCluster) { c.Name = "other" },
		func(c *dorisv1.DorisCluster) { c.Spec.AuthSecretProviderClass = "other" },
		func(c *dorisv1.DorisCluster) { c.Spec.AuthSecretProviderClass = "../warehouse/node-login" },
		func(c *dorisv1.DorisCluster) { c.Spec.AuthSecret = "legacy" },
		func(c *dorisv1.DorisCluster) { c.Spec.AdminUser = &dorisv1.AdminUser{Name: "legacy"} },
	} {
		c := dcr.DeepCopy()
		change(c)
		check(c, "", "")
	}
	if err := os.Remove(dir + "/..data"); err != nil {
		t.Fatal(err)
	}
	check(dcr, "", "")
	link(other, "..data")
	check(dcr, "", "")
}

// Run the actual check from the Pod template against the same files as the
// Operator. Neither consumer may continue with partial or invalid credentials.
func TestManagementCSIFileContract(t *testing.T) {
	for _, tc := range []struct {
		name, user, password string
		valid                bool
	}{
		{"dedicated", "node_mgr", "hidden-!@#$%^&*()\\", true},
		{"root", "root\n", "hidden\n", true},
		{"missing username", "", "hidden", false},
		{"missing password", "node_mgr", "", false},
		{"empty", "node_mgr", "\n", false},
		{"admin", "AdMin", "hidden", false},
		{"username delimiter", "user:name", "hidden", false},
		{"embedded LF", "node_mgr", "hidden\nvalue", false},
		{"embedded NUL", "node_mgr", "hidden\x00value", false},
		{"CRLF", "node_mgr", "hidden\r\n", false},
		{"whitespace", "node_mgr", "hidden value", false},
		{"hash", "node_mgr", "hidden", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "DorisCluster/analytics/warehouse/node-login")
			if tc.user != "" {
				writeLoginFile(t, dir, "username", tc.user)
			}
			if tc.password != "" {
				writeLoginFile(t, dir, "password", tc.password)
			}
			if tc.name == "hash" {
				writeLoginFile(t, dir, "passwordHash", "hidden-hash")
			}
			user, password, err := readManagementCSI(root, managementCluster())
			if tc.valid {
				if err != nil || user != strings.TrimSuffix(tc.user, "\n") || password != strings.TrimSuffix(tc.password, "\n") {
					t.Fatalf("Operator failed to read credentials: %v", err)
				}
			} else if err == nil || user != "" || password != "" || strings.Contains(err.Error(), "hidden") {
				t.Fatal("Operator accepted or disclosed invalid credentials")
			}
			script := strings.ReplaceAll(managementCheck, basic_auth_path, dir)
			cmd := exec.Command("/bin/bash", "-ec", script, "check", "printf", "%s", "entrypoint arg")
			out, err := cmd.CombinedOutput()
			if tc.valid {
				if err != nil || string(out) != "entrypoint arg" {
					t.Fatalf("entrypoint did not receive the original arguments: %v", err)
				}
			} else if err == nil || strings.Contains(string(out), "hidden") || strings.Contains(string(out), "entrypoint arg") {
				t.Fatal("node accepted or disclosed invalid credentials")
			}
		})
	}
}

func TestManagementCSIMountConflicts(t *testing.T) {
	for _, key := range []string{"volume", "claim", "/etc", "/etc/basic_auth", "/etc/basic_auth/username", "USER", "PASSWD"} {
		st := &appsv1.StatefulSet{}
		p := &st.Spec.Template.Spec
		p.Containers = []corev1.Container{{Name: "fe"}}
		switch key {
		case "volume":
			p.Volumes = []corev1.Volume{{Name: "basic-auth"}}
		case "claim":
			st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "basic-auth"}}}
		case "USER", "PASSWD":
			p.Containers[0].Env = []corev1.EnvVar{{Name: key, Value: "hidden"}}
		default:
			p.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "extra", MountPath: key}}
		}
		err := MountManagementCSI(st, managementCluster())
		if held, ok := condition.From(err); !ok || held.Reason != condition.ReasonInvalidConfiguration || strings.Contains(err.Error(), "hidden") {
			t.Errorf("expected safe rejection of %s", key)
		}
	}
}
