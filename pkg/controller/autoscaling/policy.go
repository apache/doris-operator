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

package autoscaling

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var identifier = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{0,127}$")
var metricName = regexp.MustCompile("^[a-zA-Z_:][a-zA-Z0-9_:.-]*$")

func mode(p *api.Policy) string {
	if p == nil {
		return ""
	}
	if p.Mode == "" {
		return api.Observe
	}
	return p.Mode
}

func cooldown(p *api.Policy, key string) time.Duration {
	if p.Cooldown != nil {
		return p.Cooldown.Duration
	}
	if key == "cn" {
		return 5 * time.Minute
	}
	return 15 * time.Minute
}

// Validate is shared with dorisctl. Runtime checks also validate the live
// container requests, selector, owner and registered members.
func Validate(p *api.Policy, key, cluster, groupID string) error {
	if p == nil {
		return nil
	}
	switch mode(p) {
	case api.Observe, api.Auto, api.Paused:
	default:
		return fmt.Errorf("invalid mode %q", p.Mode)
	}
	if p.MinReplicas < 1 || p.MaxReplicas < p.MinReplicas {
		return fmt.Errorf("expected 1 <= minReplicas <= maxReplicas")
	}
	if cooldown(p, key) < 0 {
		return fmt.Errorf("cooldown must be nonnegative")
	}
	if w := p.Warmup; w != nil {
		if key == "cn" {
			return fmt.Errorf("warmup is only supported for compute groups")
		}
		switch w.Mode {
		case "", "FollowDoris", "Explicit", "Disabled":
		default:
			return fmt.Errorf("invalid warmup.mode")
		}
		switch {
		case w.Mode == "Explicit" && len(w.Tables) == 0:
			return fmt.Errorf("warmup.mode Explicit needs at least one warmup.tables entry")
		case w.Mode != "Explicit" && len(w.Tables) > 0:
			return fmt.Errorf("warmup.tables is only used with warmup.mode Explicit")
		case len(w.Tables) > 32:
			return fmt.Errorf("warmup.tables has %d entries; at most 32 are allowed", len(w.Tables))
		case w.Mode == "Disabled" && w.VerifyPerformance:
			return fmt.Errorf("warmup.verifyPerformance needs warmup.mode FollowDoris or Explicit")
		}
		seen := map[api.Table]int{}
		for i, t := range w.Tables {
			if first, ok := seen[t]; ok {
				return fmt.Errorf("warmup.tables[%d] repeats warmup.tables[%d]", i, first)
			}
			for _, f := range []struct{ field, name string }{{"database", t.Database}, {"table", t.Table}, {"partition", t.Partition}} {
				if (f.name != "" || f.field != "partition") && !identifier.MatchString(f.name) {
					return fmt.Errorf("warmup.tables[%d].%s %q is not a plain identifier: use letters, digits and _, start with a letter or _, at most 128 characters", i, f.field, f.name)
				}
			}
			seen[t] = i
		}
	}
	if len(p.Metrics) == 0 {
		return fmt.Errorf("metrics must be nonempty")
	}
	for i, m := range p.Metrics {
		if err := validateMetric(m, key, cluster, groupID); err != nil {
			return fmt.Errorf("metrics[%d]: %w", i, err)
		}
	}
	if b := p.Behavior; b != nil {
		for _, r := range []*v2.HPAScalingRules{b.ScaleUp, b.ScaleDown} {
			if r == nil {
				continue
			}
			if n := ptr.Deref(r.StabilizationWindowSeconds, 0); n < 0 || n > 3600 {
				return fmt.Errorf("behavior stabilizationWindowSeconds must be in [0,3600]")
			}
			switch ptr.Deref(r.SelectPolicy, v2.MaxChangePolicySelect) {
			case v2.MaxChangePolicySelect, v2.MinChangePolicySelect, v2.DisabledPolicySelect:
			default:
				return fmt.Errorf("invalid behavior selectPolicy")
			}
			for _, rule := range r.Policies {
				if rule.Value <= 0 || rule.PeriodSeconds < 1 || rule.PeriodSeconds > 1800 || rule.Type != v2.PodsScalingPolicy && rule.Type != v2.PercentScalingPolicy {
					return fmt.Errorf("invalid behavior policy type, value or periodSeconds")
				}
			}
		}
	}
	return nil
}

func mainContainer(key string) string {
	if key == "cn" {
		return "cn"
	}
	return "compute"
}

