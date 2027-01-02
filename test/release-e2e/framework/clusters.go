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

package framework

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
)

// An internal load balancer on AWS. The annotations matter: without them the
// controller decides the scheme, and a database must not become public.
const internalLoadBalancer = `{type: LoadBalancer, annotations: {service.beta.kubernetes.io/aws-load-balancer-type: external, service.beta.kubernetes.io/aws-load-balancer-nlb-target-type: ip, service.beta.kubernetes.io/aws-load-balancer-scheme: internal}}`

// feConfig is the smallest fe.conf for these tests. An FE with a small memory
// limit needs a small heap.
const feConfig = `LOG_DIR = ${DORIS_HOME}/log
JAVA_OPTS_FOR_JDK_17 = "-Xmx1536m -Xms1536m -Djavax.security.auth.useSubjectCredsOnly=false"
http_port = 8030
rpc_port = 9020
query_port = 9030
edit_log_port = 9010
enable_fqdn_mode = true
`

// cacheConfig is a be.conf for nodes of a compute group with a small volume.
const cacheConfig = `LOG_DIR = "${DORIS_HOME}/log/"
be_port = 9060
webserver_port = 8040
heartbeat_service_port = 9050
brpc_port = 8060
file_cache_path = [{"path":"/opt/apache-doris/be/file_cache","total_size":10737418240,"query_limit":10737418240}]
`

// recyclerConfig is a doris_cloud.conf that lets the MetaService delete the files
// of dropped tables after minutes. The default is days.
const recyclerConfig = `brpc_listen_port = 5000
log_dir = ./log/
log_level = info
recycle_interval_seconds = 60
retention_seconds = 120
compacted_rowset_retention_seconds = 600
dropped_index_retention_seconds = 120
dropped_partition_retention_seconds = 120
`

// ServiceSettings returns the access Service of a cluster: an internal load
// balancer in a cloud, and the default elsewhere.
func (f *Framework) ServiceSettings() string {
	if f.Provider == ProviderAWS {
		return internalLoadBalancer
	}
	return "{type: ClusterIP}"
}

// ConfigMap creates a ConfigMap with one key.
func (f *Framework) ConfigMap(ctx context.Context, namespace, name, key, content string) {
	GinkgoHelper()
	Expect(f.Client.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: map[string]string{key: content}})).To(Succeed())
}

// CreateCluster creates a DorisCluster with three FEs and three BEs.
func (f *Framework) CreateCluster(ctx context.Context, namespace, name, version string, change func(*dorisv1.DorisCluster)) *dorisv1.DorisCluster {
	GinkgoHelper()
	f.ConfigMap(ctx, namespace, "fe-conf", "fe.conf", feConfig)
	cluster := &dorisv1.DorisCluster{}
	f.Load("dcr.yaml", map[string]string{"NAME": name, "NAMESPACE": namespace, "DORIS_VERSION": version, "FE_SERVICE": f.ServiceSettings(), "BE_SERVICE": f.ServiceSettings()}, cluster)
	if change != nil {
		change(cluster)
	}
	Expect(f.Client.Create(ctx, cluster)).To(Succeed())
	return cluster
}

// ObjectStore is where a cluster with separate storage keeps its data.
type ObjectStore struct {
	endpoint, region, bucket, root string
	// credentials is the part of the vault properties that says how to log in.
	credentials string
	pathStyle   bool
}

// StartStorage runs FoundationDB in the namespace, and an S3 server unless
// S3_BUCKET names a bucket. The nodes get the credentials of a bucket from EKS
// Pod Identity.
func (f *Framework) StartStorage(ctx context.Context, namespace, fdbImage string) ObjectStore {
	GinkgoHelper()
	f.StartFoundationDB(ctx, namespace, fdbImage)
	store := ObjectStore{endpoint: fmt.Sprintf("http://object-store.%s:9000", namespace), region: "us-east-1", bucket: "doris", root: namespace, pathStyle: true,
		credentials: "'s3.access_key'='release-e2e', 's3.secret_key'='release-e2e-only'"}
	if f.Bucket != "" {
		store = ObjectStore{endpoint: "https://s3." + f.Region + ".amazonaws.com", region: f.Region, bucket: f.Bucket, root: namespace, credentials: "'s3.credentials_provider_type'='CONTAINER'"}
	} else {
		f.ApplyManifest(ctx, "object-store.yaml", map[string]string{"NAMESPACE": namespace})
		_, err := f.Kubectl(ctx, "-n", namespace, "rollout", "status", "deployment/object-store", "--timeout=3m")
		Expect(err).NotTo(HaveOccurred())
		_, err = f.Kubectl(ctx, "-n", namespace, "exec", "deployment/object-store", "--", "mc", "mb", "--ignore-existing", "local/"+store.bucket)
		Expect(err).NotTo(HaveOccurred())
	}
	return store
}

