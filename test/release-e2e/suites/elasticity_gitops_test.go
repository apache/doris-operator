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

package suites

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	scaling "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// doNotDisrupt keeps Karpenter from moving a Pod to save money.
const doNotDisrupt = "karpenter.sh/do-not-disrupt"

// elastic is a part of a cluster that the Operator scales: a compute group, or the CNs of a cluster with integrated storage.
type elastic struct {
	cluster  client.Object
	status   func() *scaling.Status // of the cluster, as it was read last
	key      string                 // its name in that status
	workload string                 // its StatefulSet
	target   framework.Target
}

// elasticPolicy lets a part have one or two nodes, by the CPU of its container. The windows are short, so that the tests
// do not wait for long. The cluster needs metrics-server.
func elasticPolicy(mode, container string) *scaling.Policy {
	return &scaling.Policy{
		Mode: mode, MinReplicas: 1, MaxReplicas: 2,
		Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{
			Name: corev1.ResourceCPU, Container: container, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(int32(65))},
		}}},
		Behavior: &autoscalingv2.HorizontalPodAutoscalerBehavior{
			ScaleUp:   &autoscalingv2.HPAScalingRules{StabilizationWindowSeconds: ptr.To(int32(30))},
			ScaleDown: &autoscalingv2.HPAScalingRules{StabilizationWindowSeconds: ptr.To(int32(60))},
		},
		Cooldown: &metav1.Duration{Duration: time.Minute},
		ScaleIn:  scaling.ScaleIn{Enabled: true},
	}
}

// elasticNodes returns what a Pod needs to run on the nodes of ELASTIC_POOL. In a cloud, something like Karpenter starts them.
func elasticNodes() (map[string]string, []corev1.Toleration) {
	if f.ElasticPool == "" {
		return nil, nil
	}
	return map[string]string{"doris-rt/pool": f.ElasticPool},
		[]corev1.Toleration{{Key: "doris-rt/pool", Operator: corev1.TolerationOpEqual, Value: f.ElasticPool, Effect: corev1.TaintEffectNoSchedule}}
}

func (e elastic) node(ordinal int) string { return fmt.Sprintf("%s-%d", e.workload, ordinal) }

func (e elastic) replicas(ctx context.Context) (int32, error) {
	set := &appsv1.StatefulSet{}
	err := f.Client.Get(ctx, client.ObjectKey{Namespace: e.target.Namespace, Name: e.workload}, set)
	return ptr.Deref(set.Spec.Replicas, 0), err
}

// pool returns what the cluster says about the part.
func (e elastic) pool(ctx context.Context) (scaling.PoolStatus, error) {
	if err := f.Client.Get(ctx, client.ObjectKeyFromObject(e.cluster), e.cluster); err != nil || e.status() == nil {
		return scaling.PoolStatus{}, err
	}
	for _, pool := range e.status().Pools {
		if pool.Key == e.key {
			return pool, nil
		}
	}
	return scaling.PoolStatus{}, nil
}

// waitPool waits until the cluster says about the part what the matcher expects.
func (e elastic) waitPool(ctx context.Context, timeout time.Duration, matcher types.GomegaMatcher) scaling.PoolStatus {
	GinkgoHelper()
	var last scaling.PoolStatus
	Eventually(ctx, func() (scaling.PoolStatus, error) {
		now, err := e.pool(ctx)
		last = now
		return now, err
	}).WithTimeout(timeout).WithPolling(2 * time.Second).Should(matcher)
	return last
}

// waitFinished waits until the last step is over, the part has this many nodes and Doris serves.
func (e elastic) waitFinished(ctx context.Context, count int32, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func(g Gomega) {
		now, err := e.pool(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(now.Action).To(BeNil(), "step %+v: %s %s", now.Action, now.Reason, now.Message)
		g.Expect(e.replicas(ctx)).To(Equal(count), "%s: %s %s", now.Phase, now.Reason, now.Message)
	}).WithTimeout(timeout).WithPolling(2 * time.Second).Should(Succeed())
	f.WaitServing(ctx, 3*time.Minute, e.target)
}

