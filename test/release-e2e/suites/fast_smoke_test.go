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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// The fast smoke test is enough for a patch release. It uses the Operator that
// is installed, and installs the version under test when there is none.
var _ = Describe("fast smoke", Label("fast-smoke"), func() {
	It("SMOKE installs the Operator, runs a cluster, adds a node and deletes the cluster", func(ctx SpecContext) {
		By("installing the Operator")
		if !f.OperatorInstalled(ctx) {
			f.InstallOperatorChart(ctx, f.OperatorVersion)
		}
		f.WaitCRDs(ctx)
		Expect(f.OperatorImages(ctx)).To(ConsistOf(f.Repository + ":" + framework.OperatorTag(f.OperatorVersion)))

		By("creating a cluster with one FE and one BE")
		ns := f.Namespace(ctx, "smoke", nil)
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "smoke", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		created := time.Now()
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 8*time.Minute)
		sql := framework.ClusterEndpoint(ns, "smoke")
		f.WaitMembers(ctx, sql, 1, 1, 3*time.Minute)
		AddReportEntry("seconds until the cluster was ready", int(time.Since(created).Seconds()))

		By("reading and writing while a second BE is added")
		tables := framework.Tables{Rows: 200000, Replicas: 1}
		f.Seed(ctx, sql, tables)
		checksum := f.Checksum(ctx, sql, "")
		load := f.StartLoad(ctx, ns, "load", sql, framework.LoadOptions{})
		before := f.Snapshot(ctx, ns)
		added := time.Now()
		f.Update(ctx, cluster, func() { cluster.Spec.BeSpec.Replicas = ptr.To(int32(2)) })
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		f.WaitMembers(ctx, sql, 1, 2, 3*time.Minute)
		AddReportEntry("seconds until the second BE was ready", int(time.Since(added).Seconds()))
		before.ExpectUntouched(f.Snapshot(ctx, ns), ns+"/smoke-be-1")
		f.ExpectStoresData(ctx, sql, "smoke-be-1", tables)
		load.ExpectNoFailures(ctx, "adding a BE", added)
		load.Stop(ctx)
		Expect(f.Checksum(ctx, sql, "")).To(Equal(checksum))

		By("deleting the cluster")
		Expect(f.Client.Delete(ctx, cluster)).To(Succeed())
		Eventually(ctx, func() ([]corev1.Pod, error) {
			pods := &corev1.PodList{}
			err := f.Client.List(ctx, pods, client.InNamespace(ns))
			return pods.Items, err
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(BeEmpty())
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(25*time.Minute))
})
