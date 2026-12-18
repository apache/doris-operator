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

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/doris-operator/cmd/operator/conf"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestPrintReleaseVersion(t *testing.T) {
	var out strings.Builder
	Print(&out)
	want := "version=" + VERSION + "\ncommit=" + COMMIT + "\nbuild_date=" + BUILD_DATE + "\n"
	if out.String() != want {
		t.Fatalf("version output = %q, want %q", out.String(), want)
	}
}

func TestEnabledClusterAPIs(t *testing.T) {
	crd := func(file string) string {
		return filepath.Join("..", "..", "config", "crd", "bases", file)
	}
	env := &envtest.Environment{
		UseExistingCluster:    ptr.To(false),
		CRDDirectoryPaths:     []string{crd("doris.apache.com_dorisclusters.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := metadata.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for _, value := range []string{"", "false"} {
		t.Setenv("START_DISAGGREGATED_OPERATOR", value)
		enabled := clusterControllers(conf.ParseEnvs().StartDisaggregatedOperator)
		if len(enabled) != 1 || enabled[0].resource.Resource != "dorisclusters" {
			t.Fatalf("unexpected controllers with setting %q: %v", value, enabled)
		}
		if err := waitForClusterAPI(ctx, api, enabled[0].resource, "", 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("START_DISAGGREGATED_OPERATOR", "true")
	enabled := clusterControllers(conf.ParseEnvs().StartDisaggregatedOperator)
	if len(enabled) != 2 {
		t.Fatalf("expected both controllers, got %v", enabled)
	}
	err = waitForClusterAPI(ctx, api, enabled[1].resource, "", 1500*time.Millisecond)
	if !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), "dorisdisaggregatedclusters") || !strings.Contains(err.Error(), "crds.yaml") {
		t.Fatalf("missing DDC API should identify the CRD bundle, got %v", err)
	}
	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		Paths:              []string{crd("disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml")},
		ErrorIfPathMissing: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range enabled {
		if err := waitForClusterAPI(ctx, api, c.resource, "default", 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClusterAPIProbe(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstStatus int
		watchStatus int
		want        string
	}{
		{"CRD becomes available", 404, 200, ""},
		{"transient server failure", 503, 200, ""},
		{"list denied", 403, 200, "cannot list"},
		{"watch denied", 200, 403, "cannot watch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/apis/doris.selectdb.com/v1/namespaces/test/dorisclusters" {
					t.Errorf("unexpected resource or scope %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("watch") == "true" {
					w.WriteHeader(tc.watchStatus)
					return
				}
				if lists.Add(1) == 1 && tc.firstStatus != 200 {
					w.WriteHeader(tc.firstStatus)
					return
				}
				w.Write([]byte(`{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","metadata":{"resourceVersion":"42"},"items":[]}`))
			}))
			defer server.Close()
			api, err := metadata.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			resource := clusterControllers(false)[0].resource
			err = waitForClusterAPI(context.Background(), api, resource, "test", 5*time.Second)
			if tc.want == "" {
				if err != nil || lists.Load() < 2 {
					t.Fatalf("expected recovery after retry, got %v (%d lists)", err, lists.Load())
				}
			} else if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "RBAC") || lists.Load() != 1 {
				t.Fatalf("expected immediate %s diagnostic, got %v (%d lists)", tc.want, err, lists.Load())
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := waitForClusterAPI(ctx, api, resource, "test", time.Second); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v after cancellation", err)
			}
		})
	}
}
