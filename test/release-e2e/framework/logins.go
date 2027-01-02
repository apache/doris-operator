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
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // the format of passwords in MySQL and Doris
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	loginDriver        = "secrets-store.csi.k8s.io"
	loginDriverVersion = "1.6.2"
	loginRole          = "release-e2e"
)

// RandomPassword returns a password for one run.
func RandomPassword() string {
	password := make([]byte, 16)
	_, _ = rand.Read(password) // never fails
	return hex.EncodeToString(password)
}

// PasswordHash returns the hash that Doris stores for a password.
func PasswordHash(password string) string {
	first := sha1.Sum([]byte(password)) //nolint:gosec // see above
	second := sha1.Sum(first[:])        //nolint:gosec // see above
	return "*" + strings.ToUpper(hex.EncodeToString(second[:]))
}

// LoginStore keeps logins outside of Kubernetes, where the Secrets Store CSI
// driver reads them: in AWS Secrets Manager, or in a Vault server on kind.
type LoginStore struct {
	f      *Framework
	vault  string // the namespace of the Vault server
	prefix string // of the names in Secrets Manager
}

// StartLoginStore prepares the store for the Pods of a namespace and for the
// Operator. On kind it starts Vault, and installs the CSI driver if there is none.
func (f *Framework) StartLoginStore(ctx SpecContext, namespace string) *LoginStore {
	GinkgoHelper()
	republish := func() string {
		out, _ := f.Kubectl(ctx, "get", "csidriver", loginDriver, "-o", "jsonpath={.spec.requiresRepublish}")
		return out
	}
	if f.Provider == ProviderAWS {
		Expect(republish()).To(Equal("true"), "the Secrets Store CSI driver with rotation, see infra/aws-eks/up.sh")
		return &LoginStore{f: f, prefix: f.CloudCluster + "/" + namespace + "/"}
	}
	if republish() == "" {
		DeferCleanup(func(ctx SpecContext) {
			_, err := f.Helm(ctx, "uninstall", "secrets-store", "-n", "kube-system", "--ignore-not-found", "--wait")
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(3*time.Minute))
		_, err := f.Helm(ctx, "upgrade", "--install", "secrets-store", "secrets-store-csi-driver", "--repo", "https://kubernetes-sigs.github.io/secrets-store-csi-driver/charts",
			"--version", loginDriverVersion, "-n", "kube-system", "--set", "enableSecretRotation=true", "--set", "rotationPollInterval=15s", "--wait", "--timeout", "5m")
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(republish()).To(Equal("true"), "the CSI driver rotates logins")

	store := &LoginStore{f: f, vault: f.Namespace(ctx, "vault", nil)}
	DeferCleanup(func(ctx SpecContext) {
		_, err := f.Kubectl(ctx, "delete", "clusterrole,clusterrolebinding", store.vault+"-provider", store.vault+"-server", "--ignore-not-found")
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(time.Minute))
	f.ApplyManifest(ctx, "login-store.yaml", map[string]string{"NAMESPACE": store.vault})
	for _, workload := range []string{"deployment/vault", "daemonset/provider"} {
		_, err := f.Kubectl(ctx, "-n", store.vault, "rollout", "status", workload, "--timeout=3m")
		Expect(err).NotTo(HaveOccurred())
	}
	for _, step := range []struct {
		input string
		args  []string
	}{
		{"", []string{"auth", "enable", "kubernetes"}},
		{"", []string{"write", "auth/kubernetes/config", "kubernetes_host=https://kubernetes.default.svc"}},
		{`path "secret/data/*" { capabilities = ["read"] }`, []string{"policy", "write", loginRole, "-"}},
		{"", []string{"write", "auth/kubernetes/role/" + loginRole, "bound_service_account_names=*", "bound_service_account_namespaces=" + namespace + "," + OperatorNamespace, "policies=" + loginRole, "ttl=1h"}},
	} {
		Expect(store.askVault(ctx, step.input, step.args...)).To(Succeed())
	}
	return store
}

func (s *LoginStore) askVault(ctx context.Context, input string, args ...string) error {
	_, err := Run(ctx, input, "kubectl", append([]string{"-n", s.vault, "exec", "-i", "deployment/vault", "--", "vault"}, args...)...)
	return err
}

// Write stores a login under a name. The values go through standard input, so
// they never show up in a process list or in an error.
func (s *LoginStore) Write(ctx context.Context, name string, login map[string]string) {
	GinkgoHelper()
	text, err := json.Marshal(login)
	Expect(err).NotTo(HaveOccurred())
	if s.vault != "" {
		Expect(s.askVault(ctx, string(text), "kv", "put", "secret/"+name, "-")).To(Succeed())
		return
	}
	manager := func(ctx context.Context, input, command string, args ...string) error {
		_, err := Run(ctx, input, "aws", append([]string{"secretsmanager", command, "--region", s.f.Region}, args...)...)
		return err
	}
	id := s.prefix + name
	if manager(ctx, "", "describe-secret", "--secret-id", id) == nil {
		Expect(manager(ctx, string(text), "put-secret-value", "--secret-id", id, "--secret-string", "file:///dev/stdin")).To(Succeed())
		return
	}
	DeferCleanup(func(ctx SpecContext) {
		Expect(manager(ctx, "", "delete-secret", "--secret-id", id, "--force-delete-without-recovery")).To(Succeed())
	}, NodeTimeout(time.Minute))
	// A secret that an earlier run has deleted blocks its name for some seconds.
	Eventually(ctx, func() error {
		return manager(ctx, string(text), "create-secret", "--name", id, "--tags", "Key=doris-rt,Value="+s.f.CloudCluster, "--secret-string", "file:///dev/stdin")
	}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// Class creates a SecretProviderClass that shows fields of a login as files.
func (s *LoginStore) Class(ctx context.Context, class client.ObjectKey, name string, fields ...string) {
	GinkgoHelper()
	parameters := map[string]any{}
	var objects []map[string]any
	if s.vault != "" {
		parameters["roleName"], parameters["vaultAddress"] = loginRole, "http://vault."+s.vault+":8200"
		for _, field := range fields {
			objects = append(objects, map[string]any{"objectName": field, "secretPath": "secret/data/" + name, "secretKey": field})
		}
	} else {
		parameters["usePodIdentity"], parameters["region"] = "true", s.f.Region
		var paths []map[string]string
		for _, field := range fields {
			paths = append(paths, map[string]string{"path": field, "objectAlias": field})
		}
		objects = append(objects, map[string]any{"objectName": s.prefix + name, "objectType": "secretsmanager", "jmesPath": paths})
	}
	list, err := yaml.Marshal(objects)
	Expect(err).NotTo(HaveOccurred())
	parameters["objects"] = string(list)
	object := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"provider": map[bool]string{true: "vault", false: "aws"}[s.vault != ""], "parameters": parameters}}}
	object.SetGroupVersionKind(loginKind("SecretProviderClass"))
	object.SetNamespace(class.Namespace)
	object.SetName(class.Name)
	Expect(s.f.Client.Create(ctx, object)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(s.f.Client.Delete(ctx, object))).To(Succeed()) }, NodeTimeout(time.Minute))
}

