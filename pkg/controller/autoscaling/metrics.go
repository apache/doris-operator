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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// errNoSamples is a metrics API answer without any series.
var errNoSamples = errors.New("no metric samples")

// A recommendation can survive its samples. Independently read the metrics
// API before each step. No stabilization, rates or recommendations live here.
type metricReader struct {
	host   string
	client *http.Client
}

type sample struct {
	Metadata        metav1.ObjectMeta    `json:"metadata"`
	DescribedObject core.ObjectReference `json:"describedObject"`
	Timestamp       metav1.Time          `json:"timestamp"`
	Value           *resource.Quantity   `json:"value"`
	Containers      []struct {
		Name  string            `json:"name"`
		Usage core.ResourceList `json:"usage"`
	} `json:"containers"`
}

func (r metricReader) read(ctx context.Context, path string, q url.Values) ([]sample, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.host+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// An adapter does not list a metric while it has no series at all.
		return nil, fmt.Errorf("%w (metrics API %s: %s)", errNoSamples, path, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics API %s: %s", path, resp.Status)
	}
	var out struct {
		Items []sample `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Items) == 0 {
		return nil, errNoSamples
	}
	return out.Items, nil
}

func (p *Pool) verifyMetrics(ctx context.Context, to int32) error {
	n := p.Status.CommittedReplicas
	if n == 0 {
		n = *p.STS.Spec.Replicas
	}
	up := to > n
	var failures []error
	var timestamp time.Time
	supported := false
	for _, m := range p.Policy.Metrics {
		ratio, ts, err := p.measure(ctx, m)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if timestamp.IsZero() || ts.Before(timestamp) {
			timestamp = ts
		}
		if up {
			supported = supported || ratio > 1 || n < p.Policy.MinReplicas
		} else {
			if ratio*float64(n) > float64(to) {
				return unsupportedStep("fresh demand exceeds remaining capacity")
			}
			supported = true
		}
	}
	if len(failures) > 0 && (!up || !supported) {
		return joinErrors("WaitingForMetrics", failures)
	}
	if !supported {
		return unsupportedStep("fresh samples do not support this step")
	}
	stamp := metav1.NewTime(timestamp)
	p.Status.LastSample = &stamp
	return nil
}

// unsupportedStep reports fresh samples that do not support the step the HPA
// recommends.
type unsupportedStep string

func (e unsupportedStep) Error() string { return string(e) }

// hpaHolds returns the HPA's own reason when it keeps a recommendation on
// purpose, because of its stabilization window or a rate policy, or "" when it
// does not say so. While the HPA holds a recommendation, fresh samples may not
// support it yet; that is a normal wait, not a disagreement.
func (p *Pool) hpaHolds(ctx context.Context) string {
	if p.Status.HPAName == "" {
		return ""
	}
	var h v2.HorizontalPodAutoscaler
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.STS.Namespace, Name: p.Status.HPAName}, &h); err != nil {
		return ""
	}
	for _, c := range h.Status.Conditions {
		if c.Status != core.ConditionTrue {
			continue
		}
		if c.Type == v2.AbleToScale && (c.Reason == "ScaleDownStabilized" || c.Reason == "ScaleUpStabilized") ||
			c.Type == v2.ScalingLimited && (c.Reason == "ScaleUpLimit" || c.Reason == "ScaleDownLimit") {
			return c.Reason + ": " + c.Message
		}
	}
	return ""
}

// restartableInitContainers returns the sidecars of a Pod: init containers
// that keep running beside its main containers.
func restartableInitContainers(pod *core.Pod) []core.Container {
	var out []core.Container
	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == core.ContainerRestartPolicyAlways {
			out = append(out, c)
		}
	}
	return out
}

func (p *Pool) measure(ctx context.Context, m v2.MetricSpec) (float64, time.Time, error) {
	ns := p.STS.Namespace
	base := "/namespaces/" + ns + "/"
	query := url.Values{}
	var id *v2.MetricIdentifier
	var t v2.MetricTarget
	var name core.ResourceName
	var container, path string
	switch {
	case m.Resource != nil:
		name, t = m.Resource.Name, m.Resource.Target
	case m.ContainerResource != nil:
		name, container, t = m.ContainerResource.Name, m.ContainerResource.Container, m.ContainerResource.Target
	case m.External != nil:
		id, t = &m.External.Metric, m.External.Target
		path = "/apis/external.metrics.k8s.io/v1beta1" + base + id.Name
	case m.Pods != nil:
		id, t = &m.Pods.Metric, m.Pods.Target
		path = "/apis/custom.metrics.k8s.io/v1beta1" + base + "pods/*/" + id.Name
	case m.Object != nil:
		id, t = &m.Object.Metric, m.Object.Target
		path = "/apis/custom.metrics.k8s.io/v1beta1" + base + "services/" + m.Object.DescribedObject.Name + "/" + id.Name
	}
	if name != "" {
		path = "/apis/metrics.k8s.io/v1beta1" + base + "pods"
	}
	if name != "" || m.Pods != nil {
		query.Set("labelSelector", p.Selector.String())
	}
	if id != nil && id.Selector != nil {
		selector, err := metav1.LabelSelectorAsSelector(id.Selector)
		if err != nil {
			return 0, time.Time{}, err
		}
		key := "metricLabelSelector"
		if m.External != nil {
			key = "labelSelector"
		}
		query.Set(key, selector.String())
	}
	samples, err := p.engine.metrics.read(ctx, path, query)
	if err != nil {
		return 0, time.Time{}, err
	}
	n := len(p.Pods)
	expected := n
	if m.External != nil || m.Object != nil {
		expected = 1
	}
	if n == 0 || len(samples) != expected {
		return 0, time.Time{}, errors.New("metric samples missing or duplicated")
	}
	var total, requests float64
	var oldest time.Time
	seen := map[string]bool{}
	for _, s := range samples {
		ts := s.Timestamp.Time
		if ts.After(p.now.Add(5*time.Second)) || p.now.Sub(ts) > 90*time.Second {
			return 0, time.Time{}, fmt.Errorf("metric sample from %s is stale or in the future", ts.UTC().Format(time.RFC3339))
		}
		if p.Status.SampleAfter != nil && !ts.After(p.Status.SampleAfter.Time) {
			// The policy, the HPA or the workload changed at SampleAfter.
			return 0, time.Time{}, Wait("WaitingForMetrics", fmt.Errorf("waiting for metric samples newer than %s", p.Status.SampleAfter.UTC().Format(time.RFC3339)))
		}
		if oldest.IsZero() || ts.Before(oldest) {
			oldest = ts
		}
		if m.Object != nil && (s.DescribedObject.Name != m.Object.DescribedObject.Name || s.DescribedObject.Namespace != ns || s.DescribedObject.Kind != "Service") {
			return 0, oldest, errors.New("wrong metric object")
		}
		if m.External != nil || m.Object != nil || m.Pods != nil {
			if s.Value == nil || s.Value.Sign() < 0 {
				return 0, oldest, errors.New("invalid metric value")
			}
			total += s.Value.AsApproximateFloat64()
			if m.Pods == nil {
				continue
			}
			if s.DescribedObject.Kind != "Pod" || s.DescribedObject.Namespace != ns {
				return 0, oldest, errors.New("wrong pod metric object")
			}
			s.Metadata.Name = s.DescribedObject.Name
		}
		pod := p.Pods[s.Metadata.Name]
		if pod == nil || seen[pod.Name] || s.Metadata.Namespace != "" && s.Metadata.Namespace != ns || pod.Status.StartTime == nil || !ts.After(pod.Status.StartTime.Time) {
			return 0, oldest, errors.New("duplicate, stale or foreign pod sample")
		}
		seen[pod.Name] = true
		if m.Pods != nil {
			continue
		}
		containers := pod.Spec.Containers
		if container == "" {
			// Like the HPA, a whole-Pod Resource metric also counts the usage
			// and requests of restartable init containers (sidecars), such as
			// the Workload Group CPU helper.
			containers = append(append([]core.Container{}, containers...), restartableInitContainers(pod)...)
		}
		for _, c := range containers {
			if container != "" && c.Name != container {
				continue
			}
			req := c.Resources.Requests[name]
			requests += req.AsApproximateFloat64()
			found := false
			for _, usage := range s.Containers {
				if usage.Name != c.Name {
					continue
				}
				q, ok := usage.Usage[name]
				if !ok || q.Sign() < 0 || found {
					return 0, oldest, errors.New("invalid container usage")
				}
				total += q.AsApproximateFloat64()
				found = true
			}
			if !found {
				return 0, oldest, errors.New("missing container usage")
			}
		}
	}
	var target float64
	switch t.Type {
	case v2.AverageValueMetricType:
		target = float64(n) * t.AverageValue.AsApproximateFloat64()
	case v2.ValueMetricType:
		target = t.Value.AsApproximateFloat64()
	case v2.UtilizationMetricType:
		target = requests * float64(*t.AverageUtilization) / 100
	}
	if target <= 0 {
		return 0, oldest, errors.New("missing requests or invalid target")
	}
	return total / target, oldest, nil
}
