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

// Package testcontainer runs the commands of a container on local files.
package testcontainer

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// Container has the files of a container below a local directory.
type Container struct {
	t    *testing.T
	root string
}

// New returns a container with these files. A directory can be at a second place, as a
// volume with two mounts.
func New(t *testing.T, files, mounts map[string]string) *Container {
	t.Helper()
	c := &Container{t, t.TempDir()}
	for name, content := range files {
		c.Write(name, content)
	}
	for place, dir := range mounts {
		c.must(os.MkdirAll(c.Path(dir), 0o755))
		c.must(os.MkdirAll(filepath.Dir(c.Path(place)), 0o755))
		c.must(os.Symlink(c.Path(dir), c.Path(place)))
	}
	return c
}

// Path returns where a file of the container really is.
func (c *Container) Path(name string) string { return filepath.Join(c.root, name) }

func (c *Container) Write(name, content string) {
	c.t.Helper()
	c.must(os.MkdirAll(filepath.Dir(c.Path(name)), 0o755))
	c.must(os.WriteFile(c.Path(name), []byte(c.outside(content)), 0o644))
}

func (c *Container) Read(name string) string {
	c.t.Helper()
	content, err := os.ReadFile(c.Path(name))
	c.must(err)
	return c.inside(string(content))
}

// Start runs the command of a container, and returns its output. The start script of the
// image does nothing.
func (c *Container) Start(spec corev1.Container) (string, error) {
	c.t.Helper()
	args := append(slices.Clone(spec.Command), spec.Args...)
	for i, arg := range args {
		// Kubernetes replaces $$ in a command.
		if args[i] = c.outside(strings.ReplaceAll(arg, "$$", "$")); strings.HasSuffix(arg, "_entrypoint.sh") {
			args[i] = "true"
		}
	}
	process := exec.Command(args[0], args[1:]...)
	process.Env = os.Environ()
	for _, env := range spec.Env {
		if env.ValueFrom == nil {
			process.Env = append(process.Env, env.Name+"="+c.outside(env.Value))
		}
	}
	output, err := process.CombinedOutput()
	return c.inside(string(output)), err
}

// outside puts the directories of a container below the local one.
func (c *Container) outside(text string) string {
	var pairs []string
	for _, dir := range []string{"/opt/apache-doris", "/etc/doris", "/var/lib/doris", "/doris-helper", "/root-", "/runtime-store"} {
		pairs = append(pairs, dir, c.root+dir)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

func (c *Container) inside(text string) string { return strings.ReplaceAll(text, c.root, "") }

func (c *Container) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}
