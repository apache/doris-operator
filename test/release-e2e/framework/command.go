//go:build release_e2e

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

package framework

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// Run starts a command and returns its standard output. Secrets belong in
// input, because an error repeats the arguments.
func Run(ctx context.Context, input, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, lastBytes(stderr.String(), 2000))
	}
	return stdout.String(), nil
}

func lastBytes(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// A network that is down for a moment must not end a test that has run for half an hour.
var connectPause = 5 * time.Second

const connectTries = 6

// notSent tells whether a request failed before it reached the server, so that it can be sent again without harm.
func notSent(err error) bool {
	return strings.Contains(err.Error(), "TLS handshake timeout") || strings.Contains(err.Error(), "dial tcp")
}

// waitConnect waits before the next try to connect. It returns false after the last one.
func waitConnect(ctx context.Context, try int) bool {
	if try >= connectTries {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(connectPause):
		return true
	}
}

// Kubectl runs kubectl against the cluster under test, and again if it did not reach the cluster.
func (f *Framework) Kubectl(ctx context.Context, args ...string) (string, error) {
	return kubectl(ctx, "", args...)
}

func kubectl(ctx context.Context, input string, args ...string) (string, error) {
	for try := 1; ; try++ {
		out, err := Run(ctx, input, "kubectl", args...)
		if err == nil || out != "" || !notSent(err) || !waitConnect(ctx, try) {
			return out, err
		}
		fmt.Fprintf(GinkgoWriter, "%s no connection to the cluster, running kubectl %s again\n", time.Now().Format(time.TimeOnly), strings.Join(args, " "))
	}
}

// Helm runs helm against the cluster under test.
func (f *Framework) Helm(ctx context.Context, args ...string) (string, error) {
	return Run(ctx, "", "helm", args...)
}

// Apply sends manifests with server-side apply. The objects belong to the
// tests, so it takes over fields that something else set.
func (f *Framework) Apply(ctx context.Context, manifests string) error {
	_, err := kubectl(ctx, manifests, "apply", "--server-side", "--force-conflicts", "-f", "-")
	return err
}

// Exec runs a shell script in a container.
func (f *Framework) Exec(ctx context.Context, namespace, pod, container, script string) (string, error) {
	return f.Kubectl(ctx, "-n", namespace, "exec", pod, "-c", container, "--", "sh", "-c", script)
}

// PreflightCluster checks a cluster that exists already, as users do before
// they upgrade the Operator. It only reads.
func (f *Framework) PreflightCluster(ctx context.Context, t Target) (string, error) {
	live, err := f.Kubectl(ctx, "-n", t.Namespace, "get", t.Resource, t.Name, "-o", "yaml")
	if err != nil {
		return "", err
	}
	file := filepath.Join(GinkgoT().TempDir(), t.Name+".yaml")
	if err := os.WriteFile(file, []byte(live), 0o600); err != nil {
		return "", err
	}
	return Run(ctx, "", f.Dorisctl, "preflight", "-f", file, "--operator-namespace", OperatorNamespace)
}

// Preflight checks a cluster manifest with dorisctl before the cluster is
// created, including a test Pod on the nodes.
func (f *Framework) Preflight(ctx context.Context, manifest string, vars map[string]string) (string, error) {
	text, err := f.Render(manifest, vars)
	if err != nil {
		return "", err
	}
	file := filepath.Join(GinkgoT().TempDir(), manifest)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		return "", err
	}
	return Run(ctx, "", f.Dorisctl, "preflight", "-f", file, "--operator-namespace", OperatorNamespace, "--probe", "--timeout", "10m")
}
