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
	"maps"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/framework"
)

// The only cluster of these tests that gets a public load balancer.
var _ = Describe("clients on the Internet", Label("public"), func() {
	It("S3-08 serves a client outside of the cluster, except for Stream Load through an FE", func(ctx SpecContext) {
		requireCloud("kind has no load balancer")
		root, admin := framework.RandomPassword(), framework.RandomPassword()
		ns := f.Namespace(ctx, "public", nil)
		f.ConfigMap(ctx, ns, "fe-conf", "fe.conf", "enable_fqdn_mode = true\ninitial_root_password = "+framework.PasswordHash(root)+"\n")
		Expect(f.Client.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "doris-login"},
			Type:       corev1.SecretTypeBasicAuth,
			StringData: map[string]string{"username": "root", "password": root},
		})).To(Succeed())
		cluster := &dorisv1.DorisCluster{}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "public", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		cluster.Spec.AuthSecret = "doris-login"
		cluster.Spec.FeSpec.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: "fe-conf", ResolveKey: "fe.conf"}
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		target := framework.ClusterTarget(ns, "public")
		target.SQL.Password = root
		target.Tables = framework.Tables{Rows: 100000, Replicas: 1}
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		f.WaitServing(ctx, 3*time.Minute, target)
		f.Seed(ctx, target.SQL, target.Tables)
		checksum := f.Checksum(ctx, target.SQL, "")
		f.MustSQL(ctx, target.SQL, "CREATE TABLE rt.loaded (k BIGINT, v VARCHAR(16)) DUPLICATE KEY(k) DISTRIBUTED BY HASH(k) BUCKETS 1 PROPERTIES('replication_num'='1')")

		// Every account needs a password before the door opens, and then it opens for one address.
		f.MustSQL(ctx, target.SQL, "SET PASSWORD FOR 'admin' = PASSWORD('"+admin+"')")
		f.ExpectRefused(ctx, target.SQL, "root", "admin")
		name, address := f.StartOutsideClient(ctx)
		before := f.Snapshot(ctx, ns)
		// A load balancer is gone when its Service is. To take it out of the cluster definition is not enough, see the tests below.
		DeferCleanup(func(ctx SpecContext) {
			Expect(f.Client.Delete(ctx, cluster)).To(Succeed())
			Eventually(ctx, func() (string, error) {
				return f.Kubectl(ctx, "-n", ns, "get", "services", "-o", "name")
			}).WithTimeout(4*time.Minute).WithPolling(5*time.Second).Should(BeEmpty(), "no load balancer stays")
		}, NodeTimeout(5*time.Minute))
		public := &dorisv1.ExportService{Type: corev1.ServiceTypeLoadBalancer, Annotations: map[string]string{
			"service.beta.kubernetes.io/aws-load-balancer-type":            "external",
			"service.beta.kubernetes.io/aws-load-balancer-nlb-target-type": "ip",
			"service.beta.kubernetes.io/aws-load-balancer-scheme":          "internet-facing",
			"service.beta.kubernetes.io/load-balancer-source-ranges":       address + "/32",
		}}
		f.Update(ctx, cluster, func() { cluster.Spec.FeSpec.Service, cluster.Spec.BeSpec.Service = public, public.DeepCopy() })

		outside := target.SQL
		outside.Host, outside.From = f.LoadBalancer(ctx, ns, "public-fe-service"), name
		backends := f.LoadBalancer(ctx, ns, "public-be-service")
		Eventually(ctx, func() error {
			_, err := f.SQL(ctx, outside, "SELECT 1")
			return err
		}).WithTimeout(8*time.Minute).WithPolling(5*time.Second).Should(Succeed(), "a query from outside")
		Expect(f.Checksum(ctx, outside, "")).To(Equal(checksum))

		_, err := f.StreamLoad(ctx, outside, outside.Host+":8030", "rt", "loaded", 1000)
		Expect(err).To(MatchError(ContainSubstring("Could not resolve host: public-be-0.")), "the FE sends the client to the name of a BE inside the cluster")
		Eventually(ctx, func() (string, error) {
			return f.StreamLoad(ctx, outside, backends+":8040", "rt", "loaded", 1000)
		}).WithTimeout(5*time.Minute).WithPolling(5*time.Second).Should(ContainSubstring(`"Status": "Success"`), "Stream Load to the BEs")
		Expect(f.MustSQL(ctx, target.SQL, "SELECT COUNT(*) AS n FROM rt.loaded")[0]["n"]).To(Equal("1000"))
		changes := before.Compare(f.Snapshot(ctx, ns))
		Expect(append(append(changes.Replaced, changes.Restarted...), changes.Removed...)).To(BeEmpty(), "another Service needs no restart")
	}, NodeTimeout(30*time.Minute))
})