func loginKind(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "secrets-store.csi.x-k8s.io", Version: "v1", Kind: kind}
}

// versions returns what each Pod has mounted through the classes, as "class pod" and the versions of the objects. The CSI
// driver writes them down after each rotation.
func (s *LoginStore) versions(ctx context.Context, classes []client.ObjectKey) (map[string]string, error) {
	found := map[string]string{}
	for _, class := range classes {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(loginKind("SecretProviderClassPodStatusList"))
		if err := s.f.Client.List(ctx, list, client.InNamespace(class.Namespace)); err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			status, _, _ := unstructured.NestedMap(item.Object, "status")
			if status["secretProviderClassName"] == class.Name {
				found[fmt.Sprintf("%s %v", class, status["podName"])] = mounted(status)
			}
		}
	}
	return found, nil
}

// mounted sums up the versions of the objects that a Pod has, in a fixed order.
func mounted(status map[string]any) string {
	objects, _ := status["objects"].([]any)
	var versions []string
	for _, object := range objects {
		if o, ok := object.(map[string]any); ok {
			versions = append(versions, fmt.Sprintf("%v=%v", o["id"], o["version"]))
		}
	}
	slices.Sort(versions)
	return strings.Join(versions, " ")
}

// Change stores another login, and waits until every Pod that mounts it through one of the classes has got it. It returns
// how long that took.
func (s *LoginStore) Change(ctx context.Context, name string, login map[string]string, classes ...client.ObjectKey) time.Duration {
	GinkgoHelper()
	before, err := s.versions(ctx, classes)
	Expect(err).NotTo(HaveOccurred())
	for _, class := range classes {
		Expect(slices.ContainsFunc(keysOf(before), func(pod string) bool { return strings.HasPrefix(pod, class.String()+" ") })).To(BeTrue(), "a Pod mounts %s", class)
	}
	s.Write(ctx, name, login)
	started := time.Now()
	Eventually(ctx, func() ([]string, error) {
		now, err := s.versions(ctx, classes)
		return unchanged(before, now), err
	}).WithTimeout(5*time.Minute).WithPolling(poll).Should(BeEmpty(), "Pods with the previous login")
	return time.Since(started)
}

func keysOf(m map[string]string) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// unchanged returns the keys that have the same value in both maps.
func unchanged(before, now map[string]string) []string {
	return slices.DeleteFunc(keysOf(now), func(k string) bool { return before[k] != now[k] })
}

