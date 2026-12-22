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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func renderDisaggregated(t *testing.T, values string) dv1.DorisDisaggregatedClusterSpec {
	t.Helper()
	return renderDisaggregatedCluster(t, values).Spec
}

// Render a copy so the release version placeholder stays intact in the source chart.
func templateCommand(t *testing.T, chartName, template, values string) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the chart")
	}
	chart := t.TempDir()
	if err := os.CopyFS(chart, os.DirFS(chartName)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(chart, "Chart.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("{operatorVersion}"), []byte("0.0.0-ci")), 0644); err != nil {
		t.Fatal(err)
	}
	args := []string{"template", "test", chart, "-f", "-"}
	if template != "" {
		args = append(args, "--show-only", template)
	}
	cmd := exec.Command("helm", args...)
	cmd.Stdin = strings.NewReader(values)
	return cmd
}

func renderTemplate(t *testing.T, chartName, template, values string) []byte {
	t.Helper()
	cmd := templateCommand(t, chartName, template, values)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func renderDisaggregatedCluster(t *testing.T, values string) dv1.DorisDisaggregatedCluster {
	t.Helper()
	out := renderTemplate(t, "doris-disaggregated", "templates/dorisdisaggregatedcluster.yaml", values)
	var cluster dv1.DorisDisaggregatedCluster
	if err := yaml.UnmarshalStrict(out, &cluster); err != nil {
		t.Fatalf("decode rendered DorisDisaggregatedCluster: %v", err)
	}
	return cluster
}

func TestOperatorSeccompProfile(t *testing.T) {
	out := renderTemplate(t, "doris-operator", "templates/deployment.yaml", "")
	var deployment appsv1.Deployment
	if err := yaml.UnmarshalStrict(out, &deployment); err != nil {
		t.Fatal(err)
	}
	sc := deployment.Spec.Template.Spec.SecurityContext
	if sc == nil || sc.SeccompProfile == nil {
		t.Fatal("operator Pod is missing securityContext.seccompProfile")
	}
	if got := sc.SeccompProfile.Type; got != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("operator Pod seccomp profile = %q, want RuntimeDefault", got)
	}
}

// kubectl logs and exec use the container that this annotation names, and warn when it names none.
func TestOperatorDefaultContainer(t *testing.T) {
	out := renderTemplate(t, "doris-operator", "templates/deployment.yaml", "")
	var deployment appsv1.Deployment
	if err := yaml.UnmarshalStrict(out, &deployment); err != nil {
		t.Fatal(err)
	}
	name := deployment.Spec.Template.Annotations["kubectl.kubernetes.io/default-container"]
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == name {
			return
		}
	}
	t.Fatalf("kubectl.kubernetes.io/default-container %q is not a container of the operator Pod", name)
}

