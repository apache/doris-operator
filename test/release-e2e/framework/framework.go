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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/test/release-e2e/manifests"
)

// NamespacePrefix starts the name of every namespace that the tests create.
const NamespacePrefix = "rt-e2e-"

// Framework talks to the cluster under test.
type Framework struct {
	Config
	Client  client.Client
	started time.Time
}

// New connects to the cluster that KUBECONFIG names.
func New(config Config) (*Framework, error) {
	access, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	access.QPS, access.Burst = 50, 100
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, dorisv1.AddToScheme, dv1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	transport, err := transportFor(access)
	if err != nil {
		return nil, err
	}
	c, err := client.New(access, client.Options{Scheme: scheme, HTTPClient: &http.Client{Transport: transport}})
	return &Framework{Config: config, Client: c, started: time.Now()}, err
}

// patient sends a request again if the API server refuses its token, or if the request did not reach it. A token of EKS
// ends with the login that it was made with, which may be earlier than the token says. client-go gets a new token only
// after such a refusal, and the refused request has failed by then.
type patient struct{ http.RoundTripper }

func transportFor(access *rest.Config) (http.RoundTripper, error) {
	transport, err := rest.TransportFor(access)
	return patient{transport}, err
}

func (p patient) RoundTrip(request *http.Request) (*http.Response, error) {
	refused := false
	for try := 1; ; try++ {
		sent := request.Clone(request.Context()) // client-go writes the token into the request that it sends
		if try > 1 && request.GetBody != nil {
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			sent.Body = body
		}
		response, err := p.RoundTripper.RoundTrip(sent)
		reason := ""
		switch {
		case request.Body != nil && request.GetBody == nil:
			return response, err
		case err != nil && notSent(err) && waitConnect(request.Context(), try):
			reason = "no connection to the API server"
		case err == nil && response.StatusCode == http.StatusUnauthorized && !refused:
			refused, reason = true, "the API server refused the token"
			_ = response.Body.Close()
		default:
			return response, err
		}
		fmt.Fprintf(GinkgoWriter, "%s %s, sending %s %s again\n", time.Now().Format(time.TimeOnly), reason, request.Method, request.URL.Path)
	}
}

var variable = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)

