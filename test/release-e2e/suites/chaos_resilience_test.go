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
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// These tests take nodes away. In a cloud they work on the clusters of
// EXISTING_NAMESPACES, whose nodes are in NODE_GROUP. On kind they create their
// own clusters, and the cluster needs three nodes that run Pods.
var _ = Describe("failures and maintenance of nodes", Ordered, Serial, Label("chaos"), func() {
	var (
		targets    []framework.Target
		namespaces []string
		loads      []*framework.Load
		checksums  map[string]string
	)
	expectSameData := func(ctx SpecContext) {
		GinkgoHelper()
		for _, t := range targets {
			Expect(f.Checksum(ctx, t.SQL, t.Tables.Session)).To(Equal(checksums[t.Namespace]), t.Name)
		}
		for _, load := range loads {
			load.ExpectNoLostWrites(ctx)
		}
	}
	expectShortOutages := func(ctx SpecContext, step string, since time.Time, read, write time.Duration) {
		GinkgoHelper()
		for _, load := range loads {
			stats := load.Report(ctx, step, since)
			Expect(stats["read"].Outage).To(BeNumerically("<", read), "reads during %s", step)
			Expect(stats["write"].Outage).To(BeNumerically("<", write), "writes during %s", step)
		}
	}
	// Not only the nodes of Doris: FoundationDB takes a while to copy its data again. Who takes the next machine away
	// before that stops the cluster with separate storage.
	waitRecovered := func(ctx SpecContext, timeout time.Duration) {
		GinkgoHelper()
		f.WaitServing(ctx, timeout, targets...)
		f.WaitFoundationDB(ctx, 10*time.Minute)
	}
	// The first cluster with separate storage.
	disaggregated := func(ctx SpecContext) (framework.Target, *dv1.DorisDisaggregatedCluster) {
		GinkgoHelper()
		for _, t := range targets {
			clusters := &dv1.DorisDisaggregatedClusterList{}
			Expect(f.Client.List(ctx, clusters, client.InNamespace(t.Namespace))).To(Succeed())
			if len(clusters.Items) > 0 {
				return t, &clusters.Items[0]
			}
		}
		Fail("none of the clusters has separate storage")
		return framework.Target{}, nil
	}
	setComputeNodes := func(ctx SpecContext, cluster *dv1.DorisDisaggregatedCluster, count int32) {
		GinkgoHelper()
		f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[0].Replicas = ptr.To(count) })
	}
	// A component with three Pods has to keep two, or FE loses its majority.
	expectMajority := func(recorder *framework.Recorder) {
		GinkgoHelper()
		for _, t := range targets {
			Expect(recorder.Lowest(t.Name+"-fe")).To(BeNumerically(">=", 2), "FEs of %s", t.Name)
		}
	}
	// With a PodDisruptionBudget, only one BE is away at a time. Two of them often share a machine, and without both, some
	// tablets with three replicas take no writes.
	expectOneBackendAway := func(ctx SpecContext, recorder *framework.Recorder) {
		GinkgoHelper()
		count := 0
		for _, pods := range f.PodsByZone(ctx, targets[0].Namespace, targets[0].Name+"-be") {
			count += len(pods)
		}
		Expect(recorder.Lowest(targets[0].Name+"-be")).To(BeNumerically(">=", count-1), "at most one of %d BEs is away", count)
	}
	upgradeNodeGroup := func(ctx SpecContext, step string, args ...string) *framework.Recorder {
		GinkgoHelper()
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		recorder := f.Record(ctx, namespaces...)
		f.UpgradeNodeGroup(ctx, args...)
		waitRecovered(ctx, 15*time.Minute)
		recorder.Stop()
		AddReportEntry("seconds for "+step, int(time.Since(started).Seconds()))
		Expect(before.Compare(f.Snapshot(ctx, namespaces...)).Volumes).To(BeEmpty())
		expectSameData(ctx)
		for _, load := range loads {
			load.Report(ctx, step, started)
		}
		return recorder
	}

	BeforeAll(func(ctx SpecContext) {
		checksums = map[string]string{}
		if len(f.Existing) > 0 {
			namespaces = f.Existing
			targets = f.Targets(ctx, namespaces...)
		} else {
			Expect(f.Provider).To(Equal(framework.ProviderKind), "set EXISTING_NAMESPACES")
			Expect(f.ClientPool).NotTo(BeEmpty(), "set CLIENT_POOL to the label of the control plane: the tests take all workers away, and nobody starts their client and loads again")
			namespaces = []string{f.Namespace(ctx, "chaos-dcr", nil), f.Namespace(ctx, "chaos-ddc", nil)}
			f.CreateCluster(ctx, namespaces[0], "dcr", f.DorisVersion, nil)
			store := f.StartStorage(ctx, namespaces[1], f.FDBImage)
			f.CreateDisaggregated(ctx, namespaces[1], "ddc", f.DorisVersion, nil)
			targets = []framework.Target{framework.ClusterTarget(namespaces[0], "dcr"), framework.DisaggregatedTarget(namespaces[1], "ddc", "cg1")}
			f.WaitServing(ctx, 12*time.Minute, targets...)
			f.CreateVault(ctx, targets[1].SQL, store)
		}
		f.WaitServing(ctx, 3*time.Minute, targets...)
		for _, t := range targets {
			f.Seed(ctx, t.SQL, t.Tables)
			checksums[t.Namespace] = f.Checksum(ctx, t.SQL, t.Tables.Session)
		}
		loads = f.StartLoads(ctx, targets...)
	}, NodeTimeout(30*time.Minute))

	It("S8-03 lets a second Operator finish the work of one that is killed", func(ctx SpecContext) {
		const lease = time.Minute
		By("running two Operators with a shorter lease")
		f.InstallOperatorChart(ctx, f.OperatorVersion, "--reuse-values", "--force-conflicts", "--set", "dorisOperator.leaderElection.leaseDuration=60s",
			"--set", "dorisOperator.leaderElection.renewDeadline=35s", "--set", "dorisOperator.leaderElection.retryPeriod=5s")
		DeferCleanup(func(ctx SpecContext) {
			f.InstallOperatorChart(ctx, f.OperatorVersion, "--reuse-values", "--force-conflicts", "--set", "dorisOperator.leaderElection.leaseDuration=",
				"--set", "dorisOperator.leaderElection.renewDeadline=", "--set", "dorisOperator.leaderElection.retryPeriod=")
		}, NodeTimeout(8*time.Minute))
		Expect(f.OperatorLog(ctx)).To(ContainSubstring(`"leaseDuration": "1m0s", "renewDeadline": "35s", "retryPeriod": "5s"`))
		f.ScaleOperator(ctx, 2)

		target, cluster := disaggregated(ctx)
		// Doris keeps a node that has to leave until nothing runs on it, and still sends INSERT there (apache/doris#72983).
		// So this takes a group without a load if there is one. Nobody but the autoscaler changes an elastic group.
		groups := cluster.Spec.ComputeGroups
		group := len(groups) - 1
		for group > 0 && groups[group].Elasticity != nil {
			group--
		}
		count := ptr.Deref(groups[group].Replicas, 1)
		if !cluster.Spec.EnableDecommission { // the node hands its work over first, so its removal has several steps
			f.Update(ctx, cluster, func() { cluster.Spec.EnableDecommission = true })
		}
		setNodes := func(count int32) {
			GinkgoHelper()
			f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[group].Replicas = ptr.To(count) })
		}
		complete := func(since time.Time) int {
			GinkgoHelper()
			f.WaitRollout(ctx, target.Namespace, 15*time.Minute)
			f.WaitReconciled(ctx, target.Namespace, 5*time.Minute)
			waitRecovered(ctx, 5*time.Minute)
			return int(time.Since(since).Seconds())
		}
		// stop ends the Operator that works, in one way or another, and returns how long it took until one worked again. That
		// can be the same Pod: a crashed container starts again at once, and then waits for the end of the lease as well.
		stop := func(how func(pod string)) time.Duration {
			GinkgoHelper()
			pod, err := f.OperatorLeader(ctx)
			Expect(err).NotTo(HaveOccurred())
			since, stopped := f.OperatorSince(ctx), time.Now()
			how(pod)
			Eventually(ctx, func() time.Time { return f.OperatorSince(ctx) }).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(BeTemporally(">", since))
			next, err := f.OperatorLeader(ctx)
			Expect(err).NotTo(HaveOccurred())
			AddReportEntry("the next one after "+pod, next)
			return time.Since(stopped)
		}
		for _, load := range loads {
			load.WaitCalm(ctx)
		}

		By("deleting the Operator that works, while a compute node is added")
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		setNodes(count + 1)
		taken := stop(func(pod string) {
			_, err := f.Kubectl(ctx, "-n", framework.OperatorNamespace, "delete", "pod", pod, "--force", "--grace-period=0")
			Expect(err).NotTo(HaveOccurred())
		})
		AddReportEntry("seconds until an Operator worked after one was deleted", int(taken.Seconds()))
		Expect(taken).To(BeNumerically("<", 30*time.Second), "an Operator that is told to stop gives the lease back")
		AddReportEntry("seconds until the node had joined", complete(started))
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...), fmt.Sprintf("%s/%s-%s-%d", target.Namespace, cluster.Name, groups[group].UniqueId, count))

		By("crashing the Operator that works, while the node hands its work over")
		f.ScaleOperator(ctx, 2) // the deleted one has a successor
		before = f.Snapshot(ctx, namespaces...)
		setNodes(count)
		Eventually(ctx, func() (dv1.Phase, error) {
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)
			i := slices.IndexFunc(cluster.Status.ComputeGroupStatuses, func(s dv1.ComputeGroupStatus) bool { return s.UniqueId == groups[group].UniqueId })
			if err != nil || i < 0 {
				return "", err
			}
			return cluster.Status.ComputeGroupStatuses[i].Phase, nil
		}).WithTimeout(time.Minute).WithPolling(200*time.Millisecond).Should(Equal(dv1.Decommissioning), "the node hands its work over")
		crashed := time.Now()
		taken = stop(func(pod string) { f.CrashOperator(ctx, pod) })
		AddReportEntry("seconds until an Operator worked after one had crashed", int(taken.Seconds()))
		Expect(taken).To(BeNumerically("<", lease+20*time.Second))
		AddReportEntry("seconds until the node had left", complete(crashed))

		changes := before.Compare(f.Snapshot(ctx, namespaces...))
		Expect(changes.Removed).To(HaveLen(1), "the node that had to leave")
		changes.Removed = nil
		Expect(changes).To(Equal(framework.Changes{}), "nothing else changed")
		for _, load := range loads {
			load.ExpectNoFailures(ctx, "losing the Operator twice", started)
		}
		expectSameData(ctx)
	}, NodeTimeout(50*time.Minute))

	It("S8-01 replaces the machines one after another", func(ctx SpecContext) {
		old := f.WorkerNodes(ctx, targets...)
		Expect(len(old)).To(BeNumerically(">=", 3), "three FEs need three machines; with two of them on the same one, the rest is no majority")
		if f.Provider == framework.ProviderAWS {
			f.ScaleNodeGroup(ctx, 2*len(old))
			// On kind, a Pod cannot leave the node of its volume, so the next one of its component would never be allowed to go.
			f.ProtectPods(ctx, targets...)
		}
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		recorder := f.Record(ctx, namespaces...)
		for _, node := range old {
			By("draining " + node)
			drained := time.Now()
			f.Drain(ctx, node)
			if f.Provider == framework.ProviderKind {
				f.RetireNode(ctx, node) // The volumes of kind stay on their node, so the Pods wait for it.
			}
			waitRecovered(ctx, 15*time.Minute)
			AddReportEntry("seconds to drain and recover "+node, int(time.Since(drained).Seconds()))
			if f.Provider == framework.ProviderAWS {
				f.RetireNode(ctx, node)
			}
		}
		recorder.Stop()
		Expect(before.Compare(f.Snapshot(ctx, namespaces...)).Volumes).To(BeEmpty(), "the Pods take their volumes along")
		expectMajority(recorder)
		if f.Provider == framework.ProviderAWS {
			expectOneBackendAway(ctx, recorder)
		}
		expectShortOutages(ctx, "replacing the machines", started, time.Minute, 3*time.Minute)
		expectSameData(ctx)
	}, NodeTimeout(80*time.Minute))

	// In a cloud, each machine also has a part of FoundationDB, which is S4-08.
	It("S8-02 and S4-08 recovers by itself when a machine disappears", func(ctx SpecContext) {
		target, workers := targets[0], f.WorkerNodes(ctx, targets...)
		master, err := f.Master(ctx, target.SQL)
		Expect(err).NotTo(HaveOccurred())
		node, gone := f.Pod(ctx, target.Namespace, master).Spec.NodeName, master
		if !slices.Contains(workers, node) { // on kind, the control plane runs Pods too
			node, gone = workers[0], ""
		}
		AddReportEntry("the machine that goes", node)
		AddReportEntry("what runs on it", f.PodsOn(ctx, node, namespaces...))
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		recorder := f.Record(ctx, namespaces...)
		f.KillNode(ctx, node)
		Eventually(ctx, func() (string, error) { return f.Master(ctx, target.SQL) }).
			WithTimeout(5 * time.Minute).WithPolling(2 * time.Second).Should(And(Not(BeEmpty()), Not(Equal(gone))))
		AddReportEntry("seconds until there was a master FE again", int(time.Since(started).Seconds()))
		Eventually(ctx, func() (bool, error) { return f.NodeRecovered(ctx, node, len(workers)) }).
			WithTimeout(15 * time.Minute).WithPolling(2 * time.Second).Should(BeTrue())
		AddReportEntry("seconds until the machine was replaced", int(time.Since(started).Seconds()))
		f.WaitServing(ctx, 20*time.Minute, targets...)
		AddReportEntry("seconds until every node served", int(time.Since(started).Seconds()))
		f.WaitFoundationDB(ctx, 10*time.Minute)
		AddReportEntry("seconds until FoundationDB had all copies of its data", int(time.Since(started).Seconds()))
		if since := f.OperatorSince(ctx); since.After(started) {
			AddReportEntry("seconds until an Operator worked again", int(since.Sub(started).Seconds()))
		}
		recorder.Stop()
		Expect(before.Compare(f.Snapshot(ctx, namespaces...)).Volumes).To(BeEmpty())
		for _, load := range loads {
			load.Report(ctx, "losing a machine", started)
		}
		expectSameData(ctx)
	}, NodeTimeout(45*time.Minute))

	It("S8-07 keeps serving while an availability zone is gone", func(ctx SpecContext) {
		requireCloud("all nodes of kind are in the same zone")
		const outage = 10 * time.Minute
		// With two of four BEs in the zone, tablets with two of their three replicas there would take no writes. Nobody can
		// change that from outside of Doris, so this takes the zone with the fewest BEs.
		backends, zone := f.PodsByZone(ctx, targets[0].Namespace, targets[0].Name+"-be"), ""
		for name, pods := range backends {
			if zone == "" || len(pods) < len(backends[zone]) {
				zone = name
			}
		}
		Expect(len(backends)).To(BeNumerically(">=", 3), "zones with BEs: %v", backends)
		before := f.Snapshot(ctx, namespaces...)
		recorder := f.Record(ctx, namespaces...)
		resume := f.HoldMachines(ctx)
		started := time.Now()
		lost := f.NodesIn(ctx, zone)
		for _, node := range lost {
			AddReportEntry("what ran in "+zone, f.PodsOn(ctx, node, namespaces...))
			f.KillNode(ctx, node)
		}
		f.WaitNodesGone(ctx, lost...) // They go on serving for a moment.

		By("serving from the other zones")
		for _, load := range loads {
			load.WaitCalm(ctx)
			load.Report(ctx, "losing a zone", started)
		}
		calm := time.Now()
		AddReportEntry("seconds until all requests worked again", int(calm.Sub(started).Seconds())-70) // WaitCalm looks 70 seconds back
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(started.Add(outage))):
		}
		for _, load := range loads {
			load.ExpectNoFailures(ctx, "the rest of the time without the zone", calm)
		}
		waiting, err := f.Waiting(ctx, namespaces...)
		Expect(err).NotTo(HaveOccurred())
		for pod, reason := range waiting {
			AddReportEntry("why "+pod+" waits", reason)
		}
		for _, pod := range backends[zone] {
			Expect(waiting).To(HaveKeyWithValue(targets[0].Namespace+"/"+pod, MatchRegexp("(?i)volume('s)? node affinity")), "its volumes are in %s", zone)
		}
		for _, namespace := range namespaces {
			AddReportEntry("what the clusters of "+namespace+" say", f.Conditions(ctx, namespace))
		}

		if since := f.OperatorSince(ctx); since.After(started) {
			AddReportEntry("seconds until an Operator worked again", int(since.Sub(started).Seconds()))
		}

		By("getting machines again")
		back := time.Now()
		resume(ctx)
		waitRecovered(ctx, 20*time.Minute)
		recorder.Stop()
		AddReportEntry("seconds from new machines to the last node of Doris", int(time.Since(back).Seconds()))
		Expect(before.Compare(f.Snapshot(ctx, namespaces...)).Volumes).To(BeEmpty())
		for _, load := range loads {
			load.Report(ctx, "getting the zone back", back)
		}
		expectSameData(ctx)
	}, NodeTimeout(60*time.Minute))

	// Karpenter gets the notice of AWS and replaces the machine. It only does so in time if it may move the Pod.
	It("S8-10 moves a compute node when AWS takes back its Spot machine", func(ctx SpecContext) {
		requireCloud("kind has no Spot machines")
		if f.SpotRole == "" {
			Skip("SPOT_INTERRUPTION_ROLE names no role")
		}
		pod := f.PodOnSpot(ctx, targets...)
		if pod == nil {
			Skip("no compute node runs on a Spot machine")
		}
		target := targets[slices.IndexFunc(targets, func(t framework.Target) bool { return t.Namespace == pod.Namespace })]
		AddReportEntry("the machine that AWS takes back", pod.Spec.NodeName)
		AddReportEntry("what runs on it", f.PodsOn(ctx, pod.Spec.NodeName, namespaces...))
		load := f.StartLoad(ctx, pod.Namespace, "load-spot", target.SQL, framework.LoadOptions{Session: "USE @" + pod.Labels[framework.ComputeGroupLabel] + ";", ReadOnly: true})
		load.WaitCalm(ctx)
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.ReclaimSpot(ctx, pod.Spec.NodeName)
		Eventually(ctx, func() (bool, error) {
			now := &corev1.Pod{}
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(pod), now)
			return now.UID != "" && now.UID != pod.UID && now.Spec.NodeName != "" && now.Spec.NodeName != pod.Spec.NodeName, client.IgnoreNotFound(err)
		}).WithTimeout(10*time.Minute).WithPolling(2*time.Second).Should(BeTrue(), "%s on another machine", pod.Name)
		AddReportEntry("seconds until "+pod.Name+" was on another machine", int(time.Since(started).Seconds()))
		waitRecovered(ctx, 15*time.Minute)
		AddReportEntry("seconds until every node served", int(time.Since(started).Seconds()))
		load.WaitCalm(ctx)
		Expect(load.Report(ctx, "taking back the machine", started)["read"].Outage).To(BeNumerically("<", 5*time.Minute))
		Expect(before.Compare(f.Snapshot(ctx, namespaces...)).Volumes).To(BeEmpty())
		for _, other := range loads {
			other.Report(ctx, "taking back the machine", started)
		}
		_, err := f.Kubectl(ctx, "-n", pod.Namespace, "delete", "pod", "load-spot", "--wait=false")
		Expect(err).NotTo(HaveOccurred())
		expectSameData(ctx)
	}, NodeTimeout(45*time.Minute))

	It("S8-06 upgrades the node group without a PodDisruptionBudget", func(ctx SpecContext) {
		requireCloud("kind has no node groups")
		upgradeNodeGroup(ctx, "upgrading the nodes without a budget", "--release-version", f.NewestNodeImage(ctx))
	}, NodeTimeout(80*time.Minute))

	It("S8-05 keeps serving while the control plane is upgraded", func(ctx SpecContext) {
		requireCloud("kind cannot upgrade its control plane")
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.UpgradeControlPlane(ctx, f.NextKubernetes)
		AddReportEntry("seconds to upgrade the control plane", int(time.Since(started).Seconds()))
		f.WaitServing(ctx, 5*time.Minute, targets...)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		for _, load := range loads {
			load.ExpectNoFailures(ctx, "upgrading the control plane", started)
		}

		By("adding and removing a node with the new control plane")
		_, cluster := disaggregated(ctx)
		count := ptr.Deref(cluster.Spec.ComputeGroups[0].Replicas, 1)
		for _, replicas := range []int32{count + 1, count} {
			setComputeNodes(ctx, cluster, replicas)
			// Also the end of the scale-in, for which Doris may wait five minutes until the last tablet is warm elsewhere.
			f.WaitRollout(ctx, cluster.Namespace, 20*time.Minute)
			f.WaitServing(ctx, 10*time.Minute, targets...)
		}

		By("replacing the Pods of a compute group with the new control plane, and back")
		last := len(cluster.Spec.ComputeGroups) - 1
		original := cluster.Spec.ComputeGroups[last].EnvVars
		changed := append(slices.Clone(original), corev1.EnvVar{Name: "RELEASE_E2E", Value: f.NextKubernetes})
		for _, variables := range [][]corev1.EnvVar{changed, original} {
			f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[last].EnvVars = variables })
			f.WaitRollout(ctx, cluster.Namespace, 10*time.Minute)
			f.WaitServing(ctx, 10*time.Minute, targets...)
		}
		expectSameData(ctx)
	}, NodeTimeout(90*time.Minute))

	It("S8-06 upgrades the node group with PodDisruptionBudgets", func(ctx SpecContext) {
		requireCloud("kind has no node groups")
		f.ProtectPods(ctx, targets...)
		started := time.Now()
		recorder := upgradeNodeGroup(ctx, "upgrading the nodes with budgets", "--kubernetes-version", f.NextKubernetes)
		expectMajority(recorder)
		expectOneBackendAway(ctx, recorder)
		expectShortOutages(ctx, "upgrading the nodes with budgets", started, time.Minute, 3*time.Minute)
	}, NodeTimeout(80*time.Minute))

	// The Pods of a volume can only return to its zone. Give the components with volumes a PriorityClass, or Pods
	// without volumes may fill the node of that zone first, and somebody has to make room.
	It("S8-08 comes back by itself after all machines were stopped", func(ctx SpecContext) {
		requireCloud("the nodes of kind do not leave their cluster")
		count, err := f.ReadyNodes(ctx, "doris-rt/pool", f.NodePool)
		Expect(err).NotTo(HaveOccurred())
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.ScaleNodeGroup(ctx, 0)
		AddReportEntry("seconds until the last machine was gone", int(time.Since(started).Seconds()))
		f.ScaleNodeGroup(ctx, count)
		back := time.Now()
		f.WaitServing(ctx, 15*time.Minute, targets...)
		AddReportEntry("seconds from the new machines to the last node of Doris", int(time.Since(back).Seconds()))
		changes := before.Compare(f.Snapshot(ctx, namespaces...))
		Expect(changes.Volumes).To(BeEmpty())
		Expect(changes.LoadBalancers).To(BeEmpty())
		for _, load := range loads {
			load.Report(ctx, "stopping all machines", started)
		}
		expectSameData(ctx)
	}, NodeTimeout(45*time.Minute))

	AfterAll(func(ctx SpecContext) {
		for _, load := range loads {
			load.Stop(ctx)
		}
	}, NodeTimeout(5*time.Minute))
})

