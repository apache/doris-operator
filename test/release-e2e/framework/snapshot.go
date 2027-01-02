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
	"encoding/json"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Snapshot holds the identities of the objects that must survive a step.
type Snapshot struct {
	Pods          map[string]types.UID
	Restarts      map[string]int32
	Volumes       map[string]types.UID
	LoadBalancers map[string]string
}

// Changes lists the differences between two snapshots, as namespace/name.
type Changes struct {
	Added         []string
	Removed       []string
	Replaced      []string
	Restarted     []string
	Volumes       []string
	LoadBalancers []string
}

// shortLived tells whether a Pod comes and goes without a change of the cluster:
// the load of a test, or a Pod that the Operator starts to look into an image.
func shortLived(pod *corev1.Pod) bool {
	return pod.Labels[loadLabel] != "" || strings.HasPrefix(pod.Name, "doris-image-user-")
}

// Snapshot records the Pods, volumes and load balancers of the namespaces.
func (f *Framework) Snapshot(ctx context.Context, namespaces ...string) Snapshot {
	GinkgoHelper()
	s := Snapshot{Pods: map[string]types.UID{}, Restarts: map[string]int32{}, Volumes: map[string]types.UID{}, LoadBalancers: map[string]string{}}
	for _, namespace := range namespaces {
		pods := &corev1.PodList{}
		Expect(f.Client.List(ctx, pods, client.InNamespace(namespace))).To(Succeed())
		for _, pod := range pods.Items {
			if shortLived(&pod) {
				continue
			}
			name := namespace + "/" + pod.Name
			s.Pods[name] = pod.UID
			for _, status := range pod.Status.ContainerStatuses {
				s.Restarts[name] += status.RestartCount
			}
		}
		claims := &corev1.PersistentVolumeClaimList{}
		Expect(f.Client.List(ctx, claims, client.InNamespace(namespace))).To(Succeed())
		for _, claim := range claims.Items {
			s.Volumes[namespace+"/"+claim.Name] = claim.UID
		}
		services := &corev1.ServiceList{}
		Expect(f.Client.List(ctx, services, client.InNamespace(namespace))).To(Succeed())
		for _, service := range services.Items {
			if ingress := service.Status.LoadBalancer.Ingress; len(ingress) > 0 {
				s.LoadBalancers[namespace+"/"+service.Name] = ingress[0].Hostname + ingress[0].IP
			}
		}
	}
	return s
}

// Compare returns what changed from s to later. Volumes that were added do not
// count, volumes that were replaced or deleted do.
func (s Snapshot) Compare(later Snapshot) Changes {
	var c Changes
	for name, uid := range s.Pods {
		switch now, ok := later.Pods[name]; {
		case !ok:
			c.Removed = append(c.Removed, name)
		case now != uid:
			c.Replaced = append(c.Replaced, name)
		case later.Restarts[name] != s.Restarts[name]:
			c.Restarted = append(c.Restarted, name)
		}
	}
	for name := range later.Pods {
		if _, ok := s.Pods[name]; !ok {
			c.Added = append(c.Added, name)
		}
	}
	for name, uid := range s.Volumes {
		if later.Volumes[name] != uid {
			c.Volumes = append(c.Volumes, name)
		}
	}
	for name, address := range s.LoadBalancers {
		if later.LoadBalancers[name] != address {
			c.LoadBalancers = append(c.LoadBalancers, name)
		}
	}
	for _, names := range [][]string{c.Added, c.Removed, c.Replaced, c.Restarted, c.Volumes, c.LoadBalancers} {
		sort.Strings(names)
	}
	return c
}

// ExpectUntouched checks that no Pod was replaced, removed or restarted, and
// that the volumes and load balancers are the same. Only the added Pods may be new.
func (s Snapshot) ExpectUntouched(later Snapshot, added ...string) {
	GinkgoHelper()
	c := s.Compare(later)
	Expect(c.Added).To(ConsistOf(added), "new Pods")
	c.Added = nil
	Expect(c).To(Equal(Changes{}), "objects that changed")
}

// Definitions returns what an Operator writes for a cluster: the cluster itself
// with its status, and the labels, annotations, owners and specifications of its
// StatefulSets and Services.
func (f *Framework) Definitions(ctx context.Context, t Target) map[string]string {
	GinkgoHelper()
	version, err := f.Kubectl(ctx, "-n", t.Namespace, "get", t.Resource, t.Name, "-o", "jsonpath={.metadata.resourceVersion}")
	Expect(err).NotTo(HaveOccurred())
	found := map[string]string{t.Resource + " " + t.Name: version}
	add := func(kind string, object client.Object, spec any) {
		text, err := json.Marshal([]any{object.GetLabels(), object.GetAnnotations(), object.GetOwnerReferences(), spec})
		Expect(err).NotTo(HaveOccurred())
		found[kind+" "+object.GetName()] = string(text)
	}
	sets := &appsv1.StatefulSetList{}
	Expect(f.Client.List(ctx, sets, client.InNamespace(t.Namespace))).To(Succeed())
	for _, set := range sets.Items {
		add("StatefulSet", &set, set.Spec)
	}
	services := &corev1.ServiceList{}
	Expect(f.Client.List(ctx, services, client.InNamespace(t.Namespace))).To(Succeed())
	for _, service := range services.Items {
		add("Service", &service, service.Spec)
	}
	return found
}