// The load balancers are internal, because one that is not given up stays open. The cluster does not have to work.
var _ = Describe("what the cluster definition takes back", Ordered, ContinueOnFailure, Label("service"), func() {
	const (
		prefix  = "service.beta.kubernetes.io/"
		foreign = "example.com/written-by"
	)
	var (
		ns      string
		cluster = &dorisv1.DorisCluster{}
	)
	service := func(ctx SpecContext, component string) (*corev1.Service, error) {
		object := &corev1.Service{}
		err := f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "back-" + component + "-service"}, object)
		return object, err
	}
	// The names of the annotations that decide about the load balancer.
	annotations := func(ctx SpecContext, component string) func() ([]string, error) {
		return func() ([]string, error) {
			object, err := service(ctx, component)
			names := []string{}
			for name := range object.Annotations {
				if short, ok := strings.CutPrefix(name, prefix); ok {
					names = append(names, short)
				}
			}
			return names, err
		}
	}
	expectClosed := func(ctx SpecContext, component string) {
		GinkgoHelper()
		Eventually(ctx, annotations(ctx, component)).WithTimeout(time.Minute).WithPolling(2*time.Second).Should(BeEmpty(), "a controller that follows the annotations keeps the load balancer")
		Eventually(ctx, func() (*corev1.Service, error) { return service(ctx, component) }).WithTimeout(4 * time.Minute).WithPolling(5 * time.Second).Should(And(
			HaveField("Spec.Type", corev1.ServiceTypeClusterIP),
			HaveField("Finalizers", BeEmpty()), // the controller on AWS removes its own when the load balancer is gone
			HaveField("ObjectMeta.Annotations", HaveKeyWithValue(foreign, "someone else")),
		))
		f.WaitReconciled(ctx, ns, time.Minute)
	}

	BeforeAll(func(ctx SpecContext) {
		ns = f.Namespace(ctx, "service", nil)
		internal := func(more map[string]string) *dorisv1.ExportService {
			wanted := map[string]string{prefix + "aws-load-balancer-type": "external", prefix + "aws-load-balancer-nlb-target-type": "ip", prefix + "aws-load-balancer-scheme": "internal"}
			maps.Copy(wanted, more)
			return &dorisv1.ExportService{Type: corev1.ServiceTypeLoadBalancer, Annotations: wanted}
		}
		f.Load("dcr-small.yaml", map[string]string{"NAME": "back", "NAMESPACE": ns, "BACKENDS": "1"}, cluster)
		cluster.Spec.FeSpec.Service = internal(map[string]string{prefix + "load-balancer-source-ranges": "10.0.0.0/8", prefix + "aws-load-balancer-attributes": "load_balancing.cross_zone.enabled=true"})
		cluster.Spec.BeSpec.Service = internal(nil)
		Expect(f.Client.Create(ctx, cluster)).To(Succeed())
		f.WaitReconciled(ctx, ns, 10*time.Minute)
		for _, component := range []string{"fe", "be"} {
			if f.Provider != framework.ProviderKind {
				f.LoadBalancer(ctx, ns, "back-"+component+"-service")
			}
			object, err := service(ctx, component)
			Expect(err).NotTo(HaveOccurred())
			f.Update(ctx, object, func() { metav1.SetMetaDataAnnotation(&object.ObjectMeta, foreign, "someone else") })
		}
	}, NodeTimeout(20*time.Minute))

	It("S3-08 loses an annotation that the cluster definition no longer has", func(ctx SpecContext) {
		f.Update(ctx, cluster, func() { delete(cluster.Spec.FeSpec.Service.Annotations, prefix+"aws-load-balancer-attributes") })
		Eventually(ctx, annotations(ctx, "fe")).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(
			ConsistOf("aws-load-balancer-type", "aws-load-balancer-nlb-target-type", "aws-load-balancer-scheme", "load-balancer-source-ranges"))
		object, err := service(ctx, "fe")
		Expect(err).NotTo(HaveOccurred())
		Expect(object.Annotations).To(HaveKeyWithValue(foreign, "someone else"), "annotations of others stay")
	}, NodeTimeout(3*time.Minute))

	It("S3-08 gives up a load balancer", func(ctx SpecContext) {
		f.Update(ctx, cluster, func() { cluster.Spec.BeSpec.Service = nil })
		expectClosed(ctx, "be")
	}, NodeTimeout(10*time.Minute))

	// Kubernetes accepts the annotation for a Service of the type LoadBalancer only.
	It("S3-08 gives up a load balancer with a list of allowed addresses", func(ctx SpecContext) {
		f.Update(ctx, cluster, func() { cluster.Spec.FeSpec.Service = nil })
		expectClosed(ctx, "fe")
	}, NodeTimeout(10*time.Minute))

	// The same for the Pods. Karpenter, for example, does not move a Pod with karpenter.sh/do-not-disrupt.
	It("S7-08 takes an annotation from the Pods that the cluster definition no longer has", func(ctx SpecContext) {
		const name = "example.com/do-not-move"
		template := func() (map[string]string, error) {
			set := &appsv1.StatefulSet{}
			err := f.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "back-be"}, set)
			return set.Spec.Template.Annotations, err
		}
		f.Update(ctx, cluster, func() { cluster.Spec.BeSpec.Annotations = map[string]string{name: "true"} })
		Eventually(ctx, template).WithTimeout(time.Minute).WithPolling(time.Second).Should(HaveKeyWithValue(name, "true"))
		f.Update(ctx, cluster, func() { cluster.Spec.BeSpec.Annotations = nil })
		Eventually(ctx, template).WithTimeout(time.Minute).WithPolling(time.Second).ShouldNot(HaveKey(name))
	}, NodeTimeout(5*time.Minute))
})