// What doc/operation/doris_debug_crashloopbackoff.md describes.
var _ = Describe("a node that cannot start", Label("dcr"), func() {
	It("S8-04 stays open for a look inside in debug mode, and serves again after the correction", func(ctx SpecContext) {
		const (
			correct = "be_port = 9060\nwebserver_port = 8040\nheartbeat_service_port = 9050\nbrpc_port = 8060\n"
			mistake = "storage_root_path = /opt/apache-doris/be/missing"
			pod     = "debug-be-0"
		)
		ns := f.Namespace(ctx, "debug", nil)
		f.ConfigMap(ctx, ns, "be-conf", "be.conf", correct)
		config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "be-conf"}}
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "debug", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		cluster.Spec.BeSpec.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: config.Name}
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		target := framework.ClusterTarget(ns, "debug")
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		replace := func() {
			GinkgoHelper()
			_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", pod, "--timeout=5m")
			Expect(err).NotTo(HaveOccurred())
		}
		status := func() corev1.ContainerStatus {
			GinkgoHelper()
			now := f.Pod(ctx, ns, pod)
			Expect(now.Status.ContainerStatuses).To(HaveLen(1))
			return now.Status.ContainerStatuses[0]
		}

		By("breaking the configuration of BE")
		f.Update(ctx, config, func() { config.Data["be.conf"] = correct + mistake + "\n" })
		replace()
		Eventually(ctx, func(g Gomega) {
			now := &corev1.Pod{}
			g.Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: pod}, now)).To(Succeed())
			g.Expect(now.Status.ContainerStatuses).To(HaveExactElements(HaveField("State.Waiting", HaveField("Reason", "CrashLoopBackOff"))))
		}).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(Succeed())
		out, err := f.Kubectl(ctx, "-n", ns, "logs", pod, "--previous", "--tail=200")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("/opt/apache-doris/be/missing"), "the log of the last try names the reason")

		By("starting it in debug mode")
		annotated := time.Now()
		_, err = f.Kubectl(ctx, "-n", ns, "annotate", "pod", pod, "selectdb.com.doris/runmode=debug")
		Expect(err).NotTo(HaveOccurred())
		Eventually(ctx, func() (string, error) { return f.Kubectl(ctx, "-n", ns, "logs", pod, "--tail=50") }).
			WithTimeout(6 * time.Minute).WithPolling(2 * time.Second).Should(ContainSubstring("start component be for debugging"))
		AddReportEntry("seconds until debug mode", int(time.Since(annotated).Seconds()))
		restarts := status().RestartCount
		Consistently(ctx, func() int32 { return status().RestartCount }).WithTimeout(90*time.Second).WithPolling(5*time.Second).Should(Equal(restarts), "nothing restarts it")
		Expect(status().State.Running).NotTo(BeNil())
		out, err = f.Exec(ctx, ns, pod, "be", "cat /opt/apache-doris/be/conf/be.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(mistake))
		Expect(f.Backends(ctx, target.SQL)).To(HaveExactElements(HaveField("Alive", false)), "Doris does not run in it")

		By("correcting the configuration")
		f.Update(ctx, config, func() { config.Data["be.conf"] = correct })
		deleted := time.Now()
		replace() // debug mode ignores the signal to stop, so this takes the whole grace period of BE
		AddReportEntry("seconds to leave debug mode", int(time.Since(deleted).Seconds()))
		f.WaitServing(ctx, 8*time.Minute, target)
		Expect(f.Pod(ctx, ns, pod).Annotations).NotTo(HaveKey("selectdb.com.doris/runmode"))
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(30*time.Minute))
})