// waitSecond waits until the Operator asks for a second node.
func (e elastic) waitSecond(ctx context.Context) {
	GinkgoHelper()
	Eventually(ctx, func() (int32, error) { return e.replicas(ctx) }).WithTimeout(10 * time.Minute).WithPolling(2 * time.Second).Should(Equal(int32(2)))
}

// grow puts load on the first node until the part has two. The load stays until the returned function is called.
func (e elastic) grow(ctx context.Context) (stop func()) {
	GinkgoHelper()
	release := f.Burn(ctx, e.target.Namespace, e.node(0), e.container(), 4, 20*time.Minute)
	e.waitSecond(ctx)
	e.waitFinished(ctx, 2, 15*time.Minute)
	return func() { release(ctx) }
}

func (e elastic) container() string {
	if e.key == "cn" {
		return "cn"
	}
	return "compute"
}

// seconds returns when a Pod reached each step, in seconds after a point in time.
func seconds(pod *corev1.Pod, started time.Time) map[string]int {
	steps := map[string]int{"created": int(pod.CreationTimestamp.Sub(started).Seconds())}
	for _, condition := range pod.Status.Conditions {
		if condition.Status == corev1.ConditionTrue && (condition.Type == corev1.PodScheduled || condition.Type == corev1.PodReady) {
			steps[strings.ToLower(string(condition.Type))] = int(condition.LastTransitionTime.Sub(started).Seconds())
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Running != nil {
			steps["container started"] = int(status.State.Running.StartedAt.Sub(started).Seconds())
		}
	}
	return steps
}

// hold starts a Pod that Karpenter must not move, so that its machine stays: a given one, or a new one of the elastic pool.
func hold(ctx SpecContext, namespace, name, machine, cpu string) *corev1.Pod {
	GinkgoHelper()
	selector, tolerations := elasticNodes()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{doNotDisrupt: "true"}},
		Spec: corev1.PodSpec{
			NodeName: machine, NodeSelector: selector, Tolerations: tolerations, TerminationGracePeriodSeconds: ptr.To(int64(1)),
			Containers: []corev1.Container{{Name: name, Image: f.Image("be", f.DorisVersion), Command: []string{"sleep", "infinity"},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}}},
		},
	}
	Expect(f.Client.Create(ctx, pod)).To(Succeed())
	_, err := f.Kubectl(ctx, "-n", namespace, "wait", "pod/"+name, "--for=condition=Ready", "--timeout=10m")
	Expect(err).NotTo(HaveOccurred())
	return f.Pod(ctx, namespace, name)
}

// waitMachineGone waits until an autoscaler of nodes has removed a machine that the test does not use any more.
func waitMachineGone(ctx context.Context, name string) {
	GinkgoHelper()
	Eventually(ctx, func() error { return f.Client.Get(ctx, client.ObjectKey{Name: name}, &corev1.Node{}) }).
		WithTimeout(10*time.Minute).WithPolling(5*time.Second).Should(Satisfy(apierrors.IsNotFound), "node %s", name)
}