func checkScheduling(t *testing.T, name string, got dv1.CommonSpec, expected string) {
	t.Helper()
	var want dv1.CommonSpec
	if err := yaml.UnmarshalStrict([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.NodeSelector, want.NodeSelector) {
		t.Errorf("%s nodeSelector = %#v, want %#v", name, got.NodeSelector, want.NodeSelector)
	}
	if !reflect.DeepEqual(got.Tolerations, want.Tolerations) {
		t.Errorf("%s tolerations = %#v, want %#v", name, got.Tolerations, want.Tolerations)
	}
	if !reflect.DeepEqual(got.Affinity, want.Affinity) {
		t.Errorf("%s affinity = %v, want %v", name, got.Affinity, want.Affinity)
	}
}

func TestDisaggregatedFEService(t *testing.T) {
	if got := renderDisaggregated(t, "").FeSpec.Service; got != nil {
		t.Fatalf("default FE service must be omitted, got %#v", got)
	}
	for _, tc := range []struct {
		service string
		want    dv1.ExportService
	}{
		{
			service: `{type: NodePort, portMaps: [{nodePort: 31030, targetPort: 9030}]}`,
			want: dv1.ExportService{
				Type:     "NodePort",
				PortMaps: []dv1.PortMap{{NodePort: 31030, TargetPort: 9030}},
			},
		},
		{
			service: `{type: LoadBalancer, annotations: {example.com/internal: "true"}}`,
			want: dv1.ExportService{
				Type:        "LoadBalancer",
				Annotations: map[string]string{"example.com/internal": "true"},
			},
		},
	} {
		t.Run(string(tc.want.Type), func(t *testing.T) {
			spec := renderDisaggregated(t, "feSpec:\n  service: "+tc.service)
			if !reflect.DeepEqual(spec.FeSpec.Service, &tc.want) {
				t.Errorf("FE service = %#v, want %#v", spec.FeSpec.Service, tc.want)
			}
		})
	}
}

func TestDefaultScheduling(t *testing.T) {
	spec := renderDisaggregated(t, "")
	checkScheduling(t, "MS", spec.MetaService.CommonSpec, "{}")
	checkScheduling(t, "FE", spec.FeSpec.CommonSpec, "{}")
	for _, group := range spec.ComputeGroups {
		checkScheduling(t, group.UniqueId, group.CommonSpec, "{}")
	}
}

func TestDisaggregatedScheduling(t *testing.T) {
	spec := renderDisaggregated(t, `
msSpec:
  nodeSelector: {pool: meta}
  tolerations: [{key: ms, operator: Exists}]
  affinity: {nodeAffinity: {}}
feSpec:
  nodeSelector: {pool: front}
  tolerations: [{key: fe, operator: Exists}]
  affinity: {podAntiAffinity: {}}
computeSpec:
  nodeSelector: {pool: shared, disk: ssd}
  tolerations: [{key: compute, operator: Exists}]
  affinity: {podAffinity: {}}
computeGroupNames: [dedicated, cleared, partial, inherited]
computeGroupOverrides:
  dedicated:
    nodeSelector: {pool: fast}
    tolerations: [{key: fast, operator: Exists}]
    affinity: {nodeAffinity: {}}
  cleared:
    nodeSelector: {}
    tolerations: []
    affinity: {}
  partial:
    nodeSelector: {}
`)
	checkScheduling(t, "MS", spec.MetaService.CommonSpec,
		"{nodeSelector: {pool: meta}, tolerations: [{key: ms, operator: Exists}], affinity: {nodeAffinity: {}}}")
	checkScheduling(t, "FE", spec.FeSpec.CommonSpec,
		"{nodeSelector: {pool: front}, tolerations: [{key: fe, operator: Exists}], affinity: {podAntiAffinity: {}}}")
	want := map[string]string{
		"dedicated": "{nodeSelector: {pool: fast}, tolerations: [{key: fast, operator: Exists}], affinity: {nodeAffinity: {}}}",
		"cleared":   "{}",
		"partial":   "{tolerations: [{key: compute, operator: Exists}], affinity: {podAffinity: {}}}",
		"inherited": "{nodeSelector: {pool: shared, disk: ssd}, tolerations: [{key: compute, operator: Exists}], affinity: {podAffinity: {}}}",
	}
	for _, group := range spec.ComputeGroups {
		expected, ok := want[group.UniqueId]
		if !ok {
			t.Fatalf("unexpected compute group %q", group.UniqueId)
		}
		checkScheduling(t, group.UniqueId, group.CommonSpec, expected)
		delete(want, group.UniqueId)
	}
	if len(want) != 0 {
		t.Errorf("missing compute groups: %v", want)
	}
}

func TestDisaggregatedClusterLabels(t *testing.T) {
	if got := renderDisaggregatedCluster(t, "").Labels; got != nil {
		t.Fatalf("default cluster labels must be omitted, got %v", got)
	}
	cluster := renderDisaggregatedCluster(t, `
Labels: {team: platform, example.com/cost: "123"}
feSpec:
  labels: {team: frontend}
`)
	want := map[string]string{"team": "platform", "example.com/cost": "123"}
	if !reflect.DeepEqual(cluster.Labels, want) {
		t.Errorf("cluster labels = %v, want %v", cluster.Labels, want)
	}
	if got := cluster.Spec.FeSpec.Labels; !reflect.DeepEqual(got, map[string]string{"team": "frontend"}) {
		t.Errorf("unexpected FE Pod labels: %v", got)
	}
	if cluster.Spec.MetaService.Labels != nil {
		t.Error("cluster labels leaked into MS Pod labels")
	}
	for _, group := range cluster.Spec.ComputeGroups {
		if group.Labels != nil {
			t.Errorf("cluster labels leaked into %s Pod labels", group.UniqueId)
		}
	}
}

func TestDisaggregatedPodLabels(t *testing.T) {
	defaults := renderDisaggregated(t, "")
	if defaults.MetaService.Labels != nil || defaults.FeSpec.Labels != nil {
		t.Fatal("default MS and FE labels must be omitted")
	}
	for _, g := range defaults.ComputeGroups {
		if g.Labels != nil {
			t.Fatalf("default labels for %s must be omitted", g.UniqueId)
		}
	}
	spec := renderDisaggregated(t, `
msSpec:
  labels: {team: ops}
feSpec:
  labels: {team: frontend}
computeSpec:
  labels: {team: analytics, example.com/cost: "123"}
computeGroupNames: [batch, cleared, shared]
computeGroupOverrides:
  batch:
    labels: {team: offline}
  cleared:
    labels: {}
`)
	if !reflect.DeepEqual(spec.MetaService.Labels, map[string]string{"team": "ops"}) || !reflect.DeepEqual(spec.FeSpec.Labels, map[string]string{"team": "frontend"}) {
		t.Fatalf("MS labels %v, FE labels %v", spec.MetaService.Labels, spec.FeSpec.Labels)
	}
	want := map[string]map[string]string{
		"batch":   {"team": "offline"},
		"cleared": nil,
		"shared":  {"team": "analytics", "example.com/cost": "123"},
	}
	for _, g := range spec.ComputeGroups {
		if expected, ok := want[g.UniqueId]; !ok || !reflect.DeepEqual(g.Labels, expected) {
			t.Errorf("group %s labels %v, want %v", g.UniqueId, g.Labels, expected)
		}
		delete(want, g.UniqueId)
	}
	if len(want) > 0 {
		t.Errorf("missing groups %v", want)
	}
}

func TestPriorityClassName(t *testing.T) {
	data := renderTemplate(t, "doris", "templates/doriscluster.yaml", `
dorisCluster: {enabledCn: true, enabledBroker: true}
feSpec: {priorityClassName: high}
beSpec: {priorityClassName: normal}
cnSpec: {priorityClassName: batch}
brokerSpec: {priorityClassName: ingest}
`)
	var d dorisv1.DorisCluster
	if err := yaml.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	got := []string{d.Spec.FeSpec.PriorityClassName, d.Spec.BeSpec.PriorityClassName, d.Spec.CnSpec.PriorityClassName, d.Spec.BrokerSpec.PriorityClassName}
	if !reflect.DeepEqual(got, []string{"high", "normal", "batch", "ingest"}) {
		t.Fatalf("unexpected priorities: %v", got)
	}
	dc := renderDisaggregated(t, `
msSpec: {priorityClassName: meta}
feSpec: {priorityClassName: front}
computeSpec: {priorityClassName: shared}
computeGroupNames: [one, two, three]
computeGroupOverrides:
  two: {priorityClassName: dedicated}
  three: {priorityClassName: ""}
`)
	got = []string{dc.MetaService.PriorityClassName, dc.FeSpec.PriorityClassName}
	for _, g := range dc.ComputeGroups {
		got = append(got, g.PriorityClassName)
	}
	if !reflect.DeepEqual(got, []string{"meta", "front", "shared", "dedicated", ""}) {
		t.Fatalf("unexpected priorities: %v", got)
	}
}

func TestHelmConfigRestart(t *testing.T) {
	for values, enabled := range map[string]bool{"": false, "dorisCluster: {enableRestartWhenConfigChange: true}": true} {
		data := renderTemplate(t, "doris", "templates/doriscluster.yaml", values)
		var cluster dorisv1.DorisCluster
		if err := yaml.Unmarshal(data, &cluster); err != nil {
			t.Fatal(err)
		}
		if cluster.Spec.EnableRestartWhenConfigChange != enabled {
			t.Fatalf("config restart enabled: want %v", enabled)
		}
	}
}

func TestDefaultChartsLeaveAffinitySwitchToCRD(t *testing.T) {
	for chart, manifest := range map[string]string{"doris": "doriscluster", "doris-disaggregated": "dorisdisaggregatedcluster"} {
		out := renderTemplate(t, chart, "templates/"+manifest+".yaml", "")
		if bytes.Contains(out, []byte("enableDefaultAffinity:")) {
			t.Fatalf("%s emits a new field even for unchanged defaults", chart)
		}
	}
}

func TestEnableDefaultAffinity(t *testing.T) {
	data := renderTemplate(t, "doris", "templates/doriscluster.yaml", `
dorisCluster: {enabledCn: true, enabledBroker: true}
feSpec: {enableDefaultAffinity: false}
beSpec: {enableDefaultAffinity: false, affinity: {nodeAffinity: {}}}
cnSpec: {enableDefaultAffinity: true}
brokerSpec: {enableDefaultAffinity: false}
`)
	var cluster dorisv1.DorisCluster
	if err := yaml.Unmarshal(data, &cluster); err != nil {
		t.Fatal(err)
	}
	d := cluster.Spec
	check := func(name string, got *bool, want bool) {
		t.Helper()
		if got == nil || *got != want {
			t.Fatalf("%s should set enableDefaultAffinity to %t", name, want)
		}
	}
	check("FE", d.FeSpec.EnableDefaultAffinity, false)
	check("BE", d.BeSpec.EnableDefaultAffinity, false)
	check("CN", d.CnSpec.EnableDefaultAffinity, true)
	check("Broker", d.BrokerSpec.EnableDefaultAffinity, false)
	if d.BeSpec.Affinity == nil || d.BeSpec.Affinity.NodeAffinity == nil {
		t.Fatal("user affinity lost")
	}
	for _, enabled := range []string{"true", "false"} {
		dc := renderDisaggregated(t, `
msSpec: {enableDefaultAffinity: false}
feSpec: {enableDefaultAffinity: false}
computeSpec: {enableDefaultAffinity: `+enabled+`}
computeGroupNames: [inherit, disable, enable]
computeGroupOverrides:
  disable: {enableDefaultAffinity: false}
  enable: {enableDefaultAffinity: true}
`)
		check("meta service", dc.MetaService.EnableDefaultAffinity, false)
		check("disaggregated FE", dc.FeSpec.EnableDefaultAffinity, false)
		check("inherit", dc.ComputeGroups[0].EnableDefaultAffinity, enabled == "true")
		check("disable", dc.ComputeGroups[1].EnableDefaultAffinity, false)
		check("enable", dc.ComputeGroups[2].EnableDefaultAffinity, true)
	}
}
