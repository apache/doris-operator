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

//go:build release_e2e

package framework

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Addon is the chart of other software that a test needs next to its clusters.
type Addon struct {
	Name, Repository, Chart, Version string
	// Values is a manifest with the values.
	Values string
	// Group is the API group of its CRDs.
	Group string
}

// InstallAddon installs an add-on into a namespace. At the end of the test it
// removes the add-on, and the CRDs that were not there before.
func (f *Framework) InstallAddon(ctx SpecContext, namespace string, a Addon) {
	GinkgoHelper()
	definitions := func(ctx context.Context) []string {
		GinkgoHelper()
		out, err := f.Kubectl(ctx, "get", "crd", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		return slices.DeleteFunc(strings.Fields(out), func(name string) bool { return !strings.HasSuffix(name, "."+a.Group) })
	}
	values, err := f.Render(a.Values, map[string]string{"NAMESPACE": namespace})
	Expect(err).NotTo(HaveOccurred())
	before := definitions(ctx)
	DeferCleanup(func(ctx SpecContext) {
		added := slices.DeleteFunc(definitions(ctx), func(name string) bool { return slices.Contains(before, name) })
		if len(added) > 0 {
			// Only a running add-on removes the finalizers of its objects, so they go first.
			kinds := make([]string, 0, len(added))
			for _, name := range added {
				kinds = append(kinds, name[strings.Index(name, "/")+1:])
			}
			_, err := f.Kubectl(ctx, "delete", strings.Join(kinds, ","), "--all", "-n", namespace, "--timeout=2m")
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := f.Helm(ctx, "uninstall", a.Name, "-n", namespace, "--ignore-not-found", "--wait", "--timeout", "3m")
		Expect(err).NotTo(HaveOccurred())
		if len(added) > 0 {
			// Some charts, such as the one of Argo CD, remove their CRDs themselves.
			_, err = f.Kubectl(ctx, append([]string{"delete", "--ignore-not-found", "--timeout=2m"}, added...)...)
			Expect(err).NotTo(HaveOccurred())
		}
	}, NodeTimeout(8*time.Minute))
	_, err = Run(ctx, values, "helm", "upgrade", "--install", a.Name, a.Chart, "--repo", a.Repository, "--version", a.Version, "-n", namespace, "-f", "-", "--wait", "--timeout", "8m")
	Expect(err).NotTo(HaveOccurred())
}

// ServeChart runs a chart repository in a namespace and returns its address. The
// only chart in it is a package of this release.
func (f *Framework) ServeChart(ctx context.Context, namespace, chart string) string {
	GinkgoHelper()
	address := "http://charts." + namespace + ".svc:8080"
	content, err := os.ReadFile(f.Chart(chart, f.OperatorVersion))
	Expect(err).NotTo(HaveOccurred())
	dir := GinkgoT().TempDir()
	name := filepath.Base(f.Chart(chart, f.OperatorVersion))
	Expect(os.WriteFile(filepath.Join(dir, name), content, 0o600)).To(Succeed())
	_, err = f.Helm(ctx, "repo", "index", dir, "--url", address)
	Expect(err).NotTo(HaveOccurred())
	index, err := os.ReadFile(filepath.Join(dir, "index.yaml"))
	Expect(err).NotTo(HaveOccurred())

	files := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "charts"}, BinaryData: map[string][]byte{name: content, "index.yaml": index}}
	Expect(f.Client.Create(ctx, files)).To(Succeed())
	f.ApplyManifest(ctx, "chart-repository.yaml", map[string]string{"NAMESPACE": namespace})
	_, err = f.Kubectl(ctx, "-n", namespace, "wait", "pod/charts", "--for=condition=Ready", "--timeout=3m")
	Expect(err).NotTo(HaveOccurred())
	return address
}

// AskPrometheus runs a query that returns one number on the Prometheus that InstallAddon has installed.
func (f *Framework) AskPrometheus(ctx context.Context, namespace, query string) (float64, error) {
	out, err := f.Kubectl(ctx, "get", "--raw", "/api/v1/namespaces/"+namespace+"/services/http:prometheus-operated:9090/proxy/api/v1/query?query="+url.QueryEscape(query))
	if err != nil {
		return 0, err
	}
	answer := struct {
		Data struct {
			Result []struct{ Value [2]any }
		}
	}{}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		return 0, err
	}
	if len(answer.Data.Result) != 1 {
		return 0, fmt.Errorf("%s has %d results", query, len(answer.Data.Result))
	}
	return strconv.ParseFloat(fmt.Sprint(answer.Data.Result[0].Value[1]), 64)
}
