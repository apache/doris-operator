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
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// The daily work on a cluster with separate storage and compute. The tests
// share one cluster and run in this order.
var _ = Describe("separate storage", Ordered, Label("ddc"), func() {
	var (
		ns       string
		cluster  *dv1.DorisDisaggregatedCluster
		store    framework.ObjectStore
		target   framework.Target
		load     *framework.Load
		checksum string
	)

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "ddc", nil)
		store = f.StartStorage(ctx, ns, f.FDBImage)
		cluster = f.CreateDisaggregated(ctx, ns, "ddc", f.PreviousDorisVersion, nil)
		target = framework.DisaggregatedTarget(ns, "ddc", "cg1")
		f.WaitReconciled(ctx, ns, 12*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		f.CreateVault(ctx, target.SQL, store)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum = f.Checksum(ctx, target.SQL, target.Tables.Session)
		load = f.StartLoad(ctx, ns, "load", target.SQL, framework.LoadOptions{Session: target.Tables.Session})
	}, NodeTimeout(25*time.Minute))

	It("S4-01 shares the data in S3 and removes the files of a dropped table", func(ctx SpecContext) {
		Expect(f.Checksum(ctx, target.SQL, "USE @cg2;")).To(Equal(checksum), "both compute groups read the same data")

		f.MustSQL(ctx, target.SQL, target.Tables.Session+`
CREATE TABLE rt.dropped (k BIGINT, v VARCHAR(64)) DUPLICATE KEY(k) DISTRIBUTED BY HASH(k) BUCKETS 6;
INSERT INTO rt.dropped SELECT number, md5(CAST(number AS STRING)) FROM numbers('number'='1000000');`)
		var tablets []string
		for _, row := range f.MustSQL(ctx, target.SQL, target.Tables.Session+"\nSHOW TABLETS FROM rt.dropped;") {
			tablets = append(tablets, row["TabletId"])
		}
		Expect(tablets).To(HaveLen(6))
		files := func() (int, error) { return f.StoredFiles(ctx, target, store, tablets) }
		Expect(files()).To(BeNumerically(">=", 6), "files of the new table")
		f.MustSQL(ctx, target.SQL, "DROP TABLE rt.dropped FORCE;")
		dropped := time.Now()
		// The MetaService deletes them. Without access to S3 it fails quietly, and the files stay for good.
		Eventually(ctx, files).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(BeZero())
		AddReportEntry("seconds until the files were gone", int(time.Since(dropped).Seconds()))
	}, NodeTimeout(15*time.Minute))

	It("S4-03 changes the version and replaces the master FE last", func(ctx SpecContext) {
		master, err := f.Master(ctx, target.SQL)
		Expect(err).NotTo(HaveOccurred())
		Expect(master).NotTo(BeEmpty())
		started := time.Now()
		recorder := f.Record(ctx, ns)
		f.SetDisaggregatedImage(ctx, cluster, f.DorisVersion)
		f.WaitRollout(ctx, ns, 25*time.Minute)
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		f.WaitImage(ctx, ns, f.DorisVersion, time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		recorder.Stop()
		AddReportEntry("seconds to change the Doris version", int(time.Since(started).Seconds()))

		replaced := recorder.Replaced()
		only := func(prefix string) []string {
			return slices.DeleteFunc(slices.Clone(replaced), func(pod string) bool { return !strings.HasPrefix(pod, prefix) })
		}
		Expect(only("ddc-cg1-")).To(Equal([]string{"ddc-cg1-1", "ddc-cg1-0"}), "one after another, from the highest number")
		Expect(only("ddc-cg2-")).To(Equal([]string{"ddc-cg2-0"}))
		frontends := only("ddc-fe-")
		Expect(frontends).To(HaveLen(3))
		Expect(frontends[2]).To(Equal(master))
		Expect(slices.Index(replaced, frontends[0])).To(BeNumerically(">", max(slices.Index(replaced, "ddc-cg1-0"), slices.Index(replaced, "ddc-cg2-0"))), "FE waits for the compute groups")
		Expect(recorder.Lowest("ddc-fe")).To(BeNumerically(">=", 2))
		Expect(recorder.Lowest("ddc-cg1")).To(BeNumerically(">=", 1))
		Expect(f.Checksum(ctx, target.SQL, target.Tables.Session)).To(Equal(checksum))
		Expect(load.Report(ctx, "changing the version", started)["write"].Outage).To(BeNumerically("<", 3*time.Minute))
		load.ExpectNoLostWrites(ctx)
	}, NodeTimeout(35*time.Minute))

	It("S4-04 stops a broken change of a compute group at the first node, and finishes after the correction", func(ctx SpecContext) {
		config := &corev1.ConfigMap{}
		Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "be-conf"}, config)).To(Succeed())
		// BE wants a number here, and exits when it reads its configuration.
		f.ConfigMap(ctx, ns, "be-conf-broken", "be.conf", config.Data["be.conf"]+"brpc_num_threads = abc\n")
		use := func(name string) {
			GinkgoHelper()
			f.Update(ctx, cluster, func() {
				Expect(cluster.Spec.ComputeGroups[0].UniqueId).To(Equal("cg1"))
				cluster.Spec.ComputeGroups[0].ConfigMaps[0].Name = name
			})
		}
		before := f.Snapshot(ctx, ns)
		recorder := f.Record(ctx, ns)
		started := time.Now()
		use("be-conf-broken")
		blocked := f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonComputeGroupRolloutBlocked, 10*time.Minute)
		AddReportEntry("seconds until the update stopped", int(time.Since(started).Seconds()))
		AddReportEntry("what the cluster said", blocked.Message)
		Expect(blocked.Message).To(ContainSubstring("ddc-cg1-1"), "the message names the node")
		Expect(f.Checksum(ctx, target.SQL, target.Tables.Session)).To(Equal(checksum), "the other node answers")

		corrected := time.Now()
		use("be-conf")
		f.WaitRollout(ctx, ns, 10*time.Minute)
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		recorder.Stop()
		AddReportEntry("seconds from the correction to the end", int(time.Since(corrected).Seconds()))
		Expect(recorder.Replaced()).To(HaveEach("ddc-cg1-1"), "no other Pod is replaced")
		Expect(recorder.Lowest("ddc-cg1")).To(BeNumerically(">=", 1))
		Expect(before.Compare(f.Snapshot(ctx, ns))).To(Equal(framework.Changes{Replaced: []string{ns + "/ddc-cg1-1"}}))
		Expect(f.Checksum(ctx, target.SQL, target.Tables.Session)).To(Equal(checksum))
		for operation, stat := range load.Report(ctx, "a broken change", started) {
			Expect(stat.Outage).To(BeNumerically("<", 2*time.Minute), operation)
		}
		load.ExpectNoLostWrites(ctx)
	}, NodeTimeout(28*time.Minute))

	It("S4-07 takes the address of FoundationDB from the cluster or from a ConfigMap", func(ctx SpecContext) {
		f.Update(ctx, cluster, func() {})
		address := cluster.Spec.MetaService.FDB.Address
		Expect(address).NotTo(BeEmpty(), "the cluster names the address itself")
		Expect(f.Pod(ctx, ns, "ddc-ms-0").Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "FDB_ENDPOINT", Value: address}))
		load.WaitCalm(ctx) // The test before this one may have replaced a BE.
		before := f.Snapshot(ctx, ns)
		started := time.Now()

		By("naming a ConfigMap that does not exist")
		f.Update(ctx, cluster, func() {
			cluster.Spec.MetaService.FDB = dv1.FDB{ConfigMapNamespaceName: dv1.NamespaceName{Namespace: ns, Name: "fdb-config"}}
		})
		refused := f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonReconcileFailed, 2*time.Minute)
		AddReportEntry("what the cluster said", refused.Message)
		Expect(refused.Message).To(ContainSubstring("spec.metaService"))
		events, err := f.Events(ctx, ns, "FDBAddressNotConfiged")
		Expect(err).NotTo(HaveOccurred())
		Expect(events).To(ContainElement(And(ContainSubstring("fdb-config"), ContainSubstring("not found"))), "the event names what is missing")

		By("creating it with the same address")
		f.ConfigMap(ctx, ns, "fdb-config", "cluster-file", address)
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, ns))

		By("naming the address in the cluster again")
		f.Update(ctx, cluster, func() { cluster.Spec.MetaService.FDB = dv1.FDB{Address: address} })
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		load.ExpectNoFailures(ctx, "naming FoundationDB in another way", started)
	}, NodeTimeout(12*time.Minute))

	It("S4-06 keeps settings that were changed online, and the port of the meta service can change", func(ctx SpecContext) {
		frontends, backends := []string{"ddc-fe-0", "ddc-fe-1", "ddc-fe-2"}, []string{"ddc-cg1-0", "ddc-cg1-1", "ddc-cg2-0"}
		ask := func(pod, container, request string) string {
			GinkgoHelper()
			out, err := f.Exec(ctx, ns, pod, container, "curl -fsS --max-time 20 "+request)
			Expect(err).NotTo(HaveOccurred())
			return out
		}
		expectOnlineValues := func() {
			GinkgoHelper()
			for _, pod := range frontends {
				rows := f.Query(ctx, framework.Endpoint{Host: f.Pod(ctx, ns, pod).Status.PodIP}, "ADMIN SHOW FRONTEND CONFIG LIKE 'max_running_txn_num_per_db'")
				Expect(rows).To(HaveExactElements(HaveKeyWithValue("Value", "1234")), pod)
			}
			for _, pod := range backends {
				Expect(ask(pod, "compute", "'http://127.0.0.1:8040/api/show_config?conf_item=streaming_load_max_mb'")).To(ContainSubstring(`"20480"`), pod)
			}
		}
		for _, pod := range frontends {
			ask(pod, "fe", "-u root: 'http://127.0.0.1:8030/api/_set_config?max_running_txn_num_per_db=1234&persist=true&reset_persist=false'")
		}
		for _, pod := range backends {
			ask(pod, "compute", "-X POST 'http://127.0.0.1:8040/api/update_config?streaming_load_max_mb=20480&persist=true'")
		}
		expectOnlineValues()

		By("keeping them on the volumes from now on, which replaces every FE and BE")
		started := time.Now()
		f.Update(ctx, cluster, func() {
			cluster.Spec.RuntimeConfigPersistence = &dv1.RuntimeConfigPersistenceSpec{Enabled: true}
		})
		f.WaitRollout(ctx, ns, 25*time.Minute)
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		AddReportEntry("seconds to switch it on", int(time.Since(started).Seconds()))
		expectOnlineValues()

		By("changing the port of the meta service")
		config := &corev1.ConfigMap{}
		Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "ms-conf"}, config)).To(Succeed())
		before := f.Snapshot(ctx, ns)
		started = time.Now()
		f.Update(ctx, config, func() {
			changed := strings.Replace(config.Data["doris_cloud.conf"], "brpc_listen_port = 5000", "brpc_listen_port = 5100", 1)
			Expect(changed).NotTo(Equal(config.Data["doris_cloud.conf"]))
			config.Data["doris_cloud.conf"] = changed
		})
		f.Annotate(ctx, target, "config-version=2") // The Operator does not watch this ConfigMap.
		Eventually(ctx, func() (types.UID, error) {
			pod := &corev1.Pod{}
			err := f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "ddc-ms-0"}, pod)
			return pod.UID, client.IgnoreNotFound(err)
		}).WithTimeout(3*time.Minute).WithPolling(2*time.Second).ShouldNot(Or(BeEmpty(), Equal(before.Pods[ns+"/ddc-ms-0"])), "the Operator replaces the meta service")
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		AddReportEntry("seconds to change the port", int(time.Since(started).Seconds()))
		Expect(before.Compare(f.Snapshot(ctx, ns))).To(Equal(framework.Changes{Replaced: []string{ns + "/ddc-ms-0"}}), "FE and BE go on")
		service := &corev1.Service{}
		Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "ddc-ms"}, service)).To(Succeed())
		Expect(service.Spec.Ports).To(ConsistOf(
			HaveField("Port", int32(5100)),
			And(HaveField("Port", int32(5000)), HaveField("Name", "former-brpc-port")),
		), "FE and BE go on with the port that they know")
		load.WaitAnswers(ctx, started)
		for operation, stat := range load.Report(ctx, "changing the port of the meta service", started.Add(-10*time.Second)) {
			Expect(max(stat.Outage, stat.Slowest)).To(BeNumerically("<", time.Minute), operation)
		}

		By("replacing a BE, which has to find the meta service again")
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "ddc-cg1-1", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 6*time.Minute, target)
		expectOnlineValues()
		Expect(f.Checksum(ctx, target.SQL, target.Tables.Session)).To(Equal(checksum))
		load.ExpectNoLostWrites(ctx)
	}, NodeTimeout(50*time.Minute))

	It("S4-05 removes a compute group, and hands the work of a node over before it leaves", func(ctx SpecContext) {
		named := func(prefix string, names map[string]types.UID) []string {
			var found []string
			for name := range names {
				if strings.Contains(name, prefix) {
					found = append(found, strings.TrimPrefix(name, ns+"/"))
				}
			}
			slices.Sort(found)
			return found
		}
		By("removing cg2")
		claims := named("ddc-cg2-", f.Snapshot(ctx, ns).Volumes)
		Expect(claims).NotTo(BeEmpty())
		started := time.Now()
		f.Update(ctx, cluster, func() {
			Expect(cluster.Spec.ComputeGroups[1].UniqueId).To(Equal("cg2"))
			cluster.Spec.ComputeGroups = cluster.Spec.ComputeGroups[:1]
		})
		Eventually(ctx, func(g Gomega) {
			groups, err := f.SQL(ctx, target.SQL, "SHOW COMPUTE GROUPS")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(groups).To(HaveExactElements(HaveKeyWithValue("Name", "cg1")))
			backends, err := f.Backends(ctx, target.SQL)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(backends).NotTo(ContainElement(HaveField("Name", HavePrefix("ddc-cg2-"))))
			g.Expect(named("ddc-cg2-", f.Snapshot(ctx, ns).Pods)).To(BeEmpty())
		}).WithTimeout(5 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		AddReportEntry("seconds to remove the compute group", int(time.Since(started).Seconds()))
		Expect(named("ddc-cg2-", f.Snapshot(ctx, ns).Volumes)).To(Equal(claims), "the volumes stay until the user deletes them")
		_, err := f.Kubectl(ctx, append([]string{"-n", ns, "delete", "pvc", "--timeout=2m"}, claims...)...)
		Expect(err).NotTo(HaveOccurred())

		By("adding a node to cg1")
		started = time.Now()
		f.Update(ctx, cluster, func() {
			cluster.Spec.EnableDecommission = true
			cluster.Spec.ComputeGroups[0].Replicas = ptr.To[int32](3)
		})
		f.WaitRollout(ctx, ns, 10*time.Minute)
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		f.WaitServing(ctx, 5*time.Minute, target)
		// It has work to hand over when Doris has given it tablets.
		Eventually(ctx, func() ([]framework.Backend, error) { return f.Backends(ctx, target.SQL) }).WithTimeout(6*time.Minute).WithPolling(2*time.Second).
			Should(ContainElement(And(HaveField("Name", "ddc-cg1-2"), HaveField("Tablets", BeNumerically(">", 0)))), "tablets of the new node")
		AddReportEntry("seconds until the new node had tablets", int(time.Since(started).Seconds()))

		By("removing it again while clients read and write")
		recorder := f.Record(ctx, ns)
		started = time.Now()
		f.Update(ctx, cluster, func() { cluster.Spec.ComputeGroups[0].Replicas = ptr.To[int32](2) })
		f.WaitRollout(ctx, ns, 10*time.Minute) // Reconciled is True already while the node hands its work over.
		f.WaitReconciled(ctx, ns, 2*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		recorder.Stop()
		AddReportEntry("seconds to remove the node", int(time.Since(started).Seconds()))
		Expect(named("ddc-cg1-", f.Snapshot(ctx, ns).Pods)).To(Equal([]string{"ddc-cg1-0", "ddc-cg1-1"}))
		Expect(recorder.Replaced()).To(BeEmpty())
		load.ExpectNoFailures(ctx, "removing a node", started)
		load.ExpectNoLostWrites(ctx)
		Expect(f.Checksum(ctx, target.SQL, target.Tables.Session)).To(Equal(checksum))
	}, NodeTimeout(35*time.Minute))

	AfterAll(func(ctx SpecContext) {
		load.Stop(ctx)
		Expect(f.Events(ctx, ns, "ServiceReverted")).To(BeEmpty(), "S2-06 nobody has changed a Service by hand")
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(3*time.Minute))
})
