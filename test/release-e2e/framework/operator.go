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
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// OperatorNamespace is where the documentation installs the Operator.
	OperatorNamespace = "doris"
	operatorName      = "doris-operator"
	operatorLease     = "e1370669.selectdb.com"
)

// OperatorInstalled tells whether the Operator Deployment exists.
func (f *Framework) OperatorInstalled(ctx context.Context) bool {
	GinkgoHelper()
	err := f.Client.Get(ctx, types.NamespacedName{Namespace: OperatorNamespace, Name: operatorName}, &appsv1.Deployment{})
	if client.IgnoreNotFound(err) != nil {
		Expect(err).NotTo(HaveOccurred())
	}
	return err == nil
}

// OperatorImages returns the images of the running Operator.
func (f *Framework) OperatorImages(ctx context.Context) []string {
	GinkgoHelper()
	deployment := &appsv1.Deployment{}
	Expect(f.Client.Get(ctx, types.NamespacedName{Namespace: OperatorNamespace, Name: operatorName}, deployment)).To(Succeed())
	var images []string
	for _, container := range deployment.Spec.Template.Spec.Containers {
		images = append(images, container.Image)
	}
	return images
}

// InstallOperatorChart installs or upgrades the Operator with Helm and waits
// until the new Pod leads. Later changes to an Operator that Helm took over
// from the manifests need force, because kubectl still owns fields.
func (f *Framework) InstallOperatorChart(ctx context.Context, version string, args ...string) {
	GinkgoHelper()
	command := []string{"upgrade", "--install", operatorName, f.Chart(operatorName, version), "-n", OperatorNamespace, "--create-namespace",
		"--set", "dorisOperator.image.repository=" + f.Repository, "--set", "dorisOperator.image.tag=" + OperatorTag(version)}
	_, err := f.Helm(ctx, append(command, args...)...)
	Expect(err).NotTo(HaveOccurred())
	f.WaitOperatorLeads(ctx)
}

// ApplyOperatorManifest installs an Operator version from its manifest, as the
// documentation describes it. Only the image repository is changed. The
// manifest is config/operator/operator.yaml unless another one is given.
func (f *Framework) ApplyOperatorManifest(ctx context.Context, version string, path ...string) {
	GinkgoHelper()
	manifest := f.SourceFile(ctx, version, append(path, "config/operator/operator.yaml")[0])
	for _, tag := range []string{"operator-latest", OperatorTag(version)} {
		manifest = strings.ReplaceAll(manifest, "apache/doris:"+tag, f.Repository+":"+OperatorTag(version))
	}
	_, err := Run(ctx, manifest, "kubectl", "apply", "-f", "-")
	Expect(err).NotTo(HaveOccurred())
	f.WaitOperatorLeads(ctx)
}

// SourceFile reads a file of the version under test from SOURCE_DIR, and a file
// of an older version from its Git tag there.
func (f *Framework) SourceFile(ctx context.Context, version, path string) string {
	GinkgoHelper()
	if version == f.OperatorVersion {
		content, err := os.ReadFile(filepath.Join(f.SourceDir, path))
		Expect(err).NotTo(HaveOccurred())
		return string(content)
	}
	content, err := Run(ctx, "", "git", "-C", f.SourceDir, "show", version+":"+path)
	Expect(err).NotTo(HaveOccurred(), "the Git tags have to be there")
	return content
}

// OperatorVersionOutput runs the image of the installed Operator to print its
// version and the commit it was built from.
func (f *Framework) OperatorVersionOutput(ctx context.Context) string {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "run", "operator-version", "--image="+f.OperatorImages(ctx)[0], "--restart=Never", "--", "--version")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", f.toolsNamespace(), "wait", "pod/operator-version", "--for=jsonpath={.status.phase}=Succeeded", "--timeout=2m")
	Expect(err).NotTo(HaveOccurred())
	out, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "logs", "operator-version")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", f.toolsNamespace(), "delete", "pod", "operator-version", "--wait=false")
	Expect(err).NotTo(HaveOccurred())
	return out
}

// InstallClusterChart installs or upgrades a cluster with one of the charts. The
// values come from a file of this suite.
func (f *Framework) InstallClusterChart(ctx context.Context, chart, version, namespace, release, values string, vars map[string]string) {
	GinkgoHelper()
	text, err := f.Render(values, vars)
	Expect(err).NotTo(HaveOccurred())
	_, err = Run(ctx, text, "helm", "upgrade", "--install", release, f.Chart(chart, version), "-n", namespace, "-f", "-")
	Expect(err).NotTo(HaveOccurred())
}

