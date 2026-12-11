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

package runtimeuser

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// A file that the previous process wrote after a storage administrator
// prepared the volume fails the check. The message names the file and its
// owner, and the check passes once the file is prepared too.
func TestPermissionCheckNamesTheInaccessiblePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can use every file")
	}
	if err := exec.Command("find", "--version").Run(); err != nil {
		t.Skip("the check uses GNU find")
	}
	dir := t.TempDir()
	late := filepath.Join(dir, "data", "12345")
	if err := os.MkdirAll(late, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(late, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(late, 0700)
	check := func() (string, error) {
		out, err := exec.Command("bash", "-ec", permissionScript, "permissions", "verify-deep", dir).CombinedOutput()
		return string(out), err
	}
	out, err := check()
	if err == nil {
		t.Fatalf("the check passed with an inaccessible directory: %s", out)
	}
	for _, want := range []string{"cannot use " + late + " (owner ", ", mode 0, modified ", " on " + dir + ". ",
		"Files written after the volume was prepared, for example by the previous Pod, are a common cause.",
		"Grant this user access to every file and directory on the volume"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the message lacks %q:\n%s", want, out)
		}
	}
	if err := os.Chmod(late, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := check(); err != nil {
		t.Fatalf("the check failed after the access was granted: %v\n%s", err, out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("the check left files on the volume: %v", entries)
	}
}

func TestPermissionInitsReportFailuresInThePodStatus(t *testing.T) {
	owner, old, desired, c, _ := migrationFixture(t, 1)
	applied := desired.DeepCopy()
	if err := PrepareBackend(context.Background(), c, owner, applied, BackendPolicy{}, nil); err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, init := range applied.Spec.Template.Spec.InitContainers {
		if init.Name == permissionCheckName || init.Name == permissionRepairName {
			found++
			if init.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
				t.Fatalf("%s keeps its failure only in the log", init.Name)
			}
		}
	}
	if found != 2 || old.Name != applied.Name {
		t.Fatalf("found %d permission inits", found)
	}
}