// The compute group "el" grows from one node to two under CPU load and shrinks
// again.
var _ = Describe("elastic compute group", Ordered, Label("elastic"), func() {
	const group = 1 // the index of "el" in the cluster
	var (
		ns      string
		cluster *dv1.DorisDisaggregatedCluster
		el      elastic
		load    *framework.Load
	)

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "elastic", nil)
		store := f.StartStorage(ctx, ns, f.FDBImage)
		cluster = f.CreateDisaggregated(ctx, ns, "ddc", f.DorisVersion, func(ddc *dv1.DorisDisaggregatedCluster) {
			ddc.Spec.FeSpec.Replicas, ddc.Spec.FeSpec.ElectionNumber = ptr.To(int32(1)), ptr.To(int32(1))
			ddc.Spec.ComputeGroups[0].Replicas = ptr.To(int32(1))
			spec := &ddc.Spec.ComputeGroups[group]
			spec.UniqueId = "el"
			// Autoscaling compares the use with the request. It has to be far above what the queries of the test need.
			spec.Requests[corev1.ResourceCPU], spec.Limits[corev1.ResourceCPU] = resource.MustParse("2"), resource.MustParse("2")
			if f.ElasticPool != "" {
				spec.NodeSelector, spec.Tolerations = elasticNodes()
			}
			spec.Annotations = map[string]string{doNotDisrupt: "true"} // Otherwise Karpenter moves the only node to a machine that has room.
			spec.Elasticity = elasticPolicy(scaling.Observe, "compute")
		})
		el = elastic{cluster: cluster, status: func() *scaling.Status { return cluster.Status.Elasticity }, key: "cg/el", workload: "ddc-el", target: framework.DisaggregatedTarget(ns, "ddc", "el")}
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, el.target)
		f.CreateVault(ctx, el.target.SQL, store)
		f.Seed(ctx, el.target.SQL, el.target.Tables)
		load = f.StartLoad(ctx, ns, "load", el.target.SQL, framework.LoadOptions{Session: el.target.Tables.Session, ReadOnly: true, LongQuery: time.Minute})
	}, NodeTimeout(30*time.Minute))

	It("S7-03 first recommends a node and then adds it under load", func(ctx SpecContext) {
		stop := f.Burn(ctx, ns, "ddc-el-0", "compute", 4, 10*time.Minute)
		el.waitPool(ctx, 5*time.Minute, HaveField("RecommendedReplicas", int32(2)))
		Consistently(ctx, func() (int32, error) { return el.replicas(ctx) }).WithTimeout(20*time.Second).WithPolling(2*time.Second).Should(Equal(int32(1)), "Observe only recommends")
		stop(ctx)

		started := time.Now()
		f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[group].Elasticity.Mode = scaling.Auto })
		el.grow(ctx)()
		steps := seconds(f.Pod(ctx, ns, "ddc-el-1"), started)
		steps["balanced"] = int(time.Since(started).Seconds())
		AddReportEntry("seconds after Auto was set", steps)
		load.ExpectNoFailures(ctx, "growing", started)
	}, NodeTimeout(40*time.Minute))

	// keep holds the machine of the second node. S7-07 needs it with its image: a node on a new machine is late enough
	// anyway, because pulling the image takes longer than the other nodes need to learn the new address.
	var held *corev1.Pod
	keep := func(ctx SpecContext) {
		GinkgoHelper()
		if held == nil && f.Provider != framework.ProviderKind {
			held = hold(ctx, ns, "holder", f.Pod(ctx, ns, el.node(1)).Spec.NodeName, "50m")
		}
	}

	It("S7-04 removes the node when the load is gone", func(ctx SpecContext) {
		keep(ctx)
		started := time.Now()
		el.waitFinished(ctx, 1, 20*time.Minute)
		AddReportEntry("seconds to shrink", int(time.Since(started).Seconds()))
		load.ExpectNoFailures(ctx, "shrinking", started)
	}, NodeTimeout(35*time.Minute))

	// Doris up to 4.1.6, and 4.2.0, looks the addresses of other nodes up once a minute (apache/doris#71804 changes that).
	// A node that the Operator adds comes late enough if its machine has to pull the image. A node that Kubernetes
	// starts again on the same machine does not, so replacing it is the strict test.
	mode := func(ctx context.Context, mode string) {
		GinkgoHelper()
		f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[group].Elasticity.Mode = mode })
	}
	// replace deletes the second node and returns how many queries failed in the 75 seconds after it was back.
	replace := func(ctx SpecContext, name string) (failed int) {
		GinkgoHelper()
		pod, away := f.Pod(ctx, ns, el.node(1)), time.Now()
		alive := func() (bool, error) {
			backends, err := f.Backends(ctx, el.target.SQL)
			serves := slices.ContainsFunc(backends, func(b framework.Backend) bool { return b.Name == pod.Name && b.Alive })
			if !serves {
				away = time.Now()
			}
			return serves, err
		}
		Expect(f.Client.Delete(ctx, pod)).To(Succeed())
		Eventually(ctx, alive).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(BeFalse())
		Eventually(ctx, alive).WithTimeout(10 * time.Minute).WithPolling(time.Second).Should(BeTrue())
		returned := away
		time.Sleep(75 * time.Second)
		Expect(f.Pod(ctx, ns, pod.Name).Status.PodIP).NotTo(Equal(pod.Status.PodIP), "the address of the node")
		for _, stat := range load.Report(ctx, name, returned) {
			failed += stat.Failures
		}
		return failed
	}
	// lap adds the second node, replaces it a number of times and removes it.
	lap := func(ctx SpecContext, name string, times int) (failed int) {
		GinkgoHelper()
		load.WaitCalm(ctx)
		started := time.Now()
		mode(ctx, scaling.Auto)
		stop := el.grow(ctx)
		AddReportEntry(name+": seconds until the node was there", seconds(f.Pod(ctx, ns, el.node(1)), started))
		for _, stat := range load.Report(ctx, name, started) {
			failed += stat.Failures
		}
		mode(ctx, scaling.Paused) // Both nodes stay without load.
		el.waitPool(ctx, time.Minute, And(HaveField("Phase", "Paused"), HaveField("Action", BeNil())))
		stop()
		keep(ctx)
		time.Sleep(65 * time.Second) // The first node has looked up the present address.
		for i := range times {
			failed += replace(ctx, fmt.Sprintf("%s, replacement %d", name, i+1))
		}
		mode(ctx, scaling.Auto)
		el.waitFinished(ctx, 1, 20*time.Minute)
		return failed
	}

	It("S7-07 reports what a node that comes back with another address costs", func(ctx SpecContext) {
		AddReportEntry("failed queries without a delay", lap(ctx, "without a delay", 1)) // depends on the version of Doris
	}, NodeTimeout(50*time.Minute))

	It("S7-07 loses no query to such a node with the delay of the guide", func(ctx SpecContext) {
		f.Update(ctx, cluster, func() {
			cluster.Spec.ComputeGroups[group].InitContainers = []corev1.Container{{
				Name:    "wait-for-peer-dns",
				Image:   f.Image("be", f.DorisVersion),
				Command: []string{"/bin/sh", "-ec", `case "$(hostname)" in *-0) exit 0;; esac; sleep 90`},
			}}
		})
		f.WaitRollout(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, el.target)
		Expect(lap(ctx, "with a delay", 3)).To(BeZero(), "failed queries")
	}, NodeTimeout(70*time.Minute))

	It("S7-04 gives the machine back when nothing runs there", func(ctx SpecContext) {
		if held == nil || f.ElasticPool == f.NodePool {
			Skip("needs machines that come and go with the nodes")
		}
		started := time.Now()
		Expect(f.Client.Delete(ctx, held)).To(Succeed())
		waitMachineGone(ctx, held.Spec.NodeName)
		AddReportEntry("seconds until the machine was gone", int(time.Since(started).Seconds()))
	}, NodeTimeout(15*time.Minute))

	AfterAll(func(ctx SpecContext) {
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "load", "--timeout=1m")
		Expect(err).NotTo(HaveOccurred())
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(3*time.Minute))
})