// StartFoundationDB runs the database that a MetaService needs.
func (f *Framework) StartFoundationDB(ctx context.Context, namespace, image string) {
	GinkgoHelper()
	f.ApplyManifest(ctx, "fdb.yaml", map[string]string{"NAMESPACE": namespace, "FDB_IMAGE": image})
	_, err := f.Kubectl(ctx, "-n", namespace, "rollout", "status", "statefulset/fdb", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
	Eventually(ctx, func() (string, error) {
		// It reports an error when the database exists already.
		_, _ = f.Kubectl(ctx, "-n", namespace, "exec", "fdb-0", "--", "fdbcli", "--exec", "configure new single ssd", "--timeout", "10")
		return f.Kubectl(ctx, "-n", namespace, "exec", "fdb-0", "--", "fdbcli", "--exec", "status minimal", "--timeout", "10")
	}).WithTimeout(2 * time.Minute).WithPolling(poll).Should(ContainSubstring("is available"))
}

// CreateVault creates the default storage vault of a cluster. Doris takes a few
// seconds to connect to its MetaService, so it tries again for a while.
func (f *Framework) CreateVault(ctx context.Context, e Endpoint, s ObjectStore) {
	GinkgoHelper()
	Eventually(ctx, func() error {
		_, err := f.SQL(ctx, e, fmt.Sprintf(`CREATE STORAGE VAULT IF NOT EXISTS release_e2e PROPERTIES ('type'='S3', 'provider'='S3', 's3.endpoint'='%s', 's3.region'='%s', 's3.bucket'='%s', 's3.root.path'='%s', 'use_path_style'='%t', %s);
SET release_e2e AS DEFAULT STORAGE VAULT;`, s.endpoint, s.region, s.bucket, s.root, s.pathStyle, s.credentials))
		return err
	}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// CreateDisaggregated creates a cluster with separate storage: one MetaService,
// three FEs, the compute group cg1 with two nodes and cg2 with one.
func (f *Framework) CreateDisaggregated(ctx context.Context, namespace, name, version string, change func(*dv1.DorisDisaggregatedCluster)) *dv1.DorisDisaggregatedCluster {
	GinkgoHelper()
	f.ConfigMap(ctx, namespace, "fe-conf", "fe.conf", feConfig)
	f.ConfigMap(ctx, namespace, "be-conf", "be.conf", cacheConfig)
	f.ConfigMap(ctx, namespace, "ms-conf", "doris_cloud.conf", recyclerConfig)
	account := "doris-s3"
	Expect(client.IgnoreAlreadyExists(f.Client.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: account}}))).To(Succeed())
	cluster := &dv1.DorisDisaggregatedCluster{}
	f.Load("ddc.yaml", map[string]string{"NAME": name, "NAMESPACE": namespace, "DORIS_VERSION": version, "SERVICE_ACCOUNT": account, "FE_SERVICE": f.ServiceSettings()}, cluster)
	if change != nil {
		change(cluster)
	}
	Expect(f.Client.Create(ctx, cluster)).To(Succeed())
	return cluster
}

// SetClusterImage changes the image of every component of a DorisCluster.
func (f *Framework) SetClusterImage(ctx context.Context, cluster *dorisv1.DorisCluster, version string) {
	GinkgoHelper()
	f.Update(ctx, cluster, func() {
		cluster.Spec.FeSpec.Image = f.Image("fe", version)
		cluster.Spec.BeSpec.Image = f.Image("be", version)
		if cluster.Spec.CnSpec != nil {
			cluster.Spec.CnSpec.Image = f.Image("be", version)
		}
	})
}

// SetDisaggregatedImage changes the image of every component.
func (f *Framework) SetDisaggregatedImage(ctx context.Context, cluster *dv1.DorisDisaggregatedCluster, version string) {
	GinkgoHelper()
	f.Update(ctx, cluster, func() {
		cluster.Spec.MetaService.Image = f.Image("ms", version)
		cluster.Spec.FeSpec.Image = f.Image("fe", version)
		for i := range cluster.Spec.ComputeGroups {
			cluster.Spec.ComputeGroups[i].Image = f.Image("be", version)
		}
	})
}

// SharedFile is what ShareFile puts into the volume.
const SharedFile = "driver.jar"

// ShareFile creates a volume that all nodes can mount, with one file in it, and
// returns the checksum of the file.
func (f *Framework) ShareFile(ctx context.Context, namespace, claim string) string {
	GinkgoHelper()
	f.ApplyManifest(ctx, "shared-files.yaml", map[string]string{"NAMESPACE": namespace, "NAME": claim, "STORAGE_CLASS": f.SharedStorageClass})
	writer := claim + "-writer"
	_, err := f.Kubectl(ctx, "-n", namespace, "wait", "pod/"+writer, "--for=jsonpath={.status.phase}=Succeeded", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
	out, err := f.Kubectl(ctx, "-n", namespace, "logs", writer)
	Expect(err).NotTo(HaveOccurred())
	Expect(out).To(MatchRegexp(`^[0-9a-f]{64} `))
	return out[:64]
}

// LoadBalancer waits for the address of a load balancer and returns it.
func (f *Framework) LoadBalancer(ctx context.Context, namespace, service string) string {
	GinkgoHelper()
	var address string
	Eventually(ctx, func() (string, error) {
		object := &corev1.Service{}
		if err := f.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: service}, object); err != nil {
			return "", err
		}
		for _, ingress := range object.Status.LoadBalancer.Ingress {
			address = ingress.Hostname + ingress.IP
		}
		return address, nil
	}).WithTimeout(5*time.Minute).WithPolling(poll).ShouldNot(BeEmpty(), "load balancer of %s", service)
	return address
}

var tabletDirectory = regexp.MustCompile(`data/(\d+)/`)

// StoredFiles counts the files of a table in the object store.
func (f *Framework) StoredFiles(ctx context.Context, t Target, s ObjectStore, tablets []string) (int, error) {
	var out string
	var err error
	if f.Bucket != "" {
		out, err = Run(ctx, "", "aws", "s3", "ls", "--recursive", "--region", s.region, "s3://"+s.bucket+"/"+s.root+"/")
	} else {
		out, err = f.Kubectl(ctx, "-n", t.Namespace, "exec", "deployment/object-store", "--", "mc", "ls", "--recursive", "local/"+s.bucket+"/"+s.root+"/")
	}
	files := 0
	for _, match := range tabletDirectory.FindAllStringSubmatch(out, -1) {
		if slices.Contains(tablets, match[1]) {
			files++
		}
	}
	return files, err
}
