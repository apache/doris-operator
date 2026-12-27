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
	"slices"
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

// runPermissions runs the script on the volume directory dir. The user of the
// tests cannot change owners, so that a chown in PATH records what it is given.
func runPermissions(t *testing.T, dir string, args ...string) (out string, chowned []string, err error) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can use every file")
	}
	if err := exec.Command("find", "--version").Run(); err != nil {
		t.Skip("the script uses GNU find")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte("#!/bin/bash\necho \"$*\" >> "+bin+"/log\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"-ec", permissionScript, "permissions"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "DORIS_MIGRATION_POD=doris-be-1")
	output, err := cmd.CombinedOutput()
	log, _ := os.ReadFile(filepath.Join(bin, "log"))
	return string(output), strings.Split(strings.TrimSpace(string(log)), "\n"), err
}

func makeDirs(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

// A new volume can belong to root, and the plan does not list it. The repair
// gives it to the user of the image if it is empty. Files that the plan does not
// list stay as they are.
func TestRepairPreparesEmptyVolumes(t *testing.T) {
	dir := t.TempDir()
	makeDirs(t, dir, "empty", "formatted/lost+found", "used/data")
	plan := filepath.Join(dir, "plan")
	if err := os.WriteFile(plan, []byte("attempt\n0 used claim-0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, chowned, err := runPermissions(t, dir, "repair-planned", "10001", "10002", "attempt", plan, "empty", "empty", "formatted", "formatted", "used", "used")
	if err != nil {
		t.Fatalf("storage that refuses the change stops the Pod before the check: %v\n%s", err, out)
	}
	if want := []string{"10001:10002 -- empty", "10001:10002 -- formatted"}; !slices.Equal(chowned, want) {
		t.Errorf("changed the owner of %q, want %q", chowned, want)
	}
}

// lost+found belongs to root on a new file system.
func TestPermissionCheckIgnoresLostAndFound(t *testing.T) {
	dir := t.TempDir()
	makeDirs(t, dir, "lost+found", "data/lost+found")
	for name, passes := range map[string]bool{"lost+found": true, "data/lost+found": false} {
		if err := os.Chmod(filepath.Join(dir, name), 0); err != nil {
			t.Fatal(err)
		}
		out, _, err := runPermissions(t, dir, "verify-deep", dir)
		if (err == nil) != passes {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		if err := os.Chmod(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

// The check of a running component looks only at the directories that Doris
// made, because the others can belong to a sidecar.
func TestPermissionCheckFindsTheFilesOfAnotherUser(t *testing.T) {
	for _, tc := range []struct {
		dirs, closed string
		passes       bool
	}{
		{"data meta log", "", true},
		{"data meta log", "log", true},
		{"data meta log", "meta", false},
		{"bdb image", "bdb", false},
		{"data other", "data", true},
	} {
		dir := t.TempDir()
		makeDirs(t, dir, strings.Fields(tc.dirs)...)
		closed := filepath.Join(dir, tc.closed)
		if tc.closed != "" {
			if err := os.Chmod(closed, 0); err != nil {
				t.Fatal(err)
			}
		}
		out, _, err := runPermissions(t, dir, "verify", dir)
		if (err == nil) != tc.passes || (err != nil && !strings.Contains(out, " cannot use "+closed+" (owner ")) {
			t.Errorf("%s without access to %s: %v\n%s", tc.dirs, tc.closed, err, out)
		}
		if err := os.Chmod(closed, 0700); err != nil {
			t.Fatal(err)
		}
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
