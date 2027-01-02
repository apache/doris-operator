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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// The daily work on a cluster with integrated storage. The tests share one
// cluster and run in this order.
var _ = Describe("integrated storage", Ordered, Label("dcr"), func() {
	var (
		ns       string
		cluster  *dorisv1.DorisCluster
		target   framework.Target
		load     *framework.Load
		checksum string
	)

	priority := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "rt-e2e-dcr"}, Value: 100000, Description: "For Pods with a volume, which cannot go to another zone."}
	// Two FEs in the same zone cannot move apart later, because their volumes stay there.
	otherZone := corev1.PodAffinityTerm{
		TopologyKey:   corev1.LabelTopologyZone,
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{dorisv1.OwnerReference: "dcr-fe"}},
	}

	BeforeAll(func(ctx SpecContext) {
		// Kubernetes creates no Pod of a class that is gone, so the class stays as long as the cluster.
		Expect(f.Client.Create(ctx, priority)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(f.Client.Delete(ctx, priority))).To(Succeed())
		}, NodeTimeout(time.Minute))
		ns = f.Namespace(ctx, "dcr", nil)
		cluster = f.CreateCluster(ctx, ns, "dcr", f.PreviousDorisVersion, func(c *dorisv1.DorisCluster) {
			c.Spec.FeSpec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: otherZone}},
			}}
		})
		target = framework.ClusterTarget(ns, "dcr")
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum = f.Checksum(ctx, target.SQL, "")
		load = f.StartLoad(ctx, ns, "load", target.SQL, framework.LoadOptions{})
	}, NodeTimeout(20*time.Minute))

	It("S3-09 stops at a wrong image and then replaces the nodes one by one", func(ctx SpecContext) {
		before := f.Snapshot(ctx, ns)
		f.Update(ctx, cluster, func() {
			cluster.Spec.FeSpec.Image = f.Image("fe", f.DorisVersion)
			cluster.Spec.BeSpec.Image = f.Image("be", f.DorisVersion+"-typo")
		})
		f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonImageIdentityBlocked, 4*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, ns))

		started := time.Now()
		recorder := f.Record(ctx, ns)
		f.SetClusterImage(ctx, cluster, f.DorisVersion)
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitImage(ctx, ns, f.DorisVersion, time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		recorder.Stop()
		AddReportEntry("seconds to change the Doris version", int(time.Since(started).Seconds()))

		replaced := recorder.Replaced()
		Expect(replaced).To(HaveLen(6), "every node is replaced once")
		Expect(replaced[:3]).To(HaveEach(HavePrefix("dcr-be-")), "the FEs follow when all BEs are done")
		Expect(recorder.Lowest("dcr-be")).To(BeNumerically(">=", 2))
		Expect(recorder.Lowest("dcr-fe")).To(BeNumerically(">=", 2))
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
		Expect(load.Report(ctx, "changing the version", started)["write"].Outage).To(BeNumerically("<", 3*time.Minute))
		load.ExpectNoLostWrites(ctx)
	}, NodeTimeout(30*time.Minute))

	It("S3-10 gives back a BE whose data has moved, and an observer with its volume", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, ns), time.Now()
		resize := func(frontends, backends int32) {
			GinkgoHelper()
			f.Update(ctx, cluster, func() {
				cluster.Spec.FeSpec.Replicas, cluster.Spec.BeSpec.Replicas = ptr.To(frontends), ptr.To(backends)
			})
			f.WaitReconciled(ctx, ns, 10*time.Minute)
			f.WaitMembers(ctx, target.SQL, int(frontends), int(backends), 3*time.Minute)
		}
		resize(4, 4)
		before.ExpectUntouched(f.Snapshot(ctx, ns), ns+"/dcr-be-3", ns+"/dcr-fe-3")
		members, err := f.Frontends(ctx, target.SQL)
		Expect(err).NotTo(HaveOccurred())
		Expect(members).To(ContainElement(And(HaveField("Name", "dcr-fe-3"), HaveField("Role", "OBSERVER"))))

		moving := time.Now()
		f.RetireBackend(ctx, target.SQL, "dcr-be-3", 15*time.Minute)
		AddReportEntry("seconds to move the data of a BE", int(time.Since(moving).Seconds()))
		resize(4, 3)
		_, err = f.Kubectl(ctx, "-n", ns, "delete", "pvc", "be-storage-dcr-be-3", "--timeout=2m")
		Expect(err).NotTo(HaveOccurred(), "the volume of the BE is left for the administrator")

		resize(3, 3)
		Eventually(ctx, func() ([]string, error) {
			claims := &corev1.PersistentVolumeClaimList{}
			err := f.Client.List(ctx, claims, client.InNamespace(ns))
			var names []string
			for _, claim := range claims.Items {
				names = append(names, claim.Name)
			}
			return names, err
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(ConsistOf(
			"fe-meta-dcr-fe-0", "fe-meta-dcr-fe-1", "fe-meta-dcr-fe-2", "be-storage-dcr-be-0", "be-storage-dcr-be-1", "be-storage-dcr-be-2"))
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
		load.ExpectNoFailures(ctx, "adding two nodes and giving them back", started)
	}, NodeTimeout(40*time.Minute))

	It("S3-02 S3-07 S3-11 replaces the FEs for a fixed heap, a priority and the zones", func(ctx SpecContext) {
		cloud := f.Provider != framework.ProviderKind
		loads := []*framework.Load{load}
		if cloud {
			// A new FE counts as ready when the load balancer sends requests to it, not earlier.
			_, err := f.Kubectl(ctx, "label", "namespace", ns, "elbv2.k8s.aws/pod-readiness-gate-inject=enabled")
			Expect(err).NotTo(HaveOccurred())
			balanced := f.StartLoad(ctx, ns, "balanced", target.SQL, framework.LoadOptions{Host: f.LoadBalancer(ctx, ns, "dcr-fe-service"), Table: "rt.balanced"})
			defer balanced.Stop(ctx)
			loads = append(loads, balanced)
		}

		started, recorder := time.Now(), f.Record(ctx, ns)
		f.Update(ctx, cluster, func() {
			cluster.Spec.FeSpec.HeapMemory = ptr.To(resource.MustParse("1280Mi"))
			cluster.Spec.FeSpec.PriorityClassName = priority.Name
			if cloud {
				cluster.Spec.FeSpec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{otherZone}}}
			}
		})
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		recorder.Stop()
		AddReportEntry("seconds to replace the FEs", int(time.Since(started).Seconds()))
		Expect(recorder.Replaced()).To(ConsistOf("dcr-fe-0", "dcr-fe-1", "dcr-fe-2"), "every FE once, and no BE")
		Expect(recorder.Lowest("dcr-fe")).To(BeNumerically(">=", 2))
		zones := map[string]bool{}
		for _, name := range []string{"dcr-fe-0", "dcr-fe-1", "dcr-fe-2"} {
			pod := f.Pod(ctx, ns, name)
			Expect(f.HeapLimit(ctx, ns, name)).To(BeEquivalentTo(1280<<20), "heapMemory wins over the heap in fe.conf")
			Expect(pod.Spec.Priority).To(HaveValue(Equal(priority.Value)))
			zones[f.Node(ctx, pod).Labels[corev1.LabelTopologyZone]] = true
		}
		if cloud {
			Expect(zones).To(HaveLen(3), "zones of the FEs")
		}
		for _, l := range loads {
			for operation, stat := range l.Report(ctx, "replacing the FEs", started) {
				Expect(stat.Outage).To(BeNumerically("<", 3*time.Minute), operation)
			}
		}
	}, NodeTimeout(30*time.Minute))

	It("S3-05 reads a shared volume on every node and cannot write to it", func(ctx SpecContext) {
		if f.SharedStorageClass == "" {
			Skip("SHARED_STORAGE_CLASS is empty: no volumes for several nodes")
		}
		checksumOfFile := f.ShareFile(ctx, ns, "drivers")
		f.Update(ctx, cluster, func() {
			cluster.Spec.SharedPersistentVolumeClaims = []dorisv1.SharedPersistentVolumeClaim{{
				PersistentVolumeClaimName: "drivers", MountPath: "${DORIS_HOME}/jdbc_drivers", ReadOnly: true, SupportComponents: []dorisv1.ComponentType{dorisv1.Component_FE, dorisv1.Component_BE},
			}}
		})
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		for _, component := range []string{"fe", "be"} {
			for i := range 3 {
				pod, file := fmt.Sprintf("dcr-%s-%d", component, i), "/opt/apache-doris/"+component+"/jdbc_drivers/"+framework.SharedFile
				out, err := f.Exec(ctx, ns, pod, component, "sha256sum "+file)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(HavePrefix(checksumOfFile+" "), pod)
				_, err = f.Exec(ctx, ns, pod, component, "touch "+file)
				Expect(err).To(MatchError(ContainSubstring("Read-only file system")), pod)
			}
		}
	}, NodeTimeout(35*time.Minute))

	It("S3-04 grows the BE volumes twice without replacing a node", func(ctx SpecContext) {
		requireCloud("the volumes of kind cannot grow")
		before, started := f.Snapshot(ctx, ns), time.Now()
		// What the cluster says about the expansion, each text once and with the seconds since the start.
		var said []string
		defer func() { AddReportEntry("what the cluster said", strings.Join(said, "\n")) }()
		observe := func() (*metav1.Condition, error) {
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)
			state := meta.FindStatusCondition(cluster.Status.Conditions, condition.VolumeExpansion)
			if err != nil || state == nil || state.ObservedGeneration != cluster.Generation {
				return nil, err
			}
			if text := state.Reason + ": " + state.Message; len(said) == 0 || !strings.HasSuffix(said[len(said)-1], " "+text) {
				said = append(said, fmt.Sprintf("+%d %s", int(time.Since(started).Seconds()), text))
			}
			return state, nil
		}
		for _, size := range []string{"15Gi", "20Gi"} {
			f.Update(ctx, cluster, func() {
				cluster.Spec.BeSpec.PersistentVolumes[0].PersistentVolumeClaimSpec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(size)
			})
			// The second change comes at once. AWS accepts it only when the first is done, so the cluster has to say that it waits.
			Eventually(ctx, observe).WithTimeout(time.Minute).WithPolling(2*time.Second).ShouldNot(BeNil(), "the state of the expansion to %s", size)
		}
		Eventually(ctx, func() ([]string, error) {
			state, err := observe()
			if err != nil {
				return nil, err
			}
			if state != nil && state.Reason == "ExpansionFailed" {
				return nil, StopTrying("a refusal that Kubernetes repeats is no failure: " + state.Message)
			}
			claims := &corev1.PersistentVolumeClaimList{}
			err = f.Client.List(ctx, claims, client.InNamespace(ns))
			var sizes []string
			for _, claim := range claims.Items {
				if strings.HasPrefix(claim.Name, "be-storage-") {
					sizes = append(sizes, claim.Status.Capacity.Storage().String())
				}
			}
			return sizes, err
		}).WithTimeout(90 * time.Minute).WithPolling(5 * time.Second).Should(HaveEach("20Gi"))
		AddReportEntry("seconds to grow the volumes twice", int(time.Since(started).Seconds()))
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		Eventually(ctx, observe).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(HaveField("Reason", "Expanded"))
		if f.Provider == framework.ProviderAWS {
			Expect(said).To(ContainElement(And(ContainSubstring(" Expanding: "), ContainSubstring("Kubernetes will try again: "))), "AWS refuses the second change at first")
		}
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		size, err := f.Exec(ctx, ns, "dcr-be-0", "be", "df -BG --output=size /opt/apache-doris/be/storage | tail -1 | tr -dc 0-9")
		Expect(err).NotTo(HaveOccurred())
		Expect(size).To(BeElementOf("19", "20"), "the size in GiB that Doris sees")
		load.ExpectNoFailures(ctx, "growing the volumes", started)
	}, NodeTimeout(100*time.Minute))

	It("S3-08 answers queries, writes and Stream Load through the load balancers", func(ctx SpecContext) {
		requireCloud("kind has no load balancer")
		fe, be := f.LoadBalancer(ctx, ns, "dcr-fe-service"), f.LoadBalancer(ctx, ns, "dcr-be-service")
		through := f.StartLoad(ctx, ns, "load-balanced", target.SQL, framework.LoadOptions{Host: fe, Table: "rt.balanced"})
		f.MustSQL(ctx, target.SQL, `CREATE TABLE rt.loaded (k BIGINT, v VARCHAR(16)) DUPLICATE KEY(k) DISTRIBUTED BY HASH(k) BUCKETS 4 PROPERTIES('replication_num'='3')`)
		for i, address := range []string{fe + ":8030", be + ":8040"} {
			out, err := f.StreamLoad(ctx, target.SQL, address, "rt", "loaded", 100000)
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring(`"Status": "Success"`), "Stream Load to %s", address)
			Expect(f.MustSQL(ctx, target.SQL, "SELECT COUNT(*) AS n FROM rt.loaded")[0]["n"]).To(Equal(fmt.Sprint((i + 1) * 100000)))
		}
		through.ExpectNoFailures(ctx, "a quiet minute", time.Now().Add(-time.Minute))
		through.Stop(ctx)
	}, NodeTimeout(20*time.Minute))

	It("S2-06 reverts what people change in a Service and leaves alone what the load balancer writes", func(ctx SpecContext) {
		Expect(f.Events(ctx, ns, "ServiceReverted")).To(BeEmpty(), "nobody has changed a Service by hand")
		versions := func() (map[string]string, error) {
			services, found := &corev1.ServiceList{}, map[string]string{}
			err := f.Client.List(ctx, services, client.InNamespace(ns))
			for _, service := range services.Items {
				found[service.Name] = service.ResourceVersion
			}
			return found, err
		}
		before, started := f.Snapshot(ctx, ns), time.Now()
		settled, err := versions()
		Expect(err).NotTo(HaveOccurred())
		Consistently(ctx, versions).WithTimeout(time.Minute).WithPolling(5*time.Second).Should(Equal(settled), "no controller writes again and again")

		service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "dcr-fe-service"}}
		port := func() int32 {
			for _, p := range service.Spec.Ports {
				if p.Name == "http-port" {
					return p.Port
				}
			}
			return 0
		}
		f.Update(ctx, service, func() {
			for i := range service.Spec.Ports {
				if service.Spec.Ports[i].Name == "http-port" {
					service.Spec.Ports[i].Port = 18030
				}
			}
		})
		Expect(port()).To(BeEquivalentTo(18030))
		Eventually(ctx, func() (int32, error) {
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(service), service)
			return port(), err
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(BeEquivalentTo(8030))

		set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "dcr-be"}}
		for _, object := range []client.Object{service, set} {
			f.Update(ctx, object, func() { object.SetOwnerReferences(nil) })
		}
		f.WaitEvent(ctx, target, "OwnerRestored", time.Minute)
		for _, object := range []client.Object{service, set} {
			Eventually(ctx, func() ([]metav1.OwnerReference, error) {
				err := f.Client.Get(ctx, client.ObjectKeyFromObject(object), object)
				return object.GetOwnerReferences(), err
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(ConsistOf(HaveField("UID", cluster.UID)), object.GetName())
		}

		f.WaitServing(ctx, time.Minute, target)
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		Expect(f.Events(ctx, ns, "ServiceReverted")).To(Or(BeEmpty(), HaveLen(1)), "nothing but the change by hand was reverted")

		fe := &corev1.Pod{}
		Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "dcr-fe-0"}, fe)).To(Succeed())
		if len(fe.Spec.ReadinessGates) == 0 {
			load.ExpectNoFailures(ctx, "changing objects by hand", started)
			return
		}
		// The AWS Load Balancer Controller replaces the target group of a port that changes and comes back.
		// Pods with its readiness gate wait for the new one, so for about half a minute no FE is ready.
		for operation, stat := range load.Report(ctx, "changing objects by hand, with a readiness gate", started) {
			Expect(stat.Outage).To(BeNumerically("<", time.Minute), "%s: %s", operation, stat)
		}
	}, NodeTimeout(10*time.Minute))

	// Runs after the test above, which changes the port.
	It("S2-06 reports the change of a Service that it reverted", func(ctx SpecContext) {
		Expect(f.Events(ctx, ns, "ServiceReverted")).To(HaveLen(1))
	}, NodeTimeout(10*time.Minute)) // the cleanup of the cluster counts too

	AfterAll(func(ctx SpecContext) {
		load.Stop(ctx)
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(3*time.Minute))
})