// StopOperator stops the Operator as the upgrade and the return guides do.
func (f *Framework) StopOperator(ctx context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", OperatorNamespace, "scale", "deployment/"+operatorName, "--replicas=0")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", OperatorNamespace, "wait", "--for=delete", "pod", "-l", "control-plane="+operatorName, "--timeout=2m")
	Expect(err).NotTo(HaveOccurred())
}

// WaitOperatorLeads waits until the newest Operator Pod holds the lease. A Pod
// that is ready does not work yet while another one leads.
func (f *Framework) WaitOperatorLeads(ctx context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", OperatorNamespace, "rollout", "status", "deployment/"+operatorName, "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
	Eventually(ctx, func(g Gomega) {
		pods := &corev1.PodList{}
		g.Expect(f.Client.List(ctx, pods, client.InNamespace(OperatorNamespace), client.MatchingLabels{"control-plane": operatorName})).To(Succeed())
		g.Expect(pods.Items).NotTo(BeEmpty())
		newest := pods.Items[0]
		for _, pod := range pods.Items {
			if newest.CreationTimestamp.Before(&pod.CreationTimestamp) {
				newest = pod
			}
		}
		lease := &coordinationv1.Lease{}
		g.Expect(f.Client.Get(ctx, types.NamespacedName{Namespace: OperatorNamespace, Name: operatorLease}, lease)).To(Succeed())
		g.Expect(lease.Spec.HolderIdentity).To(HaveValue(HavePrefix(newest.Name)))
	}).WithTimeout(3 * time.Minute).WithPolling(poll).Should(Succeed())
}

// ScaleOperator runs several Operator Pods, of which one works. The chart has no value for it and always asks for one, so
// this has to come after all changes with Helm, and the next one goes back to one Pod.
func (f *Framework) ScaleOperator(ctx context.Context, replicas int) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", OperatorNamespace, "scale", "deployment/"+operatorName, "--replicas="+strconv.Itoa(replicas))
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", OperatorNamespace, "rollout", "status", "deployment/"+operatorName, "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
}

// OperatorLeader returns the Operator Pod that holds the lease, or nothing while nobody does.
func (f *Framework) OperatorLeader(ctx context.Context) (string, error) {
	lease := &coordinationv1.Lease{}
	err := f.Client.Get(ctx, types.NamespacedName{Namespace: OperatorNamespace, Name: operatorLease}, lease)
	pod, _, _ := strings.Cut(ptr.Deref(lease.Spec.HolderIdentity, ""), "_")
	return pod, err
}

// OperatorSince returns when the Operator that works now took the lease.
func (f *Framework) OperatorSince(ctx context.Context) time.Time {
	GinkgoHelper()
	lease := &coordinationv1.Lease{}
	Expect(f.Client.Get(ctx, types.NamespacedName{Namespace: OperatorNamespace, Name: operatorLease}, lease)).To(Succeed())
	return ptr.Deref(lease.Spec.AcquireTime, metav1.MicroTime{}).Time
}

// CrashOperator kills the process of an Operator Pod from its node. A Pod that is deleted, even by force, still has a
// moment to give its lease back. This one has not, so the others have to wait until the lease runs out.
func (f *Framework) CrashOperator(ctx context.Context, name string) {
	GinkgoHelper()
	pod := f.Pod(ctx, OperatorNamespace, name)
	Expect(pod.Status.ContainerStatuses).To(HaveLen(1))
	_, id, _ := strings.Cut(pod.Status.ContainerStatuses[0].ContainerID, "://")
	Expect(id).NotTo(BeEmpty(), "container of %s", name)
	f.OnNode(ctx, pod.Spec.NodeName, `for p in /proc/[0-9]*; do if grep -q `+id+` "$p/cgroup" 2> /dev/null; then kill -9 "${p#/proc/}" && found=yes; fi; done; [ "$found" = yes ]`)
}