// The CNs of a cluster with integrated storage. They store no data, so the
// Operator may scale them, and something like Karpenter may move them. The tests
// share the cluster and run in this order.
var _ = Describe("elastic compute nodes", Ordered, Label("elastic"), func() {
	var (
		ns      string
		cluster *dorisv1.DorisCluster
		cn      elastic
		load    *framework.Load
	)
	// change edits the definition of the CNs and waits until they run with it.
	change := func(ctx SpecContext, edit func(*dorisv1.CnSpec)) {
		GinkgoHelper()
		f.Update(ctx, cluster, func() { edit(cluster.Spec.CnSpec) })
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 5*time.Minute, cn.target)
	}

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "elastic-cn", nil)
		f.ConfigMap(ctx, ns, "cn-conf", "be.conf", "webserver_port = 8040\nheartbeat_service_port = 9050\nbe_node_role = computation\n")
		cluster = &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "small", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		cluster.Spec.CnSpec = &dorisv1.CnSpec{
			Elasticity: elasticPolicy(scaling.Auto, "cn"),
			BaseSpec: dorisv1.BaseSpec{
				Image: cluster.Spec.BeSpec.Image, Replicas: ptr.To(int32(1)),
				ConfigMapInfo: dorisv1.ConfigMapInfo{ConfigMapName: "cn-conf", ResolveKey: "be.conf"},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1536Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
				},
			},
		}
		cluster.Spec.CnSpec.NodeSelector, cluster.Spec.CnSpec.Tolerations = elasticNodes()
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		cn = elastic{cluster: cluster, status: func() *scaling.Status { return cluster.Status.Elasticity }, key: "cn", workload: "small-cn", target: framework.ClusterTarget(ns, "small")}
		cn.target.Tables.Replicas = 1
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, cn.target)
		f.Seed(ctx, cn.target.SQL, cn.target.Tables)
		load = f.StartLoad(ctx, ns, "load", cn.target.SQL, framework.LoadOptions{})
	}, NodeTimeout(25*time.Minute))

	It("S7-05 adds and removes a CN and leaves the BE alone", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, ns), time.Now()
		stop := cn.grow(ctx)
		second := f.Pod(ctx, ns, cn.node(1))
		AddReportEntry("seconds after the load began", seconds(second, started))
		stop()
		released := time.Now()
		cn.waitFinished(ctx, 1, 20*time.Minute)
		AddReportEntry("seconds to shrink", int(time.Since(released).Seconds()))
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		members, err := f.Backends(ctx, cn.target.SQL)
		Expect(err).NotTo(HaveOccurred())
		Expect(members).To(HaveLen(2), "one BE and one CN")
		for _, member := range members {
			if member.Name == cn.node(0) {
				Expect(member.Tablets).To(BeZero(), "a CN stores no data")
			}
		}
		load.ExpectNoFailures(ctx, "scaling the CNs", started)
	}, NodeTimeout(40*time.Minute))

	It("S7-02 has metrics that Prometheus collects", func(ctx SpecContext) {
		monitoring := f.Namespace(ctx, "monitoring", nil)
		f.InstallAddon(ctx, monitoring, framework.Addon{
			Name: "release-e2e", Repository: "https://prometheus-community.github.io/helm-charts", Chart: "kube-prometheus-stack", Version: "97.3.1",
			Values: "prometheus-values.yaml", Group: "monitoring.coreos.com",
		})
		f.ApplyManifest(ctx, "monitors.yaml", map[string]string{"NAMESPACE": ns, "OPERATOR_NAMESPACE": framework.OperatorNamespace})
		DeferCleanup(func(ctx SpecContext) error {
			_, err := f.Kubectl(ctx, "-n", framework.OperatorNamespace, "delete", "service", "release-e2e-metrics", "--ignore-not-found")
			return err
		}, NodeTimeout(time.Minute))
		for query, matcher := range map[string]types.GomegaMatcher{
			`sum(controller_runtime_reconcile_total)`:                                                     BeNumerically(">", 0),
			fmt.Sprintf(`sum(rate(doris_fe_query_total{namespace=%q}[1m]))`, ns):                          BeNumerically(">", 0),
			fmt.Sprintf(`count(count by (pod) (doris_be_cpu{namespace=%q}))`, ns):                         Equal(2.0), // the BE and the CN
			fmt.Sprintf(`count(up{namespace=~%q} == 0) or vector(0)`, ns+"|"+framework.OperatorNamespace): Equal(0.0),
		} {
			Eventually(ctx, func() (float64, error) { return f.AskPrometheus(ctx, monitoring, query) }).
				WithTimeout(4*time.Minute).WithPolling(5*time.Second).Should(matcher, query)
		}
	}, NodeTimeout(20*time.Minute))

	It("S7-08 stays on its machine when Karpenter must not move it", func(ctx SpecContext) {
		requireCloud("kind has nothing that removes nodes")
		// A Pod that has to stay, on a machine with room for a small CN. Karpenter then saves money by moving the CN there.
		filler := hold(ctx, ns, "filler", "", "2500m")
		DeferCleanup(func(ctx SpecContext) error { return client.IgnoreNotFound(f.Client.Delete(ctx, filler)) }, NodeTimeout(time.Minute))
		other := filler.Spec.NodeName
		Expect(f.Pod(ctx, ns, cn.node(0)).Spec.NodeName).NotTo(Equal(other), "no room for both yet")

		change(ctx, func(spec *dorisv1.CnSpec) {
			spec.Elasticity.Mode = scaling.Paused
			spec.Requests[corev1.ResourceCPU] = resource.MustParse("250m")
			spec.Annotations = map[string]string{doNotDisrupt: "true"}
		})
		kept := f.Pod(ctx, ns, cn.node(0))
		Expect(kept.Spec.NodeName).NotTo(Equal(other), "the scheduler did not put both on one machine")
		Consistently(ctx, func() (k8stypes.UID, error) {
			pod := &corev1.Pod{}
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(kept), pod)
			return pod.UID, err
		}).WithTimeout(5*time.Minute).WithPolling(5*time.Second).Should(Equal(kept.UID), "a CN with the annotation")

		By("removing the annotation, to show that Karpenter wanted to move it")
		started := time.Now()
		change(ctx, func(spec *dorisv1.CnSpec) { delete(spec.Annotations, doNotDisrupt) })
		Expect(f.Pod(ctx, ns, cn.node(0)).Annotations).NotTo(HaveKey(doNotDisrupt))
		Eventually(ctx, func() (string, error) {
			pod := &corev1.Pod{}
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(kept), pod)
			return pod.Spec.NodeName, client.IgnoreNotFound(err)
		}).WithTimeout(10*time.Minute).WithPolling(2*time.Second).Should(Equal(other), "a CN without the annotation moves")
		f.WaitServing(ctx, 5*time.Minute, cn.target)
		AddReportEntry("seconds until the CN had moved", int(time.Since(started).Seconds()))
		load.Report(ctx, "moving the CN", started)
	}, NodeTimeout(50*time.Minute))

	// stuck puts load on the only CN, and no node can take the second one.
	stuck := func(ctx SpecContext) (stop func(context.Context)) {
		GinkgoHelper()
		stop = f.Burn(ctx, ns, cn.node(0), "cn", 4, 20*time.Minute)
		cn.waitSecond(ctx)
		now := cn.waitPool(ctx, 3*time.Minute, And(HaveField("Reason", "WaitingForPods"), HaveField("Message", And(ContainSubstring(cn.node(1)), ContainSubstring("nodes are available")))))
		AddReportEntry("what the cluster said", now.Message)
		return stop
	}
	mode := func(ctx SpecContext, mode string) {
		GinkgoHelper()
		f.Update(ctx, cluster, func() { cluster.Spec.CnSpec.Elasticity.Mode = mode })
	}
	pause := func(ctx SpecContext) {
		GinkgoHelper()
		mode(ctx, scaling.Paused)
		cn.waitPool(ctx, time.Minute, And(HaveField("Phase", "Paused"), HaveField("Action", BeNil())))
		Expect(cn.replicas(ctx)).To(Equal(int32(2)), "the count stays")
	}

	It("S7-06 says what a CN without a node waits for, and takes it back after the load", func(ctx SpecContext) {
		first := f.Pod(ctx, ns, cn.node(0))
		only := "release-e2e/only"
		f.LabelNode(ctx, first.Spec.NodeName, only, ns)
		change(ctx, func(spec *dorisv1.CnSpec) {
			spec.Elasticity.Mode = scaling.Auto
			spec.Requests[corev1.ResourceCPU] = resource.MustParse("2")
			spec.NodeSelector = map[string]string{only: ns} // and no two CNs on one node
			spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/component": "cn"}},
			}}}}
		})
		stop := stuck(ctx)
		stop(ctx)
		cn.waitFinished(ctx, 1, 10*time.Minute)
	}, NodeTimeout(30*time.Minute))

	It("S7-06 leaves a CN without a node with Paused, and then without autoscaling", func(ctx SpecContext) {
		stop := stuck(ctx)
		pause(ctx)
		stop(ctx)

		policy := cluster.Spec.CnSpec.Elasticity.DeepCopy()
		f.Update(ctx, cluster, func() { cluster.Spec.CnSpec.Elasticity, cluster.Spec.CnSpec.Replicas = nil, ptr.To[int32](1) })
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		Expect(cn.replicas(ctx)).To(Equal(int32(1)))
		f.WaitServing(ctx, 3*time.Minute, cn.target)

		policy.Mode = scaling.Auto
		f.Update(ctx, cluster, func() { cluster.Spec.CnSpec.Elasticity = policy })
		cn.waitPool(ctx, 5*time.Minute, And(HaveField("Mode", scaling.Auto), HaveField("Phase", "Stable"), HaveField("Reason", BeEmpty())))
		load.ExpectNoLostWrites(ctx)
	}, NodeTimeout(30*time.Minute))

	// The Operator removes the HPA for Paused. In Auto it makes a new one only when every CN is ready, and this one never is.
	It("S7-06 takes back a CN without a node in Auto after a pause", func(ctx SpecContext) {
		stop := stuck(ctx)
		pause(ctx)
		stop(ctx)
		mode(ctx, scaling.Auto)
		cn.waitFinished(ctx, 1, 6*time.Minute)
	}, NodeTimeout(30*time.Minute))

	AfterAll(func(ctx SpecContext) {
		load.Stop(ctx)
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(3*time.Minute))
})