func validateMetric(m v2.MetricSpec, key, cluster, groupID string) error {
	count := 0
	for _, present := range []bool{m.Resource != nil, m.ContainerResource != nil, m.Pods != nil, m.Object != nil, m.External != nil} {
		if present {
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("expected exactly one metric source")
	}
	var t v2.MetricTarget
	var id *v2.MetricIdentifier
	var resource core.ResourceName
	switch {
	case m.Type == v2.ResourceMetricSourceType && m.Resource != nil:
		t, resource = m.Resource.Target, m.Resource.Name
	case m.Type == v2.ContainerResourceMetricSourceType && m.ContainerResource != nil:
		if m.ContainerResource.Container != mainContainer(key) {
			return fmt.Errorf("container must be %s", mainContainer(key))
		}
		t, resource = m.ContainerResource.Target, m.ContainerResource.Name
	case m.Type == v2.PodsMetricSourceType && m.Pods != nil:
		t, id = m.Pods.Target, &m.Pods.Metric
	case m.Type == v2.ObjectMetricSourceType && m.Object != nil:
		ref := m.Object.DescribedObject
		if ref.APIVersion != "v1" || ref.Kind != "Service" || ref.Name == "" {
			return fmt.Errorf("object must describe this pool's Service")
		}
		t, id = m.Object.Target, &m.Object.Metric
	case m.Type == v2.ExternalMetricSourceType && m.External != nil:
		t, id = m.External.Target, &m.External.Metric
		if id.Selector == nil {
			return fmt.Errorf("external metric requires cluster and pool labels")
		}
		labels := id.Selector.MatchLabels
		pool := strings.TrimPrefix(key, "cg/")
		if labels["cluster"] != cluster || labels["pool"] != pool && (key == "cn" || labels["compute_group_id"] == "") ||
			labels["compute_group_id"] != "" && (key == "cn" || groupID != "" && labels["compute_group_id"] != groupID) ||
			labels["pool"] != "" && labels["pool"] != pool {
			return fmt.Errorf("external selector must identify cluster %q and pool %q", cluster, pool)
		}
	default:
		return fmt.Errorf("type and metric source disagree")
	}
	if id != nil {
		if !metricName.MatchString(id.Name) {
			return fmt.Errorf("invalid metric name")
		}
		if _, err := metav1.LabelSelectorAsSelector(id.Selector); err != nil {
			return err
		}
	} else if resource == "" {
		return fmt.Errorf("resource name required")
	}
	switch t.Type {
	case v2.UtilizationMetricType:
		if resource != "" && ptr.Deref(t.AverageUtilization, 0) > 0 && t.Value == nil && t.AverageValue == nil {
			return nil
		}
	case v2.AverageValueMetricType:
		if t.AverageValue != nil && t.AverageValue.Sign() > 0 && t.Value == nil && t.AverageUtilization == nil {
			return nil
		}
	case v2.ValueMetricType:
		if (m.External != nil || m.Object != nil) && t.Value != nil && t.Value.Sign() > 0 && t.AverageValue == nil && t.AverageUtilization == nil {
			return nil
		}
	}
	return fmt.Errorf("invalid metric target type or value")
}

func enabled(rule *v2.HPAScalingRules) bool {
	return rule == nil || ptr.Deref(rule.SelectPolicy, v2.MaxChangePolicySelect) != v2.DisabledPolicySelect
}

// scaleInAllowed reports whether the policy lets the Operator remove members.
func scaleInAllowed(p *api.Policy) bool {
	return p.ScaleIn.Enabled && (p.Behavior == nil || enabled(p.Behavior.ScaleDown))
}

// replicaCount writes a replica count with the matching noun.
func replicaCount(n int32) string {
	if n == 1 {
		return "1 replica"
	}
	return fmt.Sprintf("%d replicas", n)
}

// scaleInOff names the setting that disables scale-in.
func scaleInOff(p *api.Policy) string {
	if !p.ScaleIn.Enabled {
		return "scaleIn.enabled is false"
	}
	return "behavior.scaleDown.selectPolicy is Disabled"
}

func step(p *api.Policy, n, r int32) int32 {
	if r > n && n < p.MaxReplicas && (p.Behavior == nil || enabled(p.Behavior.ScaleUp)) {
		return n + 1
	}
	if r < n && n > p.MinReplicas && scaleInAllowed(p) {
		return n - 1
	}
	return n
}
