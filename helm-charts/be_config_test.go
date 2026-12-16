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

package charts_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const beConfHash = "doris.apache.com/be-conf-hash"

func renderBEConfigs(t *testing.T, values string) map[string]string {
	t.Helper()
	out := renderTemplate(t, "doris-disaggregated", "templates/be-configmap.yaml", values)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	configs := make(map[string]string)
	for {
		var cm corev1.ConfigMap
		if err := decoder.Decode(&cm); err == io.EOF {
			return configs
		} else if err != nil {
			t.Fatal(err)
		}
		if errs := validation.IsDNS1123Label(cm.Name); len(errs) != 0 {
			t.Fatalf("invalid BE volume name %q: %v", cm.Name, errs)
		}
		if configs[cm.Name] != "" || cm.Data["be.conf"] == "" {
			t.Fatalf("duplicate or empty BE ConfigMap %q", cm.Name)
		}
		configs[cm.Name] = cm.Data["be.conf"]
	}
}

func TestBEConfigDefaults(t *testing.T) {
	configs := renderBEConfigs(t, "")
	conf := configs["be-configmap"]
	if len(configs) != 1 || !strings.Contains(conf, `JAVA_OPTS_FOR_JDK_17="-Xmx1024m `) ||
		!strings.Contains(conf, `file_cache_path = [{"path":"/opt/apache-doris/be/file_cache","total_size":107374182400,"query_limit":107374182400}]`) ||
		!strings.Contains(conf, "storage_root_path = /opt/apache-doris/be/storage\n") {
		t.Fatalf("unexpected default BE configuration: %v", configs)
	}
	for _, values := range []string{"", "computeSpec: {beConf: {storage_root_path: /opt/apache-doris/be/storage}}"} {
		for _, group := range renderDisaggregated(t, values).ComputeGroups {
			if len(group.ConfigMaps) != 1 || group.ConfigMaps[0].Name != "be-configmap" || group.Labels[beConfHash] != "" {
				t.Fatalf("unexpected default config for %s: %v, %v", group.UniqueId, group.ConfigMaps, group.Labels)
			}
		}
	}
}

func TestBEConfigOverrides(t *testing.T) {
	const values = `
computeGroupNames: [batch_fast, shared, interactive, inherited]
computeSpec:
  labels: {team: common}
  beConf:
    mem_limit: "70%"
    enable_file_cache: true
    max_download_speed_kbps: 1073741824
    storage_root_path: /data/be
computeGroupOverrides:
  batch_fast:
    labels: {team: batch}
    beConf:
      mem_limit: "80%"
      enable_file_cache: false
      max_download_speed_kbps: 0
  interactive:
    labels: {}
    beConf:
      JAVA_OPTS_FOR_JDK_17: "-Xmx2g -Xms1g"
      file_cache_path: '[{"path":"/data/cache","total_size":123}]'
  inherited:
    beConf: {}
`
	configs := renderBEConfigs(t, values)
	groups := renderDisaggregated(t, values).ComputeGroups
	if len(configs) != 3 || len(groups) != 4 {
		t.Fatalf("got %d configs for %d groups", len(configs), len(groups))
	}
	for _, g := range groups {
		if len(g.ConfigMaps) != 1 || g.ConfigMaps[0].MountPath != "/etc/doris" {
			t.Fatalf("%s mounts %v", g.UniqueId, g.ConfigMaps)
		}
		name := g.ConfigMaps[0].Name
		conf := configs[name]
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(conf)))[:32]
		if conf == "" || g.Labels[beConfHash] != digest {
			t.Fatalf("%s: missing file or wrong digest for %q, labels %v", g.UniqueId, name, g.Labels)
		}
		for _, key := range []string{"JAVA_OPTS_FOR_JDK_17=", "file_cache_path =", "storage_root_path =", "mem_limit =", "enable_file_cache =", "max_download_speed_kbps ="} {
			if strings.Count(conf, key) != 1 {
				t.Errorf("%s expected one %q", name, key)
			}
		}
		team := "common"
		want := []string{"mem_limit = 70%", "enable_file_cache = true", "max_download_speed_kbps = 1073741824"}
		switch g.UniqueId {
		case "batch_fast":
			team = "batch"
			want = []string{"mem_limit = 80%", "enable_file_cache = false", "max_download_speed_kbps = 0"}
		case "interactive":
			team = ""
			want = append(want, `JAVA_OPTS_FOR_JDK_17="-Xmx2g -Xms1g"`, `file_cache_path = [{"path":"/data/cache","total_size":123}]`)
		default:
			if name != "be-configmap" {
				t.Errorf("expected shared ConfigMap for %s", g.UniqueId)
			}
		}
		if g.Labels["team"] != team {
			t.Errorf("unexpected labels %v", g.Labels)
		}
		for _, line := range append(want, "storage_root_path = /data/be") {
			if !strings.Contains(conf, line+"\n") {
				t.Errorf("%s: missing %q", name, line)
			}
		}
	}

	updated := renderDisaggregated(t, strings.Replace(values, "80%", "82%", 1)).ComputeGroups
	for i, g := range groups {
		changed := g.Labels[beConfHash] != updated[i].Labels[beConfHash]
		if changed != (g.UniqueId == "batch_fast") || updated[i].ConfigMaps[0].Name != g.ConfigMaps[0].Name {
			t.Errorf("%s: changing one group should update only its digest and keep names stable", g.UniqueId)
		}
	}
}

func TestBEConfigRejectsInvalidSettings(t *testing.T) {
	for _, tc := range []struct{ values, message string }{
		{"computeSpec: {beConf: text}", "beConf must be a map"},
		{"computeSpec: {beConf: {deploy_mode: local}}", "beConf.deploy_mode"},
		{"computeSpec: {beConf: {'key = value': 1}}", "invalid beConf key"},
		{"computeSpec: {beConf: {mem_limit: [1, 2]}}", "beConf.mem_limit"},
		{"computeGroupOverrides: {test-cg: {beConf: {key: \"a\\nb\"}}}", "beConf.key"},
		{"computeSpec: {labels: {doris.apache.com/be-conf-hash: custom}}", "reserved"},
	} {
		cmd := templateCommand(t, "doris-disaggregated", "templates/dorisdisaggregatedcluster.yaml", tc.values)
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), tc.message) {
			t.Errorf("expected %q for %s, got %v: %s", tc.message, tc.values, err, out)
		}
	}
}

func TestFDBNamespace(t *testing.T) {
	for _, tc := range []struct{ values, want string }{
		{"", "default"},
		{"msSpec: {fdb: {namespace: other}}", "other"},
		{`msSpec: {fdb: {namespace: "123"}}`, "123"},
	} {
		fdb := renderDisaggregated(t, tc.values).MetaService.FDB
		if fdb.ConfigMapNamespaceName.Namespace != tc.want {
			t.Errorf("expected namespace %q, got %+v", tc.want, fdb.ConfigMapNamespaceName)
		}
	}
	fdb := renderDisaggregated(t, `msSpec: {fdb: {address: "cluster:id@fdb:4500"}}`).MetaService.FDB
	if fdb.ConfigMapNamespaceName.Name != "" || fdb.ConfigMapNamespaceName.Namespace != "" || fdb.Address != "cluster:id@fdb:4500" {
		t.Errorf("unexpected FDB address config: %+v", fdb)
	}
}