// A cluster that Argo CD installs from the chart, and changes back when somebody
// else changes it. The Operator scales one of its compute groups. The test needs
// the Internet.
var _ = Describe("cluster in the hands of Argo CD", Ordered, Label("gitops"), func() {
	const setting = "streaming_load_max_mb"
	var (
		argo, ns string
		values   map[string]string
		b        elastic
	)
	// application is what Argo CD shows first: whether the cluster is as the chart says, and whether it is healthy.
	application := func(ctx SpecContext) (string, error) {
		return f.Kubectl(ctx, "-n", argo, "get", "application", "gitops", "-o", "jsonpath={.status.sync.status} {.status.health.status}")
	}
	commit := func(ctx SpecContext) {
		GinkgoHelper()
		f.ApplyManifest(ctx, "argocd-application.yaml", values)
	}
	// settings returns what the nodes of each group use, by Pod.
	settings := func(ctx SpecContext) (map[string]string, error) {
		rows, err := f.SQL(ctx, b.target.SQL, "SHOW BACKENDS")
		used := map[string]string{}
		for _, row := range rows {
			config, err := f.SQL(ctx, b.target.SQL, fmt.Sprintf("SHOW BACKEND CONFIG LIKE '%s' FROM %s", setting, row["BackendId"]))
			if err != nil || len(config) != 1 {
				return nil, fmt.Errorf("the settings of %s: %v, %w", row["Host"], config, err)
			}
			pod, _, _ := strings.Cut(row["Host"], ".")
			used[pod] = config[0]["Value"]
		}
		return used, err
	}

	BeforeAll(func(ctx SpecContext) {
		argo = f.Namespace(ctx, "argocd", nil)
		f.InstallAddon(ctx, argo, framework.Addon{
			Name: "release-e2e", Repository: "https://argoproj.github.io/argo-helm", Chart: "argo-cd", Version: "10.21.2",
			Values: "argocd-values.yaml", Group: "argoproj.io",
		})
		repository := f.ServeChart(ctx, argo, "doris-disaggregated")
		ns = f.Namespace(ctx, "gitops", nil)
		f.StartFoundationDB(ctx, ns, f.FDBImage)
		values = map[string]string{"NAME": "gitops", "NAMESPACE": ns, "ARGO_NAMESPACE": argo, "CHART_REPOSITORY": repository, "CHART_VERSION": f.OperatorVersion, "SETTING_A": "20480", "SETTING_B": "30720"}
		cluster := &dv1.DorisDisaggregatedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gitops"}}
		b = elastic{cluster: cluster, status: func() *scaling.Status { return cluster.Status.Elasticity }, key: "cg/b", workload: "gitops-b", target: framework.DisaggregatedTarget(ns, "gitops", "b")}
		commit(ctx)
		DeferCleanup(func(ctx SpecContext) error { // before the cluster, or Argo CD creates it again
			_, err := f.Kubectl(ctx, "-n", argo, "delete", "application", "gitops", "--ignore-not-found", "--timeout=2m")
			return err
		}, NodeTimeout(3*time.Minute))
		Eventually(ctx, func() (string, error) { return application(ctx) }).WithTimeout(5 * time.Minute).WithPolling(2 * time.Second).Should(Equal("Synced Healthy"))
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, b.target)
	}, NodeTimeout(35*time.Minute))

	It("S4-02 gives each compute group its own settings", func(ctx SpecContext) {
		Expect(settings(ctx)).To(Equal(map[string]string{"gitops-a-0": "20480", "gitops-b-0": "30720"}))
	}, NodeTimeout(45*time.Minute))

	It("S7-01 lets the Operator change the number of nodes", func(ctx SpecContext) {
		b.waitPool(ctx, 5*time.Minute, And(HaveField("Mode", scaling.Auto), HaveField("Phase", "Stable"), HaveField("Reason", BeEmpty())))
		release := f.Burn(ctx, ns, b.node(0), "compute", 2, 30*time.Minute)
		b.waitSecond(ctx)
		By("comparing the cluster with the chart again, while it has more nodes than the chart says")
		_, err := f.Kubectl(ctx, "-n", argo, "annotate", "application", "gitops", "argocd.argoproj.io/refresh=hard", "--overwrite")
		Expect(err).NotTo(HaveOccurred())
		Eventually(ctx, func() (string, error) { // Argo CD removes the annotation when it has compared
			return f.Kubectl(ctx, "-n", argo, "get", "application", "gitops", "-o", `jsonpath={.metadata.annotations.argocd\.argoproj\.io/refresh}`)
		}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(BeEmpty())
		b.waitFinished(ctx, 2, 15*time.Minute)
		Expect(application(ctx)).To(Equal("Synced Healthy"))

		By("changing the other group in the chart, so that Argo CD sends the whole cluster again")
		before := f.Pod(ctx, ns, b.node(1)).UID
		values["SETTING_A"] = "20481"
		commit(ctx)
		Eventually(ctx, func() (map[string]string, error) { return settings(ctx) }).WithTimeout(15 * time.Minute).WithPolling(5 * time.Second).
			Should(Equal(map[string]string{"gitops-a-0": "20481", "gitops-b-0": "30720", "gitops-b-1": "30720"}))
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		Eventually(ctx, func() (string, error) { return application(ctx) }).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("Synced Healthy"))
		Expect(f.Pod(ctx, ns, b.node(1)).UID).To(Equal(before), "the node that the Operator added")

		release(ctx)
		b.waitFinished(ctx, 1, 20*time.Minute)
		Expect(application(ctx)).To(Equal("Synced Healthy"))
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(75*time.Minute))
})
