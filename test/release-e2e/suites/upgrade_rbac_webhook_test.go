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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// helmTakesOver is what Helm needs for an Operator that was installed from the
// manifest: kubectl owns the fields until Helm forces them.
var helmTakesOver = []string{"--take-ownership", "--skip-crds", "--force-conflicts"}

var _ = Describe("installation", Label("install"), func() {
	BeforeEach(func(ctx SpecContext) {
		if !f.OperatorInstalled(ctx) {
			f.InstallOperatorChart(ctx, f.OperatorVersion)
		}
	}, NodeTimeout(8*time.Minute))

	It("S1-01 installs the candidate from the repository of the company", func(ctx SpecContext) {
		tag := framework.OperatorTag(f.OperatorVersion)
		for _, manifest := range []string{"operator.yaml", "disaggregated-operator.yaml"} {
			Expect(f.SourceFile(ctx, f.OperatorVersion, "config/operator/"+manifest)).To(ContainSubstring("apache/doris:"+tag), manifest)
		}
		values, err := framework.Run(ctx, "", "helm", "show", "values", f.Chart("doris-operator", f.OperatorVersion))
		Expect(err).NotTo(HaveOccurred())
		Expect(values).To(ContainSubstring("tag: " + tag))

		Expect(f.OperatorImages(ctx)).To(ConsistOf(f.Repository + ":" + tag))
		version := f.OperatorVersionOutput(ctx)
		AddReportEntry("the Operator says", version)
		Expect(version).To(ContainSubstring("version=" + f.OperatorVersion))
		if f.Commit != "" {
			Expect(version).To(ContainSubstring("commit=" + f.Commit))
		}
	}, NodeTimeout(5*time.Minute))

	It("S1-03 gives the Operator no right to extend its own permissions", func(ctx SpecContext) {
		Expect(f.OperatorMay(ctx, "create", "statefulsets.apps")).To(BeTrue())
		for _, resource := range []string{"clusterroles", "clusterrolebindings", "roles", "rolebindings", "validatingwebhookconfigurations", "mutatingwebhookconfigurations"} {
			for _, verb := range []string{"create", "update", "patch"} {
				Expect(f.OperatorMay(ctx, verb, resource)).To(BeFalse(), "%s %s", verb, resource)
			}
		}

		pod := f.OperatorPod(ctx)
		Expect(pod.Spec.SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
		Expect(pod.Spec.SecurityContext.SeccompProfile).To(HaveValue(HaveField("Type", corev1.SeccompProfileTypeRuntimeDefault)))
		Expect(pod.Spec.Containers).To(HaveLen(1), "kubectl logs needs no -c")
		Expect(pod.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
		Expect(pod.Spec.Containers[0].SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
	}, NodeTimeout(2*time.Minute))
})

// The webhook is off unless the administrator turns it on. Kubernetes accepts
// everything while it cannot reach the webhook, so only a rejection proves that
// it works. In EKS the control plane is outside the cluster, and security groups
// are in between.
var _ = Describe("validation webhook", Ordered, Serial, Label("webhook"), func() {
	var (
		dcr *dorisv1.DorisCluster
		ddc *dv1.DorisDisaggregatedCluster
	)

	BeforeAll(func(ctx SpecContext) {
		if !f.OperatorInstalled(ctx) {
			f.InstallOperatorChart(ctx, f.OperatorVersion)
		}
		ns := f.Namespace(ctx, "webhook", nil)
		dcr, ddc = &dorisv1.DorisCluster{}, &dv1.DorisDisaggregatedCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "dcr", "NAMESPACE": ns, "BACKENDS": "1"}, dcr)
		f.Load("ddc.yaml", map[string]string{"NAME": "ddc", "NAMESPACE": ns, "SERVICE_ACCOUNT": "default", "FE_SERVICE": f.ServiceSettings()}, ddc)
		f.TurnOnValidation(ctx)
	}, NodeTimeout(12*time.Minute))

	It("S1-04 rejects wrong clusters, also after the certificate was renewed", func(ctx SpecContext) {
		create := func(cluster client.Object) error {
			return f.Client.Create(ctx, cluster.DeepCopyObject().(client.Object), client.DryRunAll)
		}
		Expect(create(dcr)).To(Succeed(), "a right cluster")
		Expect(create(ddc)).To(Succeed(), "a right cluster")

		wrong, wrongToo := dcr.DeepCopy(), ddc.DeepCopy()
		wrong.Spec.AdminUser = &dorisv1.AdminUser{Name: "admin", Password: "x"}
		wrongToo.Spec.AdminUser = &dv1.AdminUser{Name: "admin", Password: "x"}
		expectRejected := func() {
			GinkgoHelper()
			for name, cluster := range map[string]client.Object{"vdoriscluster.kb.io": wrong, "vdorisdisaggregatedcluster.kb.io": wrongToo} {
				Eventually(ctx, func() error { return create(cluster) }).WithTimeout(time.Minute).WithPolling(2 * time.Second).
					Should(MatchError(And(ContainSubstring(name+`" denied the request`), ContainSubstring("adminUser.name"))))
			}
		}
		expectRejected()

		operator := f.Snapshot(ctx, framework.OperatorNamespace)
		f.RenewValidationCertificate(ctx)
		expectRejected()
		operator.ExpectUntouched(f.Snapshot(ctx, framework.OperatorNamespace))
	}, NodeTimeout(10*time.Minute))

	// The Operator runs a cluster with one FE, whether or not electionNumber is
	// set. It also writes to each new cluster itself, so a rejected change keeps
	// the cluster from ever starting.
	It("S1-04 accepts changes of a cluster with one FE and no electionNumber", func(ctx SpecContext) {
		dcr.Spec.FeSpec.ElectionNumber = nil
		// A paused cluster needs no Pods, and its changes are validated all the same.
		dcr.Annotations = map[string]string{dorisv1.AnnotationReconcilePaused: "true"}
		Expect(f.Client.Create(ctx, dcr)).To(Succeed())
		f.Update(ctx, dcr, func() { dcr.Spec.BeSpec.Replicas = ptr.To[int32](2) })
	}, NodeTimeout(2*time.Minute))
})

// These tests replace the Operator of the whole Kubernetes cluster, so nothing
// else may use it at the same time. With EXISTING_NAMESPACES they upgrade
// clusters that somebody else set up with the previous version, and stop there.
var _ = Describe("upgrade from the manifest of the previous version", Ordered, Serial, Label("upgrade", "upgrade-manifest"), func() {
	var (
		targets    []framework.Target
		namespaces []string
		loads      []*framework.Load
		checksums  map[string]string
		dcr        *dorisv1.DorisCluster
		ddc        *dv1.DorisDisaggregatedCluster
		// permissions holds the rights that the previous version lacks to change clusters after a return.
		permissions string
	)
	own := func() {
		if len(f.Existing) > 0 {
			Skip("only for clusters of the test")
		}
	}
	// The cluster definition gives up the first annotation while the previous version runs, which never takes one back.
	const annotationPrefix, givenUp, inUse = "example.com/", "example.com/given-up", "example.com/in-use"
	annotate := func(annotations *map[string]string, add, remove string) {
		if *annotations == nil {
			*annotations = map[string]string{}
		}
		(*annotations)[add] = "release-e2e"
		delete(*annotations, remove)
	}
	// annotated names these annotations of the Service and of the Pods of the BEs.
	annotated := func(ctx SpecContext) func() (string, error) {
		names := func(annotations map[string]string) (found []string) {
			for name := range annotations {
				if short, ok := strings.CutPrefix(name, annotationPrefix); ok {
					found = append(found, short)
				}
			}
			slices.Sort(found)
			return found
		}
		return func() (string, error) {
			service, set := &corev1.Service{}, &appsv1.StatefulSet{}
			err := errors.Join(f.Client.Get(ctx, client.ObjectKey{Namespace: namespaces[0], Name: "dcr-be-service"}, service),
				f.Client.Get(ctx, client.ObjectKey{Namespace: namespaces[0], Name: "dcr-be"}, set))
			return fmt.Sprintf("Service %v, Pods %v", names(service.Annotations), names(set.Spec.Template.Annotations)), err
		}
	}
	expectSameData := func(ctx SpecContext) {
		GinkgoHelper()
		for _, t := range targets {
			Expect(f.Checksum(ctx, t.SQL, t.Tables.Session)).To(Equal(checksums[t.Namespace]), t.Name)
		}
		for _, load := range loads {
			load.ExpectNoLostWrites(ctx)
		}
	}
	expectNoFailures := func(ctx SpecContext, step string, since time.Time) {
		GinkgoHelper()
		for _, load := range loads {
			load.ExpectNoFailures(ctx, step, since)
		}
	}

	BeforeAll(func(ctx SpecContext) {
		checksums = map[string]string{}
		if len(f.Existing) > 0 {
			namespaces = f.Existing
			Expect(f.OperatorImages(ctx)).To(ConsistOf(f.Repository + ":" + framework.OperatorTag(f.PreviousOperatorVersion)))
			targets = f.Targets(ctx, namespaces...)
		} else {
			Expect(f.OperatorInstalled(ctx)).To(BeFalse(), "these tests start with a cluster without the Operator")
			DeferCleanup(f.DeleteOperator, NodeTimeout(5*time.Minute))
			f.CreateCRDs(ctx, f.PreviousOperatorVersion)
			f.ApplyOperatorManifest(ctx, f.PreviousOperatorVersion)
			namespaces = []string{f.Namespace(ctx, "up-dcr", nil), f.Namespace(ctx, "up-ddc", nil)}
			dcr = f.CreateCluster(ctx, namespaces[0], "dcr", f.PreviousDorisVersion, func(c *dorisv1.DorisCluster) {
				annotate(&c.Spec.BeSpec.Annotations, givenUp, "")
				annotate(&c.Spec.BeSpec.Service.Annotations, givenUp, "")
			})
			store := f.StartStorage(ctx, namespaces[1], f.FDBImage)
			ddc = f.CreateDisaggregated(ctx, namespaces[1], "ddc", f.PreviousDorisVersion, nil)
			targets = []framework.Target{framework.ClusterTarget(namespaces[0], "dcr"), framework.DisaggregatedTarget(namespaces[1], "ddc", "cg1")}
			f.WaitServing(ctx, 12*time.Minute, targets...)
			f.CreateVault(ctx, targets[1].SQL, store)
			f.Update(ctx, dcr, func() {
				annotate(&dcr.Spec.BeSpec.Annotations, inUse, givenUp)
				annotate(&dcr.Spec.BeSpec.Service.Annotations, inUse, givenUp)
			})
			Eventually(ctx, annotated(ctx)).WithTimeout(time.Minute).WithPolling(time.Second).Should(Equal("Service [given-up in-use], Pods [given-up in-use]"))
			f.WaitWorkloads(ctx, namespaces[0], 8*time.Minute)
			f.WaitServing(ctx, 3*time.Minute, targets[0])
		}
		for _, t := range targets {
			f.Seed(ctx, t.SQL, t.Tables)
			checksums[t.Namespace] = f.Checksum(ctx, t.SQL, t.Tables.Session)
		}
		loads = f.StartLoads(ctx, targets...)
		loads[0].WaitCalm(ctx) // The BEs have just been replaced.
	}, NodeTimeout(30*time.Minute))

	It("S2-01 runs clusters of both kinds with the previous version", func(ctx SpecContext) {
		f.WaitServing(ctx, time.Minute, targets...)
		expectSameData(ctx)
		before := f.Snapshot(ctx, namespaces...)
		AddReportEntry("the objects to keep", before)
		Expect(before.Volumes).NotTo(BeEmpty())
	}, NodeTimeout(5*time.Minute))

	It("S2-03 finds nothing in the old clusters that blocks the upgrade", func(ctx SpecContext) {
		for _, t := range targets {
			out, err := f.PreflightCluster(ctx, t)
			AddReportEntry("dorisctl preflight of "+t.Name, out)
			Expect(err).NotTo(HaveOccurred(), "%s", out)
			Expect(out).NotTo(ContainSubstring("BLOCKED"))
		}
	}, NodeTimeout(3*time.Minute))

	It("S2-04 S2-08 upgrades the Operator without touching Doris or its load balancers", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.UpdateCRDs(ctx)
		f.StopOperator(ctx)
		f.ApplyOperatorManifest(ctx, f.OperatorVersion)
		for _, t := range targets {
			f.WaitReconciled(ctx, t.Namespace, 5*time.Minute)
		}
		f.DeleteOldWebhooks(ctx)
		Expect(f.Leftovers(ctx)).To(BeEmpty())
		AddReportEntry("seconds until the new version has taken over", int(time.Since(started).Seconds()))
		f.WaitServing(ctx, 2*time.Minute, targets...)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		expectNoFailures(ctx, "the upgrade", started)
		expectSameData(ctx)
		if len(f.Existing) == 0 {
			// Kubernetes knows who wrote an annotation of a Service, but not of the Pods in a StatefulSet.
			Expect(annotated(ctx)()).To(Equal("Service [in-use], Pods [given-up in-use]"))
		}
	}, NodeTimeout(15*time.Minute))

	It("S2-04 takes an annotation of the previous version from the Pods as the guide says", func(ctx SpecContext) {
		own()
		before := f.Snapshot(ctx, namespaces...)
		f.Update(ctx, dcr, func() { annotate(&dcr.Spec.BeSpec.Annotations, givenUp, "") })
		f.WaitReconciled(ctx, namespaces[0], 2*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		Expect(annotated(ctx)()).To(Equal("Service [in-use], Pods [given-up in-use]"))

		started := time.Now()
		f.Update(ctx, dcr, func() { delete(dcr.Spec.BeSpec.Annotations, givenUp) })
		f.WaitReconciled(ctx, namespaces[0], 8*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, targets[0])
		Expect(annotated(ctx)()).To(Equal("Service [in-use], Pods [in-use]"))
		Expect(before.Compare(f.Snapshot(ctx, namespaces...))).To(Equal(framework.Changes{Replaced: []string{namespaces[0] + "/dcr-be-0", namespaces[0] + "/dcr-be-1", namespaces[0] + "/dcr-be-2"}}))
		loads[0].Report(ctx, "restarting the BEs", started)
		loads[0].WaitCalm(ctx)
		expectSameData(ctx)
	}, NodeTimeout(15*time.Minute))

	It("S2-05 adds the first node after the upgrade next to the old ones", func(ctx SpecContext) {
		own()
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.Update(ctx, dcr, func() { dcr.Spec.BeSpec.Replicas = ptr.To(int32(4)) })
		f.WaitReconciled(ctx, namespaces[0], 5*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, targets[0])
		AddReportEntry("seconds to add a BE", int(time.Since(started).Seconds()))
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...), namespaces[0]+"/dcr-be-3")
		f.ExpectStoresData(ctx, targets[0].SQL, "dcr-be-3", targets[0].Tables)
		expectNoFailures(ctx, "adding a BE", started)
	}, NodeTimeout(12*time.Minute))

	It("S2-09 S2-08 returns to the previous version", func(ctx SpecContext) {
		own()
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		recorder := f.Record(ctx, namespaces...)
		f.ReturnOperator(ctx, f.PreviousOperatorVersion)
		f.WaitServing(ctx, 20*time.Minute, targets...)
		recorder.Stop()
		AddReportEntry("seconds to return", int(time.Since(started).Seconds()))
		changes := before.Compare(f.Snapshot(ctx, namespaces...))
		Expect(changes.Volumes).To(BeEmpty())
		Expect(changes.LoadBalancers).To(BeEmpty())
		Expect(changes.Added).To(BeEmpty())
		Expect(changes.Removed).To(BeEmpty())
		var disaggregated int
		for _, pod := range recorder.Replaced() {
			if strings.HasPrefix(pod, "ddc-") {
				disaggregated++
			}
		}
		// The guide says that 26.0.1 can replace single Pods without a reason while it manages both kinds of clusters.
		Expect(disaggregated).To(BeNumerically("<=", 2), "a cluster that was not changed since the upgrade keeps its Pods")
		Expect(f.OperatorLog(ctx)).NotTo(MatchRegexp(`Not found: |immutable after creation|updates to statefulset spec`))
		expectSameData(ctx)
		for _, load := range loads {
			load.Report(ctx, "the return", started)
		}

		By("letting the previous version change a cluster")
		permissions = f.DocumentedManifest(ctx, "doc/operation/operator_rollback.md", "### 6. ")
		Expect(f.Apply(ctx, permissions)).To(Succeed())
		f.Update(ctx, ddc, func() { ddc.Spec.ComputeGroups[1].Replicas = ptr.To(int32(2)) })
		Eventually(ctx, func() error {
			return f.Client.Get(ctx, client.ObjectKey{Namespace: namespaces[1], Name: "ddc-cg2-1"}, &corev1.Pod{})
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		f.WaitServing(ctx, 5*time.Minute, targets...)
	}, NodeTimeout(35*time.Minute))

	// Without EXISTING_NAMESPACES this is the second upgrade. With it, run this test alone to upgrade clusters that wait.
	It("S2-02 S2-09 S2-08 upgrades again and releases one paused cluster after the other", func(ctx SpecContext) {
		if !slices.Contains(f.OperatorImages(ctx), f.Repository+":"+framework.OperatorTag(f.PreviousOperatorVersion)) {
			Skip("the upgrade is done")
		}
		if len(targets) != 2 {
			Skip("needs two clusters")
		}
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		for _, t := range targets {
			f.Annotate(ctx, t, dorisv1.AnnotationReconcilePaused+"=true")
		}
		f.UpdateCRDs(ctx)
		f.StopOperator(ctx)
		old := map[string]map[string]string{}
		for _, t := range targets {
			old[t.Name] = f.Definitions(ctx, t)
		}
		f.ApplyOperatorManifest(ctx, f.OperatorVersion)
		for _, t := range targets {
			f.WaitEvent(ctx, t, "ReconcilePaused", 2*time.Minute)
		}
		Consistently(ctx, func(g Gomega) {
			for _, t := range targets {
				g.Expect(f.Definitions(ctx, t)).To(Equal(old[t.Name]), t.Name)
			}
		}).WithTimeout(20 * time.Second).WithPolling(5 * time.Second).Should(Succeed())

		first, second := targets[1], targets[0]
		By("releasing " + first.Name)
		f.Annotate(ctx, first, dorisv1.AnnotationReconcilePaused+"-")
		f.WaitReconciled(ctx, first.Namespace, 5*time.Minute)
		Expect(f.Definitions(ctx, first)).NotTo(Equal(old[first.Name]), "the new version manages it")
		Expect(f.Definitions(ctx, second)).To(Equal(old[second.Name]), "the other one still waits")

		By("releasing " + second.Name + " with a value that does not pause")
		f.Annotate(ctx, second, dorisv1.AnnotationReconcilePaused+"=yes")
		f.WaitEvent(ctx, second, "InvalidPauseAnnotation", time.Minute)
		f.WaitReconciled(ctx, second.Namespace, 5*time.Minute)
		f.Annotate(ctx, second, dorisv1.AnnotationReconcilePaused+"-")

		f.DeleteOldWebhooks(ctx)
		Expect(f.Leftovers(ctx)).To(BeEmpty())
		f.WaitServing(ctx, 2*time.Minute, targets...)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		expectNoFailures(ctx, "the upgrade of paused clusters", started)
		expectSameData(ctx)
		if permissions != "" {
			_, err := framework.Run(ctx, permissions, "kubectl", "delete", "-f", "-")
			Expect(err).NotTo(HaveOccurred())
		}
	}, NodeTimeout(20*time.Minute))

	It("S1-02 moves the Operator from the manifest to Helm", func(ctx SpecContext) {
		own()
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.InstallOperatorChart(ctx, f.OperatorVersion, helmTakesOver...)
		for _, ns := range namespaces {
			f.WaitReconciled(ctx, ns, 3*time.Minute)
		}
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		expectNoFailures(ctx, "moving to Helm", started)
		f.WaitCRDs(ctx)
		Expect(f.Leftovers(ctx)).To(BeEmpty())
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(10*time.Minute))

	AfterAll(func(ctx SpecContext) {
		for _, load := range loads {
			load.Stop(ctx)
		}
	}, NodeTimeout(5*time.Minute))
})

var _ = Describe("upgrade from the charts of an old version", Ordered, Serial, Label("upgrade", "upgrade-chart"), func() {
	var (
		namespaces = []string{framework.NamespacePrefix + "old-dcr", framework.NamespacePrefix + "old-ddc"}
		targets    = []framework.Target{framework.ClusterTarget(namespaces[0], "old-dcr"), framework.DisaggregatedTarget(namespaces[1], "old-ddc", "cg1")}
		loads      []*framework.Load
		checksums  = map[string]string{}
		backends   = "3"
		nodes      = "2"
	)
	// charts installs or upgrades both clusters with the charts of a version.
	charts := func(ctx SpecContext, chart, doris string) {
		GinkgoHelper()
		f.InstallClusterChart(ctx, "doris", chart, namespaces[0], "old-dcr", "chart-dcr-values.yaml", map[string]string{"DORIS_VERSION": doris, "BACKENDS": backends})
		f.InstallClusterChart(ctx, "doris-disaggregated", chart, namespaces[1], "old-ddc", "chart-ddc-values.yaml", map[string]string{"NAMESPACE": namespaces[1], "DORIS_VERSION": doris, "NODES": nodes})
	}
	expectSameData := func(ctx SpecContext) {
		GinkgoHelper()
		for _, t := range targets {
			Expect(f.Checksum(ctx, t.SQL, t.Tables.Session)).To(Equal(checksums[t.Name]), t.Name)
		}
		for _, load := range loads {
			load.ExpectNoLostWrites(ctx)
		}
	}

	BeforeAll(func(ctx SpecContext) {
		if len(f.Existing) > 0 {
			Skip("only for clusters of the test")
		}
		Expect(f.OperatorInstalled(ctx)).To(BeFalse(), "these tests start with a cluster without the Operator")
		DeferCleanup(f.DeleteOperator, NodeTimeout(5*time.Minute))
		f.InstallOperatorChart(ctx, f.PreviousChartVersion)
		f.Namespace(ctx, "old-dcr", nil)
		f.Namespace(ctx, "old-ddc", nil)
		store := f.StartStorage(ctx, namespaces[1], f.OldFDB)
		charts(ctx, f.PreviousChartVersion, f.ChartDorisVersion)
		f.WaitServing(ctx, 12*time.Minute, targets...)
		f.CreateVault(ctx, targets[1].SQL, store)
		for _, t := range targets {
			f.Seed(ctx, t.SQL, t.Tables)
			checksums[t.Name] = f.Checksum(ctx, t.SQL, t.Tables.Session)
		}
		loads = f.StartLoads(ctx, targets...)
	}, NodeTimeout(30*time.Minute))

	It("S2-07 upgrades the Operator with Helm without touching Doris", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		f.UpdateCRDs(ctx)
		f.StopOperator(ctx)
		f.InstallOperatorChart(ctx, f.OperatorVersion)
		for _, ns := range namespaces {
			f.WaitReconciled(ctx, ns, 5*time.Minute)
		}
		f.WaitServing(ctx, 2*time.Minute, targets...)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...))
		for _, load := range loads {
			load.ExpectNoFailures(ctx, "the upgrade", started)
		}
		Expect(f.Leftovers(ctx)).To(BeEmpty(), "Helm removes what the old chart installed")
	}, NodeTimeout(15*time.Minute))

	It("S2-05 adds the first nodes after the upgrade next to the old ones", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, namespaces...), time.Now()
		backends, nodes = "4", "3"
		charts(ctx, f.PreviousChartVersion, f.ChartDorisVersion)
		Eventually(ctx, func() []string { return before.Compare(f.Snapshot(ctx, namespaces...)).Added }).
			WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(HaveLen(2))
		f.WaitServing(ctx, 5*time.Minute, targets...)
		before.ExpectUntouched(f.Snapshot(ctx, namespaces...), namespaces[0]+"/old-dcr-be-3", namespaces[1]+"/old-ddc-cg1-2")
		f.ExpectStoresData(ctx, targets[0].SQL, "old-dcr-be-3", targets[0].Tables)
		for _, load := range loads {
			load.ExpectNoFailures(ctx, "adding nodes", started)
		}
	}, NodeTimeout(15*time.Minute))

	It("S2-07 changes to the Doris version that repairs the compute nodes of the old chart", func(ctx SpecContext) {
		started := time.Now()
		recorder := f.Record(ctx, namespaces...)
		charts(ctx, f.OperatorVersion, f.DorisVersion)
		for _, ns := range namespaces {
			f.WaitReconciled(ctx, ns, 25*time.Minute)
			f.WaitImage(ctx, ns, f.DorisVersion, 15*time.Minute)
			f.WaitReconciled(ctx, ns, 5*time.Minute)
		}
		f.WaitServing(ctx, 5*time.Minute, targets...)
		recorder.Stop()
		AddReportEntry("seconds to change the Doris version", int(time.Since(started).Seconds()))
		expectSameData(ctx)
		for _, load := range loads {
			load.Report(ctx, "changing the Doris version", started)
		}

		By("restarting a compute node, which failed with the old version")
		_, err := f.Kubectl(ctx, "-n", namespaces[1], "delete", "pod", "old-ddc-cg1-0", "--timeout=6m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 6*time.Minute, targets...)
		expectSameData(ctx)
	}, NodeTimeout(60*time.Minute))

	AfterAll(func(ctx SpecContext) {
		for _, load := range loads {
			load.Stop(ctx)
		}
	}, NodeTimeout(5*time.Minute))
})