// Render fills the variables of a manifest. The repository, the Doris version
// and the node selectors have defaults. A variable without a value is an error.
func (f *Framework) Render(manifest string, vars map[string]string) (string, error) {
	text, err := manifests.Files.ReadFile(manifest)
	if err != nil {
		return "", err
	}
	defaults := map[string]string{
		"DORIS_REPOSITORY":     f.Repository,
		"DORIS_HOME":           "${DORIS_HOME}", // for Doris, in its configuration files
		"DORIS_VERSION":        f.DorisVersion,
		"NODE_SELECTOR":        selector(f.NodePool),
		"CLIENT_NODE_SELECTOR": selector(f.ClientPool),
		"DNS_POLICY":           "ClusterFirst",
	}
	var missing []string
	out := variable.ReplaceAllStringFunc(string(text), func(match string) string {
		name := variable.FindStringSubmatch(match)[1]
		if value, ok := vars[name]; ok {
			return value
		}
		if value, ok := defaults[name]; ok {
			return value
		}
		missing = append(missing, name)
		return match
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("%s needs a value for %s", manifest, strings.Join(missing, ", "))
	}
	return out, nil
}

// Load reads a manifest with one object into a typed object, so that a test can
// change fields before it creates the object.
func (f *Framework) Load(manifest string, vars map[string]string, into client.Object) {
	GinkgoHelper()
	text, err := f.Render(manifest, vars)
	Expect(err).NotTo(HaveOccurred())
	Expect(yaml.UnmarshalStrict([]byte(text), into)).To(Succeed(), manifest)
}

// ApplyManifest renders a manifest and sends it.
func (f *Framework) ApplyManifest(ctx context.Context, manifest string, vars map[string]string) {
	GinkgoHelper()
	text, err := f.Render(manifest, vars)
	Expect(err).NotTo(HaveOccurred())
	Expect(f.Apply(ctx, text)).To(Succeed(), manifest)
}

// Update changes an object as a user would with kubectl edit: only the fields
// that change touches are sent.
func (f *Framework) Update(ctx context.Context, object client.Object, change func()) {
	GinkgoHelper()
	Expect(f.Client.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
	before := object.DeepCopyObject().(client.Object)
	change()
	Expect(f.Client.Patch(ctx, object, client.MergeFrom(before))).To(Succeed())
}

// Namespace creates a namespace for a test and deletes it at the end. The
// clusters go first, so that the Operator can clean up after them.
func (f *Framework) Namespace(ctx SpecContext, name string, labels map[string]string) string {
	GinkgoHelper()
	name = NamespacePrefix + name
	if f.Separate && f.Run != "" {
		name += "-" + f.Run
	}
	Expect(f.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() && f.KeepFailed {
			GinkgoWriter.Printf("keeping namespace %s\n", name)
			return
		}
		f.DeleteNamespace(ctx, name)
	}, NodeTimeout(10*time.Minute))
	// Kubernetes refuses Pods until the namespace has this ServiceAccount.
	Eventually(ctx, func() error {
		return f.Client.Get(ctx, client.ObjectKey{Namespace: name, Name: "default"}, &corev1.ServiceAccount{})
	}).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
	return name
}

// DeleteNamespace deletes the clusters of a namespace and then the namespace.
func (f *Framework) DeleteNamespace(ctx context.Context, name string) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", name, "delete", "dorisclusters,dorisdisaggregatedclusters", "--all", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
	// Kubernetes deletes the Pods of a namespace first and looks again after half of their longest grace period, which is
	// minutes for an FE. So let the Pods go before.
	_, err = f.Kubectl(ctx, "-n", name, "delete", "statefulsets,deployments,jobs,pods", "--all", "--timeout=6m")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "delete", "namespace", name, "--ignore-not-found", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
}

// CollectEvidence stores what is needed to explain a failure. It leaves out
// Secrets and reports nothing but what it could not store.
func (f *Framework) CollectEvidence(ctx context.Context, name string) {
	dir := filepath.Join(f.EvidenceDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		GinkgoWriter.Printf("no evidence: %v\n", err)
		return
	}
	var wait sync.WaitGroup
	slots := make(chan struct{}, 8)
	store := func(file string, args ...string) {
		wait.Add(1)
		go func() {
			defer wait.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			out, err := f.Kubectl(ctx, args...)
			if err != nil {
				out += "\n" + err.Error()
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(out), 0o644); err != nil {
				GinkgoWriter.Printf("no evidence: %v\n", err)
			}
		}()
	}
	store("clusters.yaml", "get", "dorisclusters,dorisdisaggregatedclusters", "-A", "-o", "yaml")
	store("workloads.txt", "get", "statefulsets,pods,pvc,services,nodes", "-A", "-o", "wide")
	store("statefulsets.yaml", "get", "statefulsets", "-A", "-o", "yaml")
	store("events.txt", "get", "events", "-A", "--sort-by=.lastTimestamp")
	store("operator.log", "-n", OperatorNamespace, "logs", "deployment/doris-operator", "--tail=10000")
	store("operator-previous.log", "-n", OperatorNamespace, "logs", "deployment/doris-operator", "--tail=2000", "--previous")
	pods := &corev1.PodList{}
	if err := f.Client.List(ctx, pods); err != nil {
		GinkgoWriter.Printf("no Pod logs: %v\n", err)
	}
	for _, pod := range pods.Items {
		if !strings.HasPrefix(pod.Namespace, "rt-") {
			continue
		}
		file := pod.Namespace + "-" + pod.Name
		store(file+".log", "-n", pod.Namespace, "logs", pod.Name, "--all-containers", "--prefix", "--tail=1000")
		if !podReady(&pod) {
			store(file+".txt", "-n", pod.Namespace, "describe", "pod", pod.Name)
		}
	}
	wait.Wait()
	GinkgoWriter.Printf("evidence is in %s\n", dir)
}

func podReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