// Binding gives the Operator the login of a cluster.
type Binding struct {
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace"`
	Name          string `json:"name"`
	NodeClass     string `json:"authSecretProviderClass"`
	OperatorClass string `json:"operatorSecretProviderClass"`
}

// BindManagement mounts logins into an Operator that Helm manages, next to those that it has. At the end of the test the
// clusters go first, because the Operator cannot work on them without their login, and Helm returns to the settings before.
func (f *Framework) BindManagement(ctx context.Context, bindings ...Binding) {
	GinkgoHelper()
	f.restoreOperatorSettings(ctx)
	out, err := f.Helm(ctx, "get", "values", operatorName, "-n", OperatorNamespace, "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	var values struct {
		Operator struct {
			Bindings []Binding `json:"managementBindings"`
		} `json:"dorisOperator"`
	}
	Expect(json.Unmarshal([]byte(out), &values)).To(Succeed())
	all, err := json.Marshal(append(values.Operator.Bindings, bindings...))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func(ctx SpecContext) {
		for _, b := range bindings {
			_, err := f.Kubectl(ctx, "-n", b.Namespace, "delete", strings.ToLower(b.Kind)+"s", b.Name, "--ignore-not-found", "--timeout=4m")
			Expect(err).NotTo(HaveOccurred())
		}
	}, NodeTimeout(5*time.Minute))
	f.InstallOperatorChart(ctx, f.OperatorVersion, "--reuse-values", "--force-conflicts", "--set-json", "dorisOperator.managementBindings="+string(all))
}

// Readers returns the containers of a Pod, the init containers first, that mount a SecretProviderClass.
func Readers(pod *corev1.Pod, class string) []string {
	volumes := map[string]bool{}
	for _, volume := range pod.Spec.Volumes {
		if volume.CSI != nil && volume.CSI.VolumeAttributes["secretProviderClass"] == class {
			volumes[volume.Name] = true
		}
	}
	var readers []string
	for _, container := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
		if slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool { return volumes[m.Name] }) {
			readers = append(readers, container.Name)
		}
	}
	return readers
}

// Mentions returns the objects of the cluster that contain one of the words, and tells whether the log of the Operator does.
// It looks into Secrets too, and never returns the words.
func (f *Framework) Mentions(ctx context.Context, words ...string) []string {
	GinkgoHelper()
	out, err := f.Kubectl(ctx, "get", "pods,statefulsets,configmaps,secrets,events,dorisclusters,dorisdisaggregatedclusters", "-A", "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	found, err := mentions([]byte(out), words)
	Expect(err).NotTo(HaveOccurred())
	if contains(f.OperatorLog(ctx), words) {
		found = append(found, "log of the Operator")
	}
	return found
}

func contains(text string, words []string) bool {
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(text, word) })
}

func mentions(list []byte, words []string) ([]string, error) {
	var objects struct{ Items []json.RawMessage }
	if err := json.Unmarshal(list, &objects); err != nil {
		return nil, err
	}
	var found []string
	for _, raw := range objects.Items {
		var object struct {
			Kind     string
			Metadata struct{ Namespace, Name string }
			Data     map[string]any
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, err
		}
		text := string(raw)
		if object.Kind == "Secret" {
			for _, value := range object.Data {
				plain, _ := base64.StdEncoding.DecodeString(fmt.Sprint(value))
				text += "\n" + string(plain)
			}
		}
		if contains(text, words) {
			found = append(found, object.Kind+" "+object.Metadata.Namespace+"/"+object.Metadata.Name)
		}
	}
	return found, nil
}

// Logins returns the accounts that sent statements to an FE since it started, by the Pod that they came from. Doris writes
// its audit log with a delay of some seconds.
func (f *Framework) Logins(ctx context.Context, namespace, pod string) (map[string][]string, error) {
	log, err := f.Exec(ctx, namespace, pod, "fe", "grep -hoE '[|](Client|User)=[^|]*' /opt/apache-doris/fe/log/fe.audit.log")
	if err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := f.Client.List(ctx, pods); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, p := range pods.Items {
		if !p.Spec.HostNetwork && p.Status.PodIP != "" {
			names[p.Status.PodIP] = p.Name
		}
	}
	return accounts(log, names), nil
}

var auditField = regexp.MustCompile(`[|](Client|User)=([^|\n]*)`)

// accounts reads the fields Client and User of an audit log, which follow each other for every statement.
func accounts(log string, names map[string]string) map[string][]string {
	found := map[string][]string{}
	var from string
	for _, field := range auditField.FindAllStringSubmatch(log, -1) {
		if field[1] == "Client" {
			address, _, _ := strings.Cut(field[2], ":")
			from = names[address]
			continue
		}
		if from != "" && !slices.Contains(found[from], field[2]) {
			found[from] = append(found[from], field[2])
		}
	}
	return found
}