// WaitCRDs waits until the API server serves the CRDs of the Operator.
func (f *Framework) WaitCRDs(ctx context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "wait", "--for=condition=Established", "--timeout=1m",
		"crd/dorisclusters.doris.selectdb.com", "crd/dorisdisaggregatedclusters.disaggregated.cluster.doris.com", "crd/dorisscaletargets.autoscaling.doris.apache.org")
	Expect(err).NotTo(HaveOccurred())
}

// CreateCRDs installs the CRDs of a version into a cluster without any. Never
// do this over newer CRDs: older ones drop settings from the clusters.
func (f *Framework) CreateCRDs(ctx context.Context, version string) {
	GinkgoHelper()
	_, err := Run(ctx, f.SourceFile(ctx, version, "config/crd/bases/crds.yaml"), "kubectl", "create", "-f", "-")
	Expect(err).NotTo(HaveOccurred())
}

// UpdateCRDs brings the CRDs to the version under test as the README of the
// chart describes it. It takes over the fields of another owner, which is Helm
// or kubectl create, only after a conflict, and file by file.
func (f *Framework) UpdateCRDs(ctx context.Context) {
	GinkgoHelper()
	dir := filepath.Join(f.SourceDir, "config/crd/bases")
	if _, err := f.Kubectl(ctx, "apply", "--server-side", "--dry-run=server", "-f", filepath.Join(dir, "crds.yaml")); err != nil {
		Expect(err).To(MatchError(ContainSubstring("conflict")))
		for _, file := range []string{"doris.selectdb.com_dorisclusters.yaml", "disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml"} {
			_, err := f.Kubectl(ctx, "apply", "--server-side", "--force-conflicts", "-f", filepath.Join(dir, file))
			Expect(err).NotTo(HaveOccurred())
		}
	}
	_, err := f.Kubectl(ctx, "apply", "--server-side", "-f", filepath.Join(dir, "crds.yaml"))
	Expect(err).NotTo(HaveOccurred())
	f.WaitCRDs(ctx)
}

// DeleteOldWebhooks deletes what the manifest of 26.0.1 leaves behind, as
// doc/operation/operator_rbac.md describes it.
func (f *Framework) DeleteOldWebhooks(ctx context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "delete", "--ignore-not-found", "mutatingwebhookconfiguration/doris-operator-mutate-webhook", "validatingwebhookconfiguration/doris-operator-validate-webhook")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", OperatorNamespace, "delete", "--ignore-not-found", "service/doris-operator-service", "secret/doris-operator-secret-cert")
	Expect(err).NotTo(HaveOccurred())
}

// ReturnOperator goes back to an older version as doc/operation/operator_rollback.md
// describes it. The StatefulSets go and the Pods stay. The old version then
// creates the StatefulSets again.
func (f *Framework) ReturnOperator(ctx context.Context, version string) {
	GinkgoHelper()
	f.StopOperator(ctx)
	for _, label := range []string{"app.doris.ownerreference/name", "app.doris.disaggregated.cluster"} {
		_, err := f.Kubectl(ctx, "delete", "statefulsets", "-A", "-l", label, "--cascade=orphan")
		Expect(err).NotTo(HaveOccurred())
	}
	f.ApplyOperatorManifest(ctx, version)
}

// DocumentedManifest returns the manifest that a guide applies with a here
// document, so that the test uses what the users read.
func (f *Framework) DocumentedManifest(ctx context.Context, path, heading string) string {
	GinkgoHelper()
	_, section, found := strings.Cut(f.SourceFile(ctx, f.OperatorVersion, path), heading)
	Expect(found).To(BeTrue(), "%s has no %q", path, heading)
	_, rest, found := strings.Cut(section, "<<'EOF'\n")
	Expect(found).To(BeTrue(), "%s has no manifest after %q", path, heading)
	manifest, _, _ := strings.Cut(rest, "\nEOF")
	return manifest
}

// OperatorLog returns the log of the running Operator.
func (f *Framework) OperatorLog(ctx context.Context) string {
	GinkgoHelper()
	out, err := f.Kubectl(ctx, "-n", OperatorNamespace, "logs", "deployment/"+operatorName, "--all-containers", "--tail=-1")
	Expect(err).NotTo(HaveOccurred())
	return out
}

