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
	"fmt"
	"sort"
	"strings"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dd "github.com/apache/doris-operator/api/disaggregated/v1"
	dc "github.com/apache/doris-operator/api/doris/v1"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
)

// missingAPIs lists every required API resource that the server does not
// serve, in a fixed order, so one run shows all of them.
func missingAPIs(d discovery.ServerResourcesInterface, required map[string][]string) []string {
	gvs := make([]string, 0, len(required))
	for gv := range required {
		gvs = append(gvs, gv)
	}
	sort.Strings(gvs)
	var missing []string
	for _, gv := range gvs {
		list, err := d.ServerResourcesForGroupVersion(gv)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s (discovery: %v)", gv, err))
			continue
		}
		available := map[string]bool{}
		for _, v := range list.APIResources {
			available[v.Name] = true
		}
		names := append([]string(nil), required[gv]...)
		sort.Strings(names)
		for i, name := range names {
			if !available[name] && (i == 0 || names[i-1] != name) {
				missing = append(missing, gv+"/"+name)
			}
		}
	}
	return missing
}

func (r *report) checkElasticity(obj *unstructured.Unstructured, d discovery.ServerResourcesInterface) {
	check := func(key string, p *api.Policy, legacy bool) {
		if p == nil {
			return
		}
		field := "elasticity " + key
		if legacy {
			r.add(blocked, field, "remove autoScalingPolicy before enabling elasticity")
			return
		}
		if err := scaling.Validate(p, key, obj.GetName(), ""); err != nil {
			r.add(blocked, field, "%v", err)
			return
		}
		required := map[string][]string{api.GroupVersion.String(): {"dorisscaletargets/scale", "dorisscaletargets/status"}, "autoscaling/v2": {"horizontalpodautoscalers"}}
		for _, m := range p.Metrics {
			switch {
			case m.External != nil:
				required["external.metrics.k8s.io/v1beta1"] = append(required["external.metrics.k8s.io/v1beta1"], m.External.Metric.Name)
			case m.Object != nil:
				required["custom.metrics.k8s.io/v1beta1"] = append(required["custom.metrics.k8s.io/v1beta1"], "services/"+m.Object.Metric.Name)
			case m.Pods != nil:
				required["custom.metrics.k8s.io/v1beta1"] = append(required["custom.metrics.k8s.io/v1beta1"], "pods/"+m.Pods.Metric.Name)
			default:
				required["metrics.k8s.io/v1beta1"] = []string{"pods"}
			}
		}
		if p.Warmup != nil && p.Warmup.VerifyPerformance {
			required["external.metrics.k8s.io/v1beta1"] = append(required["external.metrics.k8s.io/v1beta1"], "doris_compute_group_performance_verified")
		}
		if missing := missingAPIs(d, required); len(missing) > 0 {
			r.add(blocked, field, "missing APIs: %s", strings.Join(missing, "; "))
			return
		}
		r.add(passed, field, "policy and scale APIs available. Membership and live samples are checked by the controller")
	}
	switch obj.GetKind() {
	case "DorisCluster":
		var c dc.DorisCluster
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &c); err == nil && c.Spec.CnSpec != nil {
			check("cn", c.Spec.CnSpec.Elasticity, c.Spec.CnSpec.AutoScalingPolicy != nil)
		}
	case "DorisDisaggregatedCluster":
		var c dd.DorisDisaggregatedCluster
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &c); err == nil {
			for _, g := range c.Spec.ComputeGroups {
				check(fmt.Sprintf("cg/%s", g.UniqueId), g.Elasticity, false)
			}
		}
	}
}
