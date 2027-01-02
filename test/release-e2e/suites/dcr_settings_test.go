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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// What one FE and one BE do with the settings of their cluster. The tests share
// the cluster, which is created with the mistake of the first test.
var _ = Describe("settings of integrated storage", Ordered, Label("dcr"), func() {
	const (
		// As an fe.conf from outside Kubernetes: nothing about FQDN mode. It sets no JVM options either.
		incomplete = "http_port = 8030\nrpc_port = 9020\nquery_port = 9030\nedit_log_port = 9010\n"
		trustStore = "/opt/trust/cacerts"
	)
	var (
		ns          string
		cluster     *dorisv1.DorisCluster
		config      *corev1.ConfigMap
		target      framework.Target
		refused     metav1.Condition
		withMistake framework.Snapshot
	)

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "settings", nil)
		f.ConfigMap(ctx, ns, "fe-conf", "fe.conf", incomplete)
		config = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fe-conf"}}
		cluster = &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "settings", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		cluster.Spec.EnableRestartWhenConfigChange = true
		cluster.Spec.RuntimeConfigPersistence = &dorisv1.RuntimeConfigPersistenceSpec{Enabled: true}
		fe := &cluster.Spec.FeSpec.BaseSpec
		fe.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: config.Name}
		// Every namespace has the certificate of the Kubernetes API in this ConfigMap.
		fe.ExtraVolumes = []dorisv1.ExtraVolume{
			{Name: "authority", ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}}},
			{Name: "trust", EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}
		fe.InitContainers = []corev1.Container{{
			Name:  "trust",
			Image: fe.Image,
			Command: []string{"bash", "-ec", `cp "$JAVA_HOME/lib/security/cacerts" /work/cacerts; chmod u+w /work/cacerts
"$JAVA_HOME/bin/keytool" -importcert -noprompt -alias release-e2e -file /input/ca.crt -keystore /work/cacerts -storepass changeit
chmod 644 /work/cacerts`},
			VolumeMounts: []corev1.VolumeMount{{Name: "authority", MountPath: "/input", ReadOnly: true}, {Name: "trust", MountPath: "/work"}},
		}}
		fe.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "trust", MountPath: "/opt/trust", ReadOnly: true}}
		fe.EnvVars = append(fe.EnvVars, corev1.EnvVar{Name: "JAVA_TOOL_OPTIONS", Value: "-Djavax.net.ssl.trustStore=" + trustStore})
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())

		refused = f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonFQDNModeRequired, time.Minute)
		withMistake = f.Snapshot(ctx, ns)
		f.Update(ctx, config, func() { config.Data["fe.conf"] = incomplete + "enable_fqdn_mode = true\n" })
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		target = framework.ClusterTarget(ns, "settings")
		f.WaitServing(ctx, 3*time.Minute, target)
	}, NodeTimeout(18*time.Minute))

	It("S3-01 creates no FE without FQDN mode and continues after the correction", func(ctx SpecContext) {
		Expect(refused.Message).To(ContainSubstring("enable_fqdn_mode"), "the message names the setting")
		Expect(withMistake.Pods).To(BeEmpty(), "Pods before the correction")
		AddReportEntry("what the cluster said", refused.Message)
	})

	It("S3-02 gives FE 80% of its memory limit if nothing else is set", func(ctx SpecContext) {
		limit := f.Pod(ctx, ns, "settings-fe-0").Spec.Containers[0].Resources.Limits.Memory().Value()
		Expect(f.HeapLimit(ctx, ns, "settings-fe-0")).To(BeNumerically("~", limit*8/10, 32<<20))
	}, NodeTimeout(2*time.Minute))

	It("S3-06 starts FE with a certificate that an init container has added", func(ctx SpecContext) {
		Expect(f.JVM(ctx, ns, "settings-fe-0", "-sysprops")).To(ContainSubstring("javax.net.ssl.trustStore=" + trustStore))
		out, err := f.Exec(ctx, ns, "settings-fe-0", "fe", `"$JAVA_HOME/bin/keytool" -list -alias release-e2e -storepass changeit -keystore `+trustStore)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("trustedCertEntry"))
	}, NodeTimeout(2*time.Minute))

	It("S3-05 changes nothing while the path of a shared volume would hide the data of BE", func(ctx SpecContext) {
		const data = "/opt/apache-doris/be/storage"
		before := f.Snapshot(ctx, ns)
		f.Update(ctx, cluster, func() {
			// For FE and BE. The path hides nothing in FE, but a restart of FE for a path
			// that has to be corrected anyway would stop the writes.
			cluster.Spec.SharedPersistentVolumeClaims = []dorisv1.SharedPersistentVolumeClaim{{PersistentVolumeClaimName: "drivers", MountPath: data}}
		})
		Expect(f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonInvalidConfiguration, time.Minute).Message).To(
			SatisfyAll(ContainSubstring("spec.beSpec"), ContainSubstring(data), ContainSubstring("No workload changes applied")))
		// A component that goes its own way does so within seconds.
		Consistently(ctx, func() framework.Changes { return before.Compare(f.Snapshot(ctx, ns)) }).
			WithTimeout(40*time.Second).WithPolling(5*time.Second).Should(Equal(framework.Changes{}), "no Pod and no StatefulSet may change")
		f.Update(ctx, cluster, func() { cluster.Spec.SharedPersistentVolumeClaims = nil })
		f.WaitReconciled(ctx, ns, 3*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, ns))
	}, NodeTimeout(6*time.Minute))

	It("S3-03 keeps settings that were changed online, and restarts FE alone for a change of its file", func(ctx SpecContext) {
		ask := func(pod, container, request string) string {
			GinkgoHelper()
			out, err := f.Exec(ctx, ns, pod, container, "curl -fsS --max-time 20 "+request)
			Expect(err).NotTo(HaveOccurred())
			return out
		}
		setting := func(name string) string {
			GinkgoHelper()
			rows := f.Query(ctx, target.SQL, "ADMIN SHOW FRONTEND CONFIG LIKE '"+name+"'")
			Expect(rows).To(HaveLen(1), name)
			return rows[0]["Value"]
		}
		expectOnlineValues := func() {
			GinkgoHelper()
			Expect(setting("max_running_txn_num_per_db")).To(Equal("1234"))
			Expect(ask("settings-be-0", "be", "'http://127.0.0.1:8040/api/show_config?conf_item=streaming_load_max_mb'")).To(ContainSubstring(`"20480"`))
		}
		ask("settings-fe-0", "fe", "-u root: 'http://127.0.0.1:8030/api/_set_config?max_running_txn_num_per_db=1234&persist=true&reset_persist=false'")
		ask("settings-be-0", "be", "-X POST 'http://127.0.0.1:8040/api/update_config?streaming_load_max_mb=20480&persist=true'")
		expectOnlineValues()

		By("replacing both Pods")
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "settings-fe-0", "settings-be-0", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitServing(ctx, 6*time.Minute, target)
		expectOnlineValues()

		By("changing fe.conf")
		before := f.Snapshot(ctx, ns)
		started := time.Now()
		f.Update(ctx, config, func() { config.Data["fe.conf"] += "stream_load_default_timeout_second = 1234\n" })
		Eventually(ctx, func() (bool, error) {
			pod := &corev1.Pod{}
			err := f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "settings-fe-0"}, pod)
			return pod.UID != "" && pod.UID != before.Pods[ns+"/settings-fe-0"], client.IgnoreNotFound(err)
		}).WithTimeout(5*time.Minute).WithPolling(2*time.Second).Should(BeTrue(), "the Operator replaces FE")
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		AddReportEntry("seconds until the change of the file is in use", int(time.Since(started).Seconds()))
		Expect(before.Compare(f.Snapshot(ctx, ns))).To(Equal(framework.Changes{Replaced: []string{ns + "/settings-fe-0"}}), "BE goes on")
		Expect(strings.TrimSpace(setting("stream_load_default_timeout_second"))).To(Equal("1234"))
		expectOnlineValues()
	}, NodeTimeout(22*time.Minute))

	AfterAll(func(ctx SpecContext) { f.ExpectOperatorHealthy(ctx) }, NodeTimeout(time.Minute))
})
