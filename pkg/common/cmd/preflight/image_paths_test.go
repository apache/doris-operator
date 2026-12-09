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

package preflight

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// An explicit UID/GID that the image was not built for passes the identity
// check, because the probe runs as the configured user, but the entrypoint
// cannot write the image's work directories. Preflight checks the directories
// that no volume replaces.
func TestImageWorkPathsSkipMountedDirectories(t *testing.T) {
	be := component{be: true, template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		VolumeMounts: []corev1.VolumeMount{{Name: "be-storage", MountPath: "/opt/apache-doris/be/storage"}, {Name: "be-log", MountPath: "/opt/apache-doris/be/log/"}},
	}}}}}
	if got, want := imageWorkPaths(be), []string{"/opt/apache-doris/be/conf"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("BE work paths = %v, want %v", got, want)
	}
	fe := component{template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/opt/apache-doris"}},
	}}}}}
	if got := imageWorkPaths(fe); len(got) != 0 {
		t.Fatalf("a volume over the whole home still left %v", got)
	}
}

func TestImagePathFinding(t *testing.T) {
	if status, message := imagePathFinding("", 10001, 10001); status != passed || message != "image work directories are writable by 10001:10001" {
		t.Fatalf("writable directories reported %s: %s", status, message)
	}
	status, message := imagePathFinding("/opt/apache-doris/be/conf\n", 20001, 20001)
	if status != blocked || !strings.HasPrefix(message, "/opt/apache-doris/be/conf not writable by the configured UID/GID 20001:20001") {
		t.Fatalf("an unwritable directory reported %s: %s", status, message)
	}
}

func TestImagePathProbeScript(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to any directory")
	}
	dir := t.TempDir()
	writable, readOnly := filepath.Join(dir, "conf"), filepath.Join(dir, "log")
	for _, d := range []string{writable, readOnly} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(readOnly, 0o755) }()
	output, err := exec.Command("/bin/sh", "-ec", imagePathProbe, "doris-preflight", writable, readOnly, filepath.Join(dir, "missing")).CombinedOutput()
	if err != nil {
		t.Fatalf("probe script failed: %v: %s", err, output)
	}
	if got := strings.Fields(string(output)); !reflect.DeepEqual(got, []string{readOnly}) {
		t.Fatalf("probe reported %v, want only %s", got, readOnly)
	}
}
