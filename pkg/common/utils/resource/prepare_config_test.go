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
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apache/doris-operator/pkg/internal/testcontainer"
	corev1 "k8s.io/api/core/v1"
)

func preparedMounts() map[string]string {
	return map[string]string{"/etc/doris": PreparedConfigDir}
}

func TestPrepareConfigMounts(t *testing.T) {
	const meta = "/opt/apache-doris/fe/doris-meta"
	for _, tc := range []struct {
		name, dir string
		env       []corev1.EnvVar
	}{
		{name: "default", dir: "/etc/doris"},
		{name: "other directory", dir: "/conf", env: []corev1.EnvVar{{Name: "CONFIGMAP_MOUNT_PATH", Value: "/conf/"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Env: tc.env, Command: []string{"/opt/apache-doris/fe_entrypoint.sh"}, Args: []string{"fe:9030"},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "conf", MountPath: tc.dir},
					// Kubernetes cannot mount this one below a read-only volume.
					{Name: "keytab", MountPath: tc.dir + "/keytab", ReadOnly: true},
					{Name: "single", MountPath: tc.dir + "/krb5.conf", SubPath: "krb5.conf"},
					{Name: "other", MountPath: tc.dir + "-other"},
					{Name: "meta", MountPath: meta}}}}}
			main := &pod.Containers[0]
			for _, script := range []string{"echo first", "echo second"} {
				if err := PrepareConfig(pod, main, "fe", script); err != nil {
					t.Fatal(err)
				}
			}
			RunBeforeDoris(main, "last", "command")
			want := []corev1.VolumeMount{
				{Name: "conf", MountPath: "/var/lib/doris/config-source"},
				{Name: "keytab", MountPath: "/var/lib/doris/config-source/keytab", ReadOnly: true},
				{Name: "single", MountPath: "/var/lib/doris/config-source/krb5.conf", SubPath: "krb5.conf"},
				{Name: "other", MountPath: tc.dir + "-other"},
				{Name: "meta", MountPath: meta},
				{Name: "doris-config-prepared", MountPath: tc.dir, ReadOnly: true},
				{Name: "doris-config-prepared", MountPath: "/var/lib/doris/config-prepared"}}
			if !reflect.DeepEqual(main.VolumeMounts, want) {
				t.Errorf("got the mounts %+v, want %+v", main.VolumeMounts, want)
			}
			if len(pod.Volumes) != 1 || pod.Volumes[0].Name != "doris-config-prepared" || pod.Volumes[0].EmptyDir.Medium != corev1.StorageMediumMemory {
				t.Errorf("got the volumes %+v", pod.Volumes)
			}
			if main.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
				t.Errorf("the Pod status does not say why a script has failed: %q", main.TerminationMessagePolicy)
			}
			var steps []string
			for i := 2; i < 12; i += 4 {
				steps = append(steps, main.Command[i])
			}
			if !strings.Contains(steps[0], "component=fe") || !strings.Contains(steps[1], "echo first") || !strings.Contains(steps[2], "echo second") {
				t.Errorf("got the steps %q", steps)
			}
			if got, want := main.Command[12:], []string{"last", "command", "/opt/apache-doris/fe_entrypoint.sh"}; !slices.Equal(got, want) || !slices.Equal(main.Args, []string{"fe:9030"}) {
				t.Errorf("after the steps, got the command %q and the arguments %q, want %q", got, main.Args, want)
			}
		})
	}
}

func TestPrepareConfigNeedsItsVolumeName(t *testing.T) {
	pod := &corev1.PodSpec{Volumes: []corev1.Volume{{Name: "doris-config-prepared"}}, Containers: []corev1.Container{{Name: "be"}}}
	before := pod.DeepCopy()
	if err := PrepareConfig(pod, &pod.Containers[0], "be", ""); err == nil || !strings.Contains(err.Error(), "doris-config-prepared") || !reflect.DeepEqual(before, pod) {
		t.Errorf("got the error %v and the Pod %+v", err, pod)
	}
}

