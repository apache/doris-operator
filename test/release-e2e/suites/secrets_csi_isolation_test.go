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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// Logins that Kubernetes never stores, and a change of the account while the
// cluster works. The tests share one cluster and run in this order.
var _ = Describe("logins from an external store", Ordered, Label("csi"), func() {
	const (
		account    = "doris-secrets" // of the Pods, see infra/aws-eks/up.sh
		management = "management"    // the login of the nodes and of the Operator
		rootReader = "prepare-initial-root-password"
	)
	var (
		ns              string
		store           *framework.LoginStore
		cluster         *dorisv1.DorisCluster
		target, plain   framework.Target
		load            *framework.Load
		checksum        string
		nodes, operator client.ObjectKey // the classes that show this login to both
	)
	passwords := map[string]string{}
	for _, user := range []string{"root", "first", "second"} {
		passwords[user] = framework.RandomPassword()
	}

	create := func(ctx SpecContext, name, rootClass string, frontends, backends int32) *dorisv1.DorisCluster {
		GinkgoHelper()
		c := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": name, "NAMESPACE": ns, "BACKENDS": fmt.Sprint(backends)}, c)
		c.Spec.AuthSecretProviderClass = nodes.Name
		c.Spec.FeSpec.InitialRootPasswordSecretProviderClass = rootClass
		c.Spec.FeSpec.Replicas = ptr.To(frontends)
		c.Spec.FeSpec.ServiceAccount, c.Spec.BeSpec.ServiceAccount = account, account
		Expect(f.Client.Create(ctx, c)).To(Succeed())
		return c
	}
	endpoint := func(t framework.Target, user string) framework.Endpoint {
		return framework.Endpoint{Host: t.SQL.Host, User: user, Password: passwords[user]}
	}
	// switchTo changes the login, and waits until the nodes and the Operator have it.
	switchTo := func(ctx SpecContext, user, password string) {
		GinkgoHelper()
		took := store.Change(ctx, management, map[string]string{"username": user, "password": password}, nodes, operator)
		AddReportEntry("seconds until all Pods have a new login", int(took.Seconds()))
	}
	resize := func(ctx SpecContext, frontends, backends int32) {
		GinkgoHelper()
		f.Update(ctx, cluster, func() {
			cluster.Spec.FeSpec.Replicas, cluster.Spec.BeSpec.Replicas = ptr.To(frontends), ptr.To(backends)
		})
	}
	expectSecret := func(ctx SpecContext) {
		GinkgoHelper()
		words := []string{framework.PasswordHash(passwords["root"])}
		for _, password := range passwords {
			words = append(words, password)
		}
		Expect(f.Mentions(ctx, words...)).To(ConsistOf("Secret "+ns+"/load-login"), "only the load keeps a password in Kubernetes")
	}

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "secrets", nil)
		Expect(f.Client.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: account}})).To(Succeed())
		nodes, operator = client.ObjectKey{Namespace: ns, Name: "doris-login"}, client.ObjectKey{Namespace: framework.OperatorNamespace, Name: ns}
		root := client.ObjectKey{Namespace: ns, Name: "initial-root"}

		store = f.StartLoginStore(ctx, ns)
		store.Write(ctx, management, map[string]string{"username": "root", "password": passwords["root"]})
		store.Write(ctx, root.Name, map[string]string{"username": "root", "passwordHash": framework.PasswordHash(passwords["root"])})
		store.Class(ctx, nodes, management, "username", "password")
		store.Class(ctx, operator, management, "username", "password")
		store.Class(ctx, root, root.Name, "username", "passwordHash")
		var bindings []framework.Binding
		for _, name := range []string{"hashed", "plain"} {
			bindings = append(bindings, framework.Binding{Kind: "DorisCluster", Namespace: ns, Name: name, NodeClass: nodes.Name, OperatorClass: operator.Name})
		}
		f.BindManagement(ctx, bindings...)

		// The Operator logs in to remove an FE, so there are two observers that the tests can spare.
		cluster = create(ctx, "hashed", root.Name, 3, 2)
		create(ctx, "plain", nodes.Name, 1, 1)
		target, plain = framework.ClusterTarget(ns, "hashed"), framework.ClusterTarget(ns, "plain")
		target.SQL, plain.SQL = endpoint(target, "root"), endpoint(plain, "root")
		target.Tables = framework.Tables{Rows: 100000, Replicas: 2}
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target, plain)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum = f.Checksum(ctx, target.SQL, "")
		Expect(f.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "load-login"}, StringData: map[string]string{"MYSQL_PWD": passwords["root"]}})).To(Succeed())
		load = f.StartLoad(ctx, ns, "load", target.SQL, framework.LoadOptions{})
	}, NodeTimeout(25*time.Minute))

	It("S6-01 S6-02 takes the first password of root as a hash or as plain text, and keeps it out of Kubernetes", func(ctx SpecContext) {
		for _, t := range []framework.Target{target, plain} {
			f.ExpectRefused(ctx, t.SQL, "root")
		}
		readers := func(pod, class string) []string {
			GinkgoHelper()
			object := &corev1.Pod{}
			Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: pod}, object)).To(Succeed())
			return framework.Readers(object, class)
		}
		Expect(readers("hashed-fe-0", "initial-root")).To(ConsistOf(rootReader))
		Expect(readers("hashed-fe-0", nodes.Name)).To(ConsistOf("fe"))
		Expect(readers("hashed-be-0", "initial-root")).To(BeEmpty())
		Expect(readers("hashed-be-0", nodes.Name)).To(ConsistOf("be"))
		Expect(readers("plain-fe-0", nodes.Name)).To(ConsistOf(rootReader, "fe"))

		secrets := &corev1.SecretList{}
		Expect(f.Client.List(ctx, secrets, client.InNamespace(ns))).To(Succeed())
		Expect(secrets.Items).To(ConsistOf(HaveField("Name", "load-login")), "nobody copies a login into a Secret")
		expectSecret(ctx)
	}, NodeTimeout(4*time.Minute))

	It("S6-03 refuses a second source of the login", func(ctx SpecContext) {
		before := f.Snapshot(ctx, ns)
		Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		original := cluster.DeepCopy()
		cluster.Spec.AuthSecret = "load-login"
		if err := f.Client.Patch(ctx, cluster, client.MergeFrom(original)); err != nil {
			Expect(err).To(MatchError(ContainSubstring("spec.authSecretProviderClass cannot be combined with spec.authSecret")), "answer of the webhook")
		} else { // without the webhook
			state := f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonInvalidConfiguration, 2*time.Minute)
			Expect(state.Message).To(ContainSubstring("authSecretProviderClass"))
			f.Update(ctx, cluster, func() { cluster.Spec.AuthSecret = "" })
		}
		f.WaitReconciled(ctx, ns, 3*time.Minute)
		before.ExpectUntouched(f.Snapshot(ctx, ns))
	}, NodeTimeout(6*time.Minute))

	It("S6-02 S6-03 stops at a wrong password, and goes on with the right one", func(ctx SpecContext) {
		before, started := f.Snapshot(ctx, ns), time.Now()
		switchTo(ctx, "root", "wrong-"+framework.RandomPassword())
		resize(ctx, 2, 3) // the Operator has to log in for the FE, and the BE itself
		state := f.WaitReason(ctx, ns, condition.Reconciled, condition.ReasonManagementLoginFailed, 3*time.Minute)
		Expect(state.Message).To(ContainSubstring("rejected the management login"))
		Eventually(ctx, func() (string, error) {
			return f.Kubectl(ctx, "-n", ns, "logs", "hashed-be-2", "-c", "be", "--tail=50")
		}).WithTimeout(3*time.Minute).WithPolling(5*time.Second).Should(ContainSubstring("Access denied"), "log of the new BE")
		before.ExpectUntouched(f.Snapshot(ctx, ns), ns+"/hashed-be-2")
		f.WaitMembers(ctx, target.SQL, 3, 2, time.Minute)
		load.ExpectNoFailures(ctx, "with a wrong login", started)

		corrected := time.Now()
		switchTo(ctx, "root", passwords["root"])
		// The image reads the login only when its container starts. Kubernetes starts the container of the new BE again after
		// nine minutes, and this is what somebody does who does not want to wait.
		_, err := f.Kubectl(ctx, "-n", ns, "delete", "pod", "hashed-be-2", "--grace-period=1", "--timeout=1m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		f.WaitMembers(ctx, target.SQL, 2, 3, 2*time.Minute)
		AddReportEntry("seconds from the right password to the end of the work", int(time.Since(corrected).Seconds()))
		changes := before.Compare(f.Snapshot(ctx, ns))
		Expect(changes.Removed).To(ConsistOf(ns + "/hashed-fe-2"))
		Expect(append(changes.Replaced, changes.Restarted...)).To(BeEmpty(), "nodes that had nothing to do with it")
		for operation, stat := range load.Report(ctx, "after the correction", corrected) {
			// An FE that stops refuses new connections about a second before its Service forgets it.
			Expect(stat.Outage).To(BeNumerically("<", 5*time.Second), "%s: %s", operation, stat)
		}
		expectSecret(ctx)
	}, NodeTimeout(25*time.Minute))

	It("S6-04 changes the account while the cluster works", func(ctx SpecContext) {
		addAccount := func(user string) {
			GinkgoHelper()
			f.MustSQL(ctx, target.SQL, fmt.Sprintf("CREATE USER '%s' IDENTIFIED BY '%s'; GRANT NODE_PRIV ON *.*.* TO '%s';", user, passwords[user], user))
			Expect(f.Frontends(ctx, endpoint(target, user))).To(HaveLen(2), "%s may see the members", user)
		}
		resize(ctx, 2, 3) // the test before leaves it like this
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitMembers(ctx, target.SQL, 2, 3, 2*time.Minute)
		failures, err := f.Events(ctx, ns, condition.ReasonManagementLoginFailed)
		Expect(err).NotTo(HaveOccurred())
		before, started := f.Snapshot(ctx, ns), time.Now()
		for _, user := range []string{"first", "second"} {
			addAccount(user)
			switchTo(ctx, user, passwords[user])
		}
		before.ExpectUntouched(f.Snapshot(ctx, ns))
		load.ExpectNoFailures(ctx, "while only the files change", started)

		// The nodes read the login when they start.
		started = time.Now()
		at := started.UTC().Format(time.RFC3339)
		f.Annotate(ctx, target, "apache.doris.fe/restartedAt="+at, "apache.doris.be/restartedAt="+at)
		Eventually(ctx, func() []string { return before.Compare(f.Snapshot(ctx, ns)).Replaced }).
			WithTimeout(15*time.Minute).WithPolling(5*time.Second).Should(HaveLen(5), "nodes that started again")
		f.WaitReconciled(ctx, ns, 5*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		load.WaitCalm(ctx)
		outage := load.Report(ctx, "restarting all nodes", started)["write"].Outage
		// Nobody can write while the one FE that votes starts again. The table has two copies and a write needs both, so it also
		// waits for every BE, and for a minute longer, because Doris connects to the old address of a BE that came back.
		Expect(outage).To(BeNumerically("<", 5*time.Minute), "the work goes on after the restarts")

		// The Operator logs in to remove the observer. Then there is one FE, and its audit log has every login of a new BE.
		f.MustSQL(ctx, target.SQL, "DROP USER 'first'")
		for _, size := range [][2]int32{{1, 3}, {1, 4}} {
			resize(ctx, size[0], size[1])
			f.WaitReconciled(ctx, ns, 10*time.Minute)
			f.WaitMembers(ctx, target.SQL, int(size[0]), int(size[1]), 2*time.Minute)
		}
		var logins map[string][]string
		Eventually(ctx, func() (map[string][]string, error) {
			logins, err = f.Logins(ctx, ns, "hashed-fe-0")
			return logins, err
		}).WithTimeout(time.Minute).WithPolling(5*time.Second).Should(And(HaveKey(f.OperatorPod(ctx).Name), HaveKey("hashed-be-3")), "logins since the FE started")
		for pod, users := range logins {
			if pod != "load" && pod != "client" {
				Expect(users).To(ConsistOf("second"), "accounts of %s", pod)
			}
		}
		Expect(f.Events(ctx, ns, condition.ReasonManagementLoginFailed)).To(Equal(failures), "no login failed")
		Expect(f.Checksum(ctx, target.SQL, "")).To(Equal(checksum))
		load.ExpectNoLostWrites(ctx)
		expectSecret(ctx)
	}, NodeTimeout(45*time.Minute))
})