// DeleteOperator removes the Operator and its CRDs. Kubernetes would delete the
// clusters with the CRDs, so it stops if there are any.
func (f *Framework) DeleteOperator(ctx context.Context) {
	GinkgoHelper()
	clusters, err := f.Kubectl(ctx, "get", "dorisclusters,dorisdisaggregatedclusters", "-A", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	Expect(clusters).To(BeEmpty(), "clusters that would be deleted with the CRDs")
	_, err = f.Helm(ctx, "uninstall", operatorName, "-n", OperatorNamespace, "--ignore-not-found", "--wait")
	Expect(err).NotTo(HaveOccurred())
	_, err = Run(ctx, f.SourceFile(ctx, f.OperatorVersion, "config/operator/operator.yaml"), "kubectl", "delete", "--ignore-not-found", "-f", "-")
	Expect(err).NotTo(HaveOccurred())
	f.DeleteOldWebhooks(ctx)
	// A test that fails between the return to the previous version and the next upgrade leaves the role that
	// doc/operation/operator_rollback.md adds for the previous version.
	_, err = f.Kubectl(ctx, "delete", "clusterrole,clusterrolebinding", "doris-operator-"+f.PreviousOperatorVersion+"-pods", "--ignore-not-found")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "delete", "crd", "--ignore-not-found", "dorisclusters.doris.selectdb.com", "dorisdisaggregatedclusters.disaggregated.cluster.doris.com", "dorisscaletargets.autoscaling.doris.apache.org")
	Expect(err).NotTo(HaveOccurred())
}

// Leftovers returns the objects that only older versions install: webhook
// configurations and a Secret with a self-signed certificate.
func (f *Framework) Leftovers(ctx context.Context) []string {
	GinkgoHelper()
	out, err := f.Kubectl(ctx, "get", "mutatingwebhookconfigurations,validatingwebhookconfigurations", "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	var list struct {
		Items []struct {
			Kind     string
			Metadata struct{ Name string }
		}
	}
	Expect(json.Unmarshal([]byte(out), &list)).To(Succeed())
	var found []string
	for _, item := range list.Items {
		if strings.Contains(item.Metadata.Name, "doris") {
			found = append(found, item.Kind+" "+item.Metadata.Name)
		}
	}
	secrets := &corev1.SecretList{}
	Expect(f.Client.List(ctx, secrets, client.InNamespace(OperatorNamespace))).To(Succeed())
	for _, secret := range secrets.Items {
		if secret.Type != "helm.sh/release.v1" {
			found = append(found, "Secret "+secret.Name)
		}
	}
	return found
}

// OperatorPod returns the Pod of the Operator.
func (f *Framework) OperatorPod(ctx context.Context) corev1.Pod {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(f.Client.List(ctx, pods, client.InNamespace(OperatorNamespace), client.MatchingLabels{"control-plane": operatorName})).To(Succeed())
	Expect(pods.Items).To(HaveLen(1))
	return pods.Items[0]
}

// OperatorMay asks Kubernetes whether the Operator has a permission in its own namespace.
func (f *Framework) OperatorMay(ctx context.Context, verb, resource string) bool {
	GinkgoHelper()
	return f.OperatorMayIn(ctx, OperatorNamespace, verb, resource)
}

// OperatorMayIn asks Kubernetes whether the Operator has a permission in a namespace.
func (f *Framework) OperatorMayIn(ctx context.Context, namespace, verb, resource string) bool {
	GinkgoHelper()
	// kubectl reports "no" with an error.
	out, err := f.Kubectl(ctx, "auth", "can-i", verb, resource, "-n", namespace, "--as=system:serviceaccount:"+OperatorNamespace+":"+operatorName)
	answer, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	Expect(answer).To(BeElementOf("yes", "no"), "%v", err)
	return answer == "yes"
}

// ExpectOperatorHealthy checks that the Operator runs and has not crashed since the tests started.
func (f *Framework) ExpectOperatorHealthy(ctx context.Context) {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(f.Client.List(ctx, pods, client.InNamespace(OperatorNamespace), client.MatchingLabels{"control-plane": operatorName})).To(Succeed())
	Expect(pods.Items).NotTo(BeEmpty())
	for _, pod := range pods.Items {
		Expect(podReady(&pod)).To(BeTrue(), pod.Name)
		for _, status := range pod.Status.ContainerStatuses {
			last := status.LastTerminationState.Terminated
			Expect(last == nil || last.FinishedAt.Time.Before(f.started)).To(BeTrue(), "%s ended: %+v", pod.Name, last)
		}
	}
}
