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
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// bareStatefulSet has a container without resources. Pod Security only warns about it, so a rejection comes from the
// policy of the company.
const bareStatefulSet = `{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": {"name": "bare"}, "spec": {"serviceName": "bare", "selector": {"matchLabels": {"app": "bare"}},
"template": {"metadata": {"labels": {"app": "bare"}}, "spec": {"containers": [{"name": "bare", "image": "bare"}]}}}}`

// anyPool lets a Pod run on the nodes of every pool that has a taint.
var anyPool = []corev1.Toleration{{Key: "doris-rt/pool", Operator: corev1.TolerationOpExists}}

// privileged lists the containers of a namespace that run with all privileges.
func privileged(ctx SpecContext, namespace string) []string {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(f.Client.List(ctx, pods, client.InNamespace(namespace))).To(Succeed())
	var found []string
	for _, pod := range pods.Items {
		for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
			if security := container.SecurityContext; security != nil && ptr.Deref(security.Privileged, false) {
				found = append(found, container.Name)
			}
		}
	}
	return found
}

func expectUser(ctx SpecContext, namespace, pod, container string) {
	GinkgoHelper()
	Expect(f.Exec(ctx, namespace, pod, container, "id -u")).To(HavePrefix("10001"))
}

var _ = Describe("without root", Label("nonroot"), func() {
	It("S5-01 runs on nodes with a read-only system in a restricted namespace", func(ctx SpecContext) {
		ns := f.Namespace(ctx, "restricted", map[string]string{"pod-security.kubernetes.io/enforce": "restricted"})
		vars := map[string]string{"NAME": "nr", "NAMESPACE": ns, "POOL": f.ReadOnlyPool, "BACKENDS": "3", "BACKEND_CPU": "1", "WORKLOAD_GROUPS": "false"}
		report, err := f.Preflight(ctx, "dcr-nonroot.yaml", vars)
		AddReportEntry("preflight", report)
		Expect(err).NotTo(HaveOccurred())

		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-nonroot.yaml", vars, cluster)
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		target := framework.ClusterTarget(ns, "nr")
		f.WaitServing(ctx, 3*time.Minute, target)
		system := f.Node(ctx, f.Pod(ctx, ns, "nr-be-0")).Status.NodeInfo.OSImage
		AddReportEntry("system of the node", system)
		if f.Provider == framework.ProviderAWS {
			Expect(system).To(ContainSubstring("Bottlerocket"))
		}
		expectUser(ctx, ns, "nr-fe-0", "fe")
		expectUser(ctx, ns, "nr-be-0", "be")
		Expect(privileged(ctx, ns)).To(BeEmpty())

		f.Seed(ctx, target.SQL, target.Tables)
		checksum := f.Checksum(ctx, target.SQL, "")
		_, err = f.Kubectl(ctx, "-n", ns, "delete", "pod", "nr-be-1", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 5*time.Minute, target)
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
	}, NodeTimeout(35*time.Minute))

	It("S5-02 fits into a namespace with the rules of a company", func(ctx SpecContext) {
		ns := f.Namespace(ctx, "company", map[string]string{"pod-security.kubernetes.io/enforce": "restricted"})
		f.ApplyManifest(ctx, "company-rules.yaml", map[string]string{"NAMESPACE": ns})
		DeferCleanup(func(ctx SpecContext) error {
			_, err := f.Kubectl(ctx, "delete", "validatingadmissionpolicybinding,validatingadmissionpolicy", ns, "--ignore-not-found", "--timeout=1m")
			return err
		}, NodeTimeout(2*time.Minute))
		By("proving that the policy rejects a container without resources")
		Eventually(ctx, func() error {
			_, err := framework.Run(ctx, bareStatefulSet, "kubectl", "-n", ns, "create", "--dry-run=server", "-f", "-")
			return err
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(MatchError(ContainSubstring("every container needs resources")))

		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-nonroot.yaml", map[string]string{"NAME": "nr", "NAMESPACE": ns, "POOL": f.PreparedPool, "BACKENDS": "3", "BACKEND_CPU": "1", "WORKLOAD_GROUPS": "false"}, cluster)
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		target := framework.ClusterTarget(ns, "nr")
		f.WaitServing(ctx, 3*time.Minute, target)
		Expect(privileged(ctx, ns)).To(BeEmpty())
		f.Seed(ctx, target.SQL, target.Tables)
		checksum := f.Checksum(ctx, target.SQL, "")

		By("replacing a Pod, for which the quota has no room to spare")
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "nr-be-1", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 5*time.Minute, target)
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
	}, NodeTimeout(30*time.Minute))

	It("S5-04 limits the CPU of a workload group while Doris has no privileges", func(ctx SpecContext) {
		ns := f.Namespace(ctx, "cpu", nil) // The helper needs privileges, so the namespace cannot be restricted.
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-nonroot.yaml", map[string]string{"NAME": "cpu", "NAMESPACE": ns, "POOL": f.PreparedPool, "BACKENDS": "1", "BACKEND_CPU": "4", "WORKLOAD_GROUPS": "true"}, cluster)
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		target := framework.ClusterTarget(ns, "cpu")
		target.Tables.Replicas = 1
		f.WaitServing(ctx, 3*time.Minute, target)
		pod := f.Pod(ctx, ns, "cpu-be-0")
		Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))
		Expect(privileged(ctx, ns)).To(ConsistOf("doris-cgroup-helper"))
		expectUser(ctx, ns, "cpu-be-0", "be")

		f.Seed(ctx, target.SQL, target.Tables)
		f.MustSQL(ctx, target.SQL, "CREATE WORKLOAD GROUP IF NOT EXISTS tenth PROPERTIES('max_cpu_percent'='10%')")
		groups := map[string]string{}
		// FE tells BE about new groups every 30 seconds. Until then their queries run without the limit.
		Eventually(ctx, func() (map[string]string, error) {
			rows, err := f.SQL(ctx, target.SQL, "SELECT g.NAME AS name, g.ID AS id FROM information_schema.workload_group_resource_usage u JOIN information_schema.workload_groups g ON u.WORKLOAD_GROUP_ID = g.ID")
			for _, row := range rows {
				groups[row["name"]] = row["id"]
			}
			return groups, err
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(And(HaveKey("tenth"), HaveKey("normal")))

		var queries sync.WaitGroup
		ends := make([]string, 2)
		for i, group := range []string{"tenth", "normal"} {
			queries.Add(1)
			go func() {
				defer queries.Done()
				started := time.Now()
				// It ends with a timeout. That is enough to keep the CPU busy.
				_, err := f.SQL(ctx, target.SQL, fmt.Sprintf(`SET workload_group='%s'; SET query_timeout=30; SET parallel_pipeline_task_num=8;
SELECT MAX(murmur_hash3_64(md5(concat(v, CAST(x.number AS STRING))))) FROM rt.fixed CROSS JOIN numbers('number'='100000') x;`, group))
				ends[i] = fmt.Sprintf("%s after %ds: %v", group, int(time.Since(started).Seconds()), err)
			}()
		}
		time.Sleep(5 * time.Second)
		usage := f.GroupCPU(ctx, pod)
		queries.Wait()
		AddReportEntry("cores used by workload group ID", fmt.Sprintf("%v, groups %v", usage, groups))
		AddReportEntry("how the queries ended", strings.Join(ends, "\n"))
		Expect(usage).To(HaveKeyWithValue(groups["tenth"], BeNumerically("~", 0.4, 0.08)), "10% of 4 cores")
		// BE creates the group "normal" as number 1 before FE tells it the real ID. The cgroup keeps this name.
		Expect(usage).To(HaveKeyWithValue("1", BeNumerically(">", 2)), "the rest is for the other query")
	}, NodeTimeout(25*time.Minute))

	It("S5-05 changes the owner of a million files once", func(ctx SpecContext) {
		const files = "/opt/apache-doris/be/storage/release-e2e"
		ns := f.Namespace(ctx, "files", nil)
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "files", "NAMESPACE": ns, "BACKENDS": "2"}, cluster)
		// ext4 has one inode for every 16 KiB, so a volume of 10 GiB is too small for a million files.
		cluster.Spec.BeSpec.PersistentVolumes[0].PersistentVolumeClaimSpec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("30Gi")
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		target := framework.ClusterTarget(ns, "files")
		target.Tables.Replicas = 2
		f.WaitServing(ctx, 3*time.Minute, target)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum := f.Checksum(ctx, target.SQL, "")
		nodes := []string{"files-be-0", "files-be-1"}
		failures := make([]error, len(nodes))
		var creating sync.WaitGroup
		for i, node := range nodes {
			creating.Add(1)
			go func() {
				defer creating.Done()
				_, failures[i] = f.Exec(ctx, ns, node, "be", "for d in $(seq 100); do mkdir -p "+files+"/$d && cd "+files+"/$d && seq 10000 | xargs touch || exit 1; done")
			}()
		}
		creating.Wait()
		Expect(failures).To(HaveEach(BeNil()))

		started := time.Now()
		f.SetClusterImage(ctx, cluster, f.DorisVersion+"-ubi9")
		f.WaitReconciled(ctx, ns, 40*time.Minute)
		f.WaitImage(ctx, ns, f.DorisVersion+"-ubi9", 5*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		AddReportEntry("seconds to change to the image without root", int(time.Since(started).Seconds()))
		first := map[string]int{}
		for _, node := range nodes {
			pod := f.Pod(ctx, ns, node)
			first[node] = total(framework.InitSeconds(pod))
			AddReportEntry("seconds of the init containers of "+node, framework.InitSeconds(pod))
			expectUser(ctx, ns, node, "be")
			other, err := f.Exec(ctx, ns, node, "be", "find "+files+" ! -user 10001 | head -3; find "+files+" -type f | wc -l")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(other)).To(Equal("1000000"), "every file belongs to the new user")
		}
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))

		By("restarting a BE, which must not start over")
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "files-be-1", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 10*time.Minute, target)
		again := framework.InitSeconds(f.Pod(ctx, ns, "files-be-1"))
		AddReportEntry("seconds of the init containers after a restart", again)
		Expect(total(again)).To(BeNumerically("<=", max(10, first["files-be-1"]/2)))
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
	}, NodeTimeout(75*time.Minute))

	It("S5-06 stops before it breaks a cluster that the namespace no longer allows to run as root", func(ctx SpecContext) {
		ns := f.Namespace(ctx, "tightened", nil)
		wanted := &dorisv1.DorisCluster{}
		f.Load("dcr-nonroot.yaml", map[string]string{"NAME": "old", "NAMESPACE": ns, "POOL": f.PreparedPool, "BACKENDS": "1", "BACKEND_CPU": "1", "WORKLOAD_GROUPS": "false"}, wanted)
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "old", "NAMESPACE": ns, "BACKENDS": "1", "NODE_SELECTOR": fmt.Sprintf("{doris-rt/pool: %q}", f.PreparedPool)}, cluster)
		cluster.Spec.FeSpec.Tolerations, cluster.Spec.BeSpec.Tolerations = anyPool, anyPool
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		target := framework.ClusterTarget(ns, "old")
		target.Tables.Replicas = 1
		f.WaitServing(ctx, 3*time.Minute, target)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum := f.Checksum(ctx, target.SQL, "")

		By("tightening the namespace and changing to the image without root")
		_, err := f.Kubectl(ctx, "label", "namespace", ns, "pod-security.kubernetes.io/enforce=restricted")
		Expect(err).NotTo(HaveOccurred())
		before := f.Snapshot(ctx, ns)
		f.Update(ctx, cluster, func() {
			fe, be := cluster.Spec.FeSpec, cluster.Spec.BeSpec
			fe.Image, fe.SecurityContext, fe.ContainerSecurityContext = wanted.Spec.FeSpec.Image, wanted.Spec.FeSpec.SecurityContext, wanted.Spec.FeSpec.ContainerSecurityContext
			be.Image, be.SecurityContext, be.ContainerSecurityContext = wanted.Spec.BeSpec.Image, wanted.Spec.BeSpec.SecurityContext, wanted.Spec.BeSpec.ContainerSecurityContext
			be.SystemInitMode = wanted.Spec.BeSpec.SystemInitMode
		})
		// Before the Operator changes the owner of the files, it asks a Pod which user the old image has. The namespace
		// rejects that Pod already.
		blocked := f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonImageIdentityBlocked, 2*time.Minute, condition.ReasonVolumePermissionMigrationBlocked)
		AddReportEntry("what the cluster says", blocked.Reason+": "+blocked.Message)
		Expect(blocked.Message).To(And(ContainSubstring("violates PodSecurity"), ContainSubstring("VerifyOnly")), "the reason and the way out")
		Expect(f.Events(ctx, ns, blocked.Reason)).NotTo(BeEmpty())
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum), "the old nodes answer")
		before.ExpectUntouched(f.Snapshot(ctx, ns))

		By("declaring that the volumes are prepared")
		stop := f.OwnVolumes(ctx, ns, 10001)
		DeferCleanup(stop)
		f.Update(ctx, cluster, func() {
			prepared := &dorisv1.VolumePermissionMigration{Mode: ptr.To("VerifyOnly"), Source: &dorisv1.VolumePermissionIdentity{}, Target: &dorisv1.VolumePermissionIdentity{UID: 10001, GID: 10001}}
			cluster.Spec.FeSpec.VolumePermissionMigration, cluster.Spec.BeSpec.VolumePermissionMigration = prepared, prepared
		})
		f.WaitImage(ctx, ns, f.DorisVersion+"-ubi9", 15*time.Minute)
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		stop()
		f.WaitServing(ctx, 3*time.Minute, target)
		expectUser(ctx, ns, "old-fe-0", "fe")
		expectUser(ctx, ns, "old-be-0", "be")
		Expect(privileged(ctx, ns)).To(BeEmpty())
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
	}, NodeTimeout(45*time.Minute))

	It("S5-07 keeps the replicas on amd64 and arm64 equal", func(ctx SpecContext) {
		requireCloud("the nodes of kind have one architecture")
		ns := f.Namespace(ctx, "mixed", nil)
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-nonroot.yaml", map[string]string{"NAME": "mixed", "NAMESPACE": ns, "POOL": f.PreparedPool, "BACKENDS": "2", "BACKEND_CPU": "1", "WORKLOAD_GROUPS": "false"}, cluster)
		be := cluster.Spec.BeSpec
		be.NodeSelector, be.Tolerations = nil, anyPool
		be.Affinity = &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "doris-rt/pool", Operator: corev1.NodeSelectorOpIn, Values: []string{f.PreparedPool, f.ArmPool}}},
			}}}},
			PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   corev1.LabelArchStable,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.doris.ownerreference/name": "mixed-be"}},
			}}},
		}
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		target := framework.ClusterTarget(ns, "mixed")
		target.Tables.Replicas = 2
		f.WaitServing(ctx, 3*time.Minute, target)
		Expect(machines(ctx, ns, "be", "mixed-be-0", "mixed-be-1")).To(ConsistOf("x86_64", "aarch64"))

		f.Seed(ctx, target.SQL, target.Tables)
		// Each BE has one replica of every tablet, and a query reads the replica with this number.
		Expect(f.Checksum(ctx, target.SQL, "SET use_fix_replica=1;")).To(Equal(f.Checksum(ctx, target.SQL, "SET use_fix_replica=0;")))
	}, NodeTimeout(35*time.Minute))

	It("S5-07 reads the same data in S3 from amd64 and arm64", func(ctx SpecContext) {
		requireCloud("the nodes of kind have one architecture")
		ns := f.Namespace(ctx, "mixed-ddc", nil)
		store := f.StartStorage(ctx, ns, f.FDBImage)
		f.CreateDisaggregated(ctx, ns, "ddc", f.DorisVersion, func(cluster *dv1.DorisDisaggregatedCluster) {
			cluster.Spec.FeSpec.Replicas, cluster.Spec.FeSpec.ElectionNumber = ptr.To(int32(1)), ptr.To(int32(1))
			cluster.Spec.ComputeGroups[0].Replicas = ptr.To(int32(1))
			arm := &cluster.Spec.ComputeGroups[1]
			arm.NodeSelector, arm.Tolerations = map[string]string{"doris-rt/pool": f.ArmPool}, anyPool
			arm.Image = f.Image("be", f.DorisVersion+"-ubi9") // The one that a registry needs for both architectures anyway, see the case above.
		})
		target := framework.DisaggregatedTarget(ns, "ddc", "cg1")
		f.WaitReconciled(ctx, ns, 15*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		Expect(machines(ctx, ns, "compute", "ddc-cg1-0", "ddc-cg2-0")).To(Equal([]string{"x86_64", "aarch64"}))
		f.CreateVault(ctx, target.SQL, store)
		f.Seed(ctx, target.SQL, target.Tables)
		Expect(f.Checksum(ctx, target.SQL, "USE @cg2;")).To(Equal(f.Checksum(ctx, target.SQL, "USE @cg1;")))
	}, NodeTimeout(40*time.Minute))

	It("S5-08 says what a node lacks that nobody prepared, and prepares it if it may", func(ctx SpecContext) {
		pool := f.ElasticPool
		if f.Provider == framework.ProviderKind {
			pool = f.PreparedPool
		}
		ns := f.Namespace(ctx, "unprepared", nil)
		f.ForgetPreparation(ctx, f.HoldNode(ctx, pool))
		report, err := f.Preflight(ctx, "dcr-nonroot.yaml", map[string]string{"NAME": "raw", "NAMESPACE": ns, "POOL": pool, "BACKENDS": "1", "BACKEND_CPU": "1", "WORKLOAD_GROUPS": "false"})
		AddReportEntry("preflight for systemInitMode NodePrepared", report)
		Expect(err).To(HaveOccurred())
		Expect(report).To(MatchRegexp(`(?m)^\[BLOCKED\] .*vm\.max_map_count=524288, .*to at least 2000000`))

		By("letting the Operator prepare the node, which is the default")
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "raw", "NAMESPACE": ns, "BACKENDS": "1", "NODE_SELECTOR": fmt.Sprintf("{doris-rt/pool: %q}", pool)}, cluster)
		cluster.Spec.FeSpec.Tolerations, cluster.Spec.BeSpec.Tolerations = anyPool, anyPool
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, framework.ClusterTarget(ns, "raw"))
		Expect(f.Exec(ctx, ns, "raw-be-0", "be", "cat /proc/sys/vm/max_map_count")).To(Equal("2000000\n"))
	}, NodeTimeout(30*time.Minute))
})

// machines returns the hardware names of the nodes that Pods run on, as Doris sees them.
func machines(ctx SpecContext, namespace, container string, pods ...string) []string {
	GinkgoHelper()
	var names []string
	for _, pod := range pods {
		name, err := f.Exec(ctx, namespace, pod, container, "uname -m")
		Expect(err).NotTo(HaveOccurred())
		names = append(names, strings.TrimSpace(name))
	}
	return names
}

func total(seconds map[string]int) int {
	sum := 0
	for _, s := range seconds {
		sum += s
	}
	return sum
}