// Who may not give the Operator rights in the whole Kubernetes cluster installs it with operator-sign-ns.yaml. It replaces
// the Operator, so nothing else can run at the same time, and there must be no clusters.
var _ = Describe("Operator of a single namespace", Ordered, Serial, Label("isolation"), func() {
	BeforeAll(func(ctx SpecContext) {
		Expect(f.OperatorInstalled(ctx)).To(BeFalse(), "this test starts with a cluster without the Operator")
		DeferCleanup(f.DeleteOperator, NodeTimeout(8*time.Minute))
		f.CreateCRDs(ctx, f.OperatorVersion)
		f.WaitCRDs(ctx)
		f.ApplyOperatorManifest(ctx, f.OperatorVersion, "config/operator/operator-sign-ns.yaml")
	}, NodeTimeout(12*time.Minute))

	It("S1-05 takes care of its namespace, and of no other one", func(ctx SpecContext) {
		own, other := framework.OperatorNamespace, f.Namespace(ctx, "isolation", nil)
		create := func(namespace string) *dorisv1.DorisCluster {
			GinkgoHelper()
			cluster := &dorisv1.DorisCluster{}
			f.Load("dcr-small.yaml", map[string]string{"NAME": "one", "NAMESPACE": namespace, "BACKENDS": "1"}, cluster)
			Expect(f.Client.Create(ctx, cluster)).To(Succeed())
			return cluster
		}
		By("looking at its rights")
		for _, verb := range []string{"get", "list", "create", "delete"} {
			for _, resource := range []string{"statefulsets.apps", "pods", "services", "dorisclusters.doris.selectdb.com"} {
				Expect(f.OperatorMayIn(ctx, own, verb, resource)).To(BeTrue(), "%s %s", verb, resource)
				Expect(f.OperatorMayIn(ctx, other, verb, resource)).To(BeFalse(), "%s %s in another namespace", verb, resource)
			}
		}
		Expect(f.OperatorMayIn(ctx, other, "get", "secrets")).To(BeFalse())
		bindings, err := f.Kubectl(ctx, "get", "clusterrolebindings", "-o", "json")
		Expect(err).NotTo(HaveOccurred())
		Expect(bindings).NotTo(ContainSubstring(`"namespace": "`+own+`"`), "a right in the whole Kubernetes cluster")

		By("running a cluster in its namespace, and none elsewhere")
		ignored, cluster := create(other), create(own)
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(f.Client.Delete(ctx, cluster))).To(Succeed())
			_, err := f.Kubectl(ctx, "-n", own, "wait", "--for=delete", "pod", "-l", "app.doris.cluster=one", "--timeout=3m")
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))
		sql := framework.ClusterEndpoint(own, "one")
		f.WaitReconciled(ctx, own, 8*time.Minute)
		f.WaitMembers(ctx, sql, 1, 1, 3*time.Minute)

		By("adding a BE")
		f.Seed(ctx, sql, framework.Tables{Rows: 100000, Replicas: 1})
		checksum := f.Checksum(ctx, sql, "")
		f.Update(ctx, cluster, func() { cluster.Spec.BeSpec.Replicas = ptr.To[int32](2) })
		f.WaitReconciled(ctx, own, 5*time.Minute)
		f.WaitMembers(ctx, sql, 1, 2, 3*time.Minute)
		Expect(f.Checksum(ctx, sql, "")).To(Equal(checksum))

		sets := &appsv1.StatefulSetList{}
		Expect(f.Client.List(ctx, sets, client.InNamespace(other))).To(Succeed())
		Expect(sets.Items).To(BeEmpty(), "the Operator does not see the cluster in the other namespace")
		Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(ignored), ignored)).To(Succeed())
		Expect(ignored.Status).To(Equal(dorisv1.DorisClusterStatus{}))
		Expect(f.Client.Delete(ctx, ignored)).To(Succeed())
		log := f.OperatorLog(ctx)
		Expect(log).NotTo(ContainSubstring("forbidden"), "a right that it lacks")
		f.ExpectOperatorHealthy(ctx)
	}, NodeTimeout(25*time.Minute))
})
