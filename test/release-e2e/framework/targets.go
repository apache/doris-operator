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
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
)

// Target is a cluster of either kind that a test works on.
type Target struct {
	Namespace string
	Name      string
	// Resource is the kind of the cluster as kubectl names it.
	Resource string
	SQL      Endpoint
	// Service is what clients of the cluster connect to.
	Service string
	// Tables says how to create tables. It selects a compute group and has no
	// replicas if the cluster has separate storage.
	Tables Tables
}

// ClusterTarget describes a DorisCluster.
func ClusterTarget(namespace, name string) Target {
	return Target{Namespace: namespace, Name: name, Resource: "dorisclusters.doris.selectdb.com", SQL: ClusterEndpoint(namespace, name), Service: name + "-fe-service", Tables: Tables{Rows: 1000000, Replicas: 3}}
}

// DisaggregatedTarget describes a DorisDisaggregatedCluster and the compute
// group that the test uses.
func DisaggregatedTarget(namespace, name, group string) Target {
	return Target{Namespace: namespace, Name: name, Resource: "dorisdisaggregatedclusters.disaggregated.cluster.doris.com", SQL: DisaggregatedEndpoint(namespace, name), Service: name + "-fe", Tables: Tables{Rows: 1000000, Session: "USE @" + group + ";"}}
}

// Annotate changes annotations of a cluster, given as "key=value" or "key-".
func (f *Framework) Annotate(ctx context.Context, t Target, annotations ...string) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, append([]string{"-n", t.Namespace, "annotate", "--overwrite", t.Resource, t.Name}, annotations...)...)
	Expect(err).NotTo(HaveOccurred())
}

// Targets finds the clusters of namespaces that somebody else set up.
func (f *Framework) Targets(ctx context.Context, namespaces ...string) []Target {
	GinkgoHelper()
	var targets []Target
	for _, namespace := range namespaces {
		clusters := &dorisv1.DorisClusterList{}
		Expect(f.Client.List(ctx, clusters, client.InNamespace(namespace))).To(Succeed())
		for _, c := range clusters.Items {
			targets = append(targets, ClusterTarget(namespace, c.Name))
		}
		disaggregated := &dv1.DorisDisaggregatedClusterList{}
		Expect(f.Client.List(ctx, disaggregated, client.InNamespace(namespace))).To(Succeed())
		for _, c := range disaggregated.Items {
			Expect(c.Spec.ComputeGroups).NotTo(BeEmpty())
			targets = append(targets, DisaggregatedTarget(namespace, c.Name, c.Spec.ComputeGroups[0].UniqueId))
		}
	}
	Expect(targets).NotTo(BeEmpty(), "clusters in %v", namespaces)
	return targets
}

// wanted returns how many FEs and how many other nodes the StatefulSets of a
// cluster ask for.
func (f *Framework) wanted(ctx context.Context, t Target) (frontends, backends int, err error) {
	sets := &appsv1.StatefulSetList{}
	if err := f.Client.List(ctx, sets, client.InNamespace(t.Namespace)); err != nil {
		return 0, 0, err
	}
	for _, set := range sets.Items {
		component, ok := strings.CutPrefix(set.Name, t.Name+"-")
		if !ok || set.Spec.Replicas == nil {
			continue
		}
		switch component {
		case "fe":
			frontends = int(*set.Spec.Replicas)
		case "ms", "broker":
		default:
			backends += int(*set.Spec.Replicas)
		}
	}
	return frontends, backends, nil
}

// WaitServing waits until the Pods of the clusters are ready and Doris reports
// every node alive. It does not look at conditions, so it also works while an
// older Operator is in charge.
func (f *Framework) WaitServing(ctx context.Context, timeout time.Duration, targets ...Target) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		var missing []string
		for _, t := range targets {
			pending, err := f.workloadsPending(ctx, t.Namespace)
			if err != nil {
				return nil, err
			}
			missing = append(missing, pending...)
			frontends, backends, err := f.wanted(ctx, t)
			if err != nil {
				return nil, err
			}
			have, err := f.alive(ctx, t.SQL)
			if want := (population{frontends, frontends, backends, backends}); err != nil || have != want {
				missing = append(missing, fmt.Sprintf("%s: have %s, want %s, %v", t.Name, have, want, err))
			}
		}
		return missing, nil
	}).WithTimeout(timeout).WithPolling(poll).Should(BeEmpty(), "every node of the clusters")
}

// StartLoads reads from and writes to the clusters, through their Services and
// also through their load balancers if they have any.
func (f *Framework) StartLoads(ctx context.Context, targets ...Target) []*Load {
	GinkgoHelper()
	var loads []*Load
	for _, t := range targets {
		loads = append(loads, f.StartLoad(ctx, t.Namespace, "load", t.SQL, LoadOptions{Session: t.Tables.Session}))
		service := &corev1.Service{}
		Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Service}, service)).To(Succeed())
		if service.Spec.Type == corev1.ServiceTypeLoadBalancer {
			loads = append(loads, f.StartLoad(ctx, t.Namespace, "load-balanced", t.SQL, LoadOptions{Session: t.Tables.Session, Table: "rt.balanced", Host: f.LoadBalancer(ctx, t.Namespace, t.Service)}))
		}
	}
	return loads
}