// start adds a script to a container that prints a text when Doris starts.
func start(t *testing.T, c *testcontainer.Container, component, script string) (string, error) {
	t.Helper()
	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: component, Command: []string{"/bin/sh", "-c", "echo Doris starts in $(basename $PWD) with $changed"}}}}
	if err := PrepareConfig(pod, &pod.Containers[0], component, script); err != nil {
		t.Fatal(err)
	}
	return c.Start(pod.Containers[0])
}

func TestPrepareConfigScript(t *testing.T) {
	const own = "/var/lib/doris/config-source/"
	c := testcontainer.New(t, map[string]string{own + "be.conf": "a = 1", own + "be_custom.conf": "b = 1\n", own + ".hidden": "c", own + "keytab/doris": "d",
		"/opt/apache-doris/be/conf/be.conf": "image = 1\n"}, preparedMounts())
	const script = "changed=yes; echo 'script = 1' >> be.conf"
	for _, want := range []string{"a = 1\nscript = 1\n", "a = 2\n\nscript = 1\n"} {
		output, err := start(t, c, "be", script)
		// The script has its own variables and working directory.
		if err != nil || strings.Contains(output, "yes") || strings.Contains(output, "config-prepared") {
			t.Fatalf("%v: %s", err, output)
		}
		if got := c.Read("/etc/doris/be.conf"); got != want {
			t.Errorf("got the file %q, want %q", got, want)
		}
		for name, want := range map[string]string{"be_custom.conf": "b = 1\n", ".hidden": "c", "keytab/doris": "d"} {
			if got := c.Read("/etc/doris/" + name); got != want {
				t.Errorf("%s is %q, want %q", name, got, want)
			}
		}
		if got := c.Read(own + "be.conf"); strings.Contains(got, "script") {
			t.Errorf("the file of the user has changed: %q", got)
		}
		c.Write(own+"be.conf", "a = 2\n")
	}

	// Doris sees a new version of the other files at once, as in a mounted ConfigMap.
	c.Write(own+"be_custom.conf", "b = 2\n")
	if got := c.Read("/etc/doris/be_custom.conf"); got != "b = 2\n" {
		t.Errorf("the changed file is %q", got)
	}
	for _, name := range []string{"be.conf", "be_custom.conf"} {
		if err := os.Remove(c.Path(own + name)); err != nil {
			t.Fatal(err)
		}
	}
	if output, err := start(t, c, "be", ""); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if got := c.Read("/etc/doris/be.conf"); got != "image = 1\n" {
		t.Errorf("without a file of the user, got %q", got)
	}
	if _, err := os.Lstat(c.Path("/etc/doris/be_custom.conf")); !os.IsNotExist(err) {
		t.Errorf("a removed file is still there: %v", err)
	}
}

// The images add enable_fqdn_mode = true only to their own fe.conf.
func TestPrepareConfigScriptSetsTheAddressMode(t *testing.T) {
	const image, own = "/opt/apache-doris/fe/conf/fe.conf", "/var/lib/doris/config-source/fe.conf"
	c := testcontainer.New(t, map[string]string{image: "http_port = 8030"}, preparedMounts())
	for _, tc := range []struct{ own, want string }{
		{"", "http_port = 8030\nenable_fqdn_mode = true\n"},
		{"http_port = 8031\n", "http_port = 8031\n\n"},
		{"enable_fqdn_mode = false\n", "enable_fqdn_mode = false\n\n"},
	} {
		if tc.own != "" {
			c.Write(own, tc.own)
		}
		if output, err := start(t, c, "fe", ""); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		if got := c.Read("/etc/doris/fe.conf"); got != tc.want {
			t.Errorf("with the file %q, got %q, want %q", tc.own, got, tc.want)
		}
	}
}

func TestDorisDoesNotStartAfterAFailedPreparation(t *testing.T) {
	c := testcontainer.New(t, map[string]string{"/opt/apache-doris/fe/conf/fe.conf": ""}, preparedMounts())
	output, err := start(t, c, "fe", "false; echo 'after a failure'")
	if err == nil || output != "" {
		t.Errorf("got the error %v and the output %q", err, output)
	}
}
