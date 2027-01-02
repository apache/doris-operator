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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ComputeGroupLabel holds the ID of the compute group that a Pod belongs to.
const ComputeGroupLabel = "app.doris.disaggregated.cg-uniqueid"

// Pod reads a Pod that has to exist.
func (f *Framework) Pod(ctx context.Context, namespace, name string) *corev1.Pod {
	GinkgoHelper()
	pod := &corev1.Pod{}
	Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod)).To(Succeed())
	return pod
}

// Node reads the node that a Pod runs on.
func (f *Framework) Node(ctx context.Context, pod *corev1.Pod) *corev1.Node {
	GinkgoHelper()
	node := &corev1.Node{}
	Expect(f.Client.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, node)).To(Succeed())
	return node
}

// HoldNode makes sure that a pool has a node and returns its name. An autoscaler only adds one for a Pod that has to
// wait, so a Pod that does nothing stays there until the test ends.
func (f *Framework) HoldNode(ctx context.Context, pool string) string {
	GinkgoHelper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.toolsNamespace(), Name: "hold-" + pool},
		Spec: corev1.PodSpec{
			NodeSelector:                  map[string]string{"doris-rt/pool": pool},
			Tolerations:                   []corev1.Toleration{{Key: "doris-rt/pool", Operator: corev1.TolerationOpExists}},
			TerminationGracePeriodSeconds: ptr.To(int64(1)),
			Containers:                    []corev1.Container{{Name: "hold", Image: f.Image("fe", f.DorisVersion), Command: []string{"sleep", "infinity"}}},
		},
	}
	Expect(f.Client.Create(ctx, pod)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(f.Client.Delete(ctx, pod)) })
	_, err := f.Kubectl(ctx, "-n", pod.Namespace, "wait", "pod/"+pod.Name, "--for=condition=Ready", "--timeout=10m")
	Expect(err).NotTo(HaveOccurred())
	return f.Pod(ctx, pod.Namespace, pod.Name).Spec.NodeName
}

// LabelNode puts a label on a node until the end of the test.
func (f *Framework) LabelNode(ctx context.Context, node, key, value string) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "label", "node", node, key+"="+value)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func(ctx SpecContext) error {
		if _, err := f.Kubectl(ctx, "get", "node", node); err != nil {
			return nil // an autoscaler has removed it
		}
		_, err := f.Kubectl(ctx, "label", "node", node, key+"-")
		return err
	}, NodeTimeout(time.Minute))
}

// ForgetPreparation makes a kind node look like one that no administrator has prepared. All kind nodes share the kernel
// of the machine, so no other test may run at the same time. In a cloud, the nodes of ELASTIC_POOL are like that.
func (f *Framework) ForgetPreparation(ctx context.Context, node string) {
	GinkgoHelper()
	if f.Provider != ProviderKind {
		return
	}
	set := func(ctx context.Context, value string) error {
		_, err := Run(ctx, "", "docker", "exec", node, "sysctl", "-w", "vm.max_map_count="+value)
		return err
	}
	Expect(set(ctx, "524288")).To(Succeed())
	DeferCleanup(func(ctx context.Context) error { return set(ctx, "2000000") })
}

// OwnVolumes gives the files of all volumes in a namespace to a user and keeps doing so until the returned function is
// called, as a storage administrator does for storage without support for fsGroup. Volumes of kind are such storage. In a
// cloud it does nothing, because Kubernetes changes the group of the files itself.
func (f *Framework) OwnVolumes(ctx context.Context, namespace string, id int) func() {
	GinkgoHelper()
	if f.Provider != ProviderKind {
		return func() {}
	}
	var commands [][]string
	volumes := &corev1.PersistentVolumeList{}
	Expect(f.Client.List(ctx, volumes)).To(Succeed())
	for _, volume := range volumes.Items {
		if volume.Spec.ClaimRef == nil || volume.Spec.ClaimRef.Namespace != namespace {
			continue
		}
		path := ""
		if volume.Spec.HostPath != nil {
			path = volume.Spec.HostPath.Path
		} else if volume.Spec.Local != nil {
			path = volume.Spec.Local.Path
		}
		Expect(path).NotTo(BeEmpty(), "directory of the volume %s", volume.Name)
		node := volume.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Values[0]
		commands = append(commands, []string{"exec", node, "chown", "-R", fmt.Sprintf("%d:%d", id, id), path})
	}
	Expect(commands).NotTo(BeEmpty(), "volumes in %s", namespace)
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			for _, command := range commands {
				_, _ = Run(ctx, "", "docker", command...) // Files come and go while the old Pod runs. The next round gets them.
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}()
	return func() { stop(); <-done }
}

// ReadyNodes counts the nodes with a label that are ready and take new Pods.
func (f *Framework) ReadyNodes(ctx context.Context, label, value string) (int, error) {
	nodes := &corev1.NodeList{}
	err := f.Client.List(ctx, nodes, client.MatchingLabels{label: value})
	ready := 0
	for _, node := range nodes.Items {
		if nodeReady(&node) {
			ready++
		}
	}
	return ready, err
}

// WaitNodesGone waits until Kubernetes has noticed that machines are gone. That takes almost a minute.
func (f *Framework) WaitNodesGone(ctx context.Context, names ...string) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		var left []string
		for _, name := range names {
			node := &corev1.Node{}
			err := f.Client.Get(ctx, client.ObjectKey{Name: name}, node)
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			if err == nil && nodeReady(node) {
				left = append(left, name)
			}
		}
		return left, nil
	}).WithTimeout(5*time.Minute).WithPolling(poll).Should(BeEmpty(), "nodes that Kubernetes still takes for ready")
}

// NodeRecovered tells whether the machine of a killed node was replaced. In a
// cloud the old node goes and another one joins. On kind it comes back.
func (f *Framework) NodeRecovered(ctx context.Context, name string, count int) (bool, error) {
	node := &corev1.Node{}
	err := f.Client.Get(ctx, client.ObjectKey{Name: name}, node)
	if f.Provider == ProviderKind {
		return err == nil && nodeReady(node), err
	}
	if client.IgnoreNotFound(err) != nil || err == nil {
		return false, err
	}
	ready, err := f.ReadyNodes(ctx, "doris-rt/pool", f.NodePool)
	return ready >= count, err
}

func nodeReady(node *corev1.Node) bool {
	return !node.Spec.Unschedulable && slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// WorkerNodes returns the nodes that run Pods of the targets. It leaves out those that a test has to leave alone: on kind
// the ones that run the control plane, and in a cloud all that are not in the node group of the databases.
func (f *Framework) WorkerNodes(ctx context.Context, targets ...Target) []string {
	GinkgoHelper()
	var names []string
	for _, t := range targets {
		pods := &corev1.PodList{}
		Expect(f.Client.List(ctx, pods, client.InNamespace(t.Namespace))).To(Succeed())
		for _, pod := range pods.Items {
			if shortLived(&pod) || pod.Spec.NodeName == "" || slices.Contains(names, pod.Spec.NodeName) {
				continue
			}
			labels := f.Node(ctx, &pod).Labels
			_, control := labels["node-role.kubernetes.io/control-plane"]
			if !control && (f.Provider == ProviderKind || labels["doris-rt/pool"] == f.NodePool) {
				names = append(names, pod.Spec.NodeName)
			}
		}
	}
	slices.Sort(names)
	return names
}

// Drain moves the Pods away from a node, as an administrator does before
// maintenance.
func (f *Framework) Drain(ctx context.Context, node string) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "drain", node, "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout=15m")
	Expect(err).NotTo(HaveOccurred())
}

func (f *Framework) instance(ctx context.Context, node string) string {
	GinkgoHelper()
	id, err := f.Kubectl(ctx, "get", "node", node, "-o", "jsonpath={.spec.providerID}")
	Expect(err).NotTo(HaveOccurred())
	return id[strings.LastIndex(id, "/")+1:]
}

// AWS runs the AWS CLI in the region of the cluster.
func (f *Framework) AWS(ctx context.Context, args ...string) string {
	GinkgoHelper()
	out, err := Run(ctx, "", "aws", append(args, "--region", f.Region, "--output", "text")...)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// Eksctl runs eksctl for the cluster under test.
func (f *Framework) Eksctl(ctx context.Context, args ...string) {
	GinkgoHelper()
	_, err := Run(ctx, "", "eksctl", args...)
	Expect(err).NotTo(HaveOccurred())
}

// UpgradeControlPlane brings the control plane to a version of Kubernetes.
func (f *Framework) UpgradeControlPlane(ctx context.Context, version string) {
	GinkgoHelper()
	f.upgrade(ctx, []string{"describe-cluster", "--name", f.CloudCluster, "--query", "cluster.[version,status]"},
		"upgrade", "cluster", "--name", f.CloudCluster, "--version", version, "--approve")
}

// UpgradeNodeGroup replaces the machines of the databases. The arguments of eksctl name the version.
func (f *Framework) UpgradeNodeGroup(ctx context.Context, args ...string) {
	GinkgoHelper()
	f.upgrade(ctx, []string{"describe-nodegroup", "--cluster-name", f.CloudCluster, "--nodegroup-name", f.NodeGroup, "--query", "nodegroup.[version,releaseVersion,status]"},
		append([]string{"upgrade", "nodegroup", "--cluster", f.CloudCluster, "--name", f.NodeGroup}, args...)...)
}

// upgrade runs eksctl and waits until EKS is active again with another version. A connection that breaks stops eksctl, but
// not the upgrade, so this asks EKS for the result. The query of describe has to end with the status.
func (f *Framework) upgrade(ctx context.Context, describe []string, args ...string) {
	GinkgoHelper()
	state := func() (string, error) {
		out, err := Run(ctx, "", "aws", append(append([]string{"eks"}, describe...), "--region", f.Region, "--output", "text")...)
		return strings.TrimSpace(out), err
	}
	var before string
	Eventually(ctx, func() (err error) { before, err = state(); return err }).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
	Expect(before).To(HaveSuffix("ACTIVE"), "the state before the upgrade")
	_, failed := Run(ctx, "", "eksctl", args...)
	if failed != nil {
		AddReportEntry("eksctl stopped", failed.Error())
	}
	unchanged := 0
	Eventually(ctx, func() (string, error) {
		now, err := state()
		if err == nil && now == before {
			if unchanged++; unchanged > 4 {
				return now, StopTrying("nothing was upgraded").Wrap(failed)
			}
			return "", nil
		}
		return now, err
	}).WithTimeout(45*time.Minute).WithPolling(15*time.Second).Should(HaveSuffix("ACTIVE"), "the state after the upgrade")
}

// ScaleNodeGroup changes the number of machines of the databases and waits for them. A machine that takes no more Pods is
// not gone yet, so without any it waits until the last one has left the cluster.
func (f *Framework) ScaleNodeGroup(ctx context.Context, count int) {
	GinkgoHelper()
	f.Eksctl(ctx, "scale", "nodegroup", "--cluster", f.CloudCluster, "--name", f.NodeGroup, "--nodes", strconv.Itoa(count))
	Eventually(ctx, func() (int, error) {
		if count > 0 {
			return f.ReadyNodes(ctx, "doris-rt/pool", f.NodePool)
		}
		nodes := &corev1.NodeList{}
		err := f.Client.List(ctx, nodes, client.MatchingLabels{"doris-rt/pool": f.NodePool})
		return len(nodes.Items), err
	}).WithTimeout(10*time.Minute).WithPolling(5*time.Second).Should(Equal(count), "machines, check the quota of the account if they do not come")
}

// NewestNodeImage returns the newest Amazon Linux release for the Kubernetes
// version of the cluster.
func (f *Framework) NewestNodeImage(ctx context.Context) string {
	GinkgoHelper()
	version := f.AWS(ctx, "eks", "describe-cluster", "--name", f.CloudCluster, "--query", "cluster.version")
	return f.AWS(ctx, "ssm", "get-parameter", "--name", "/aws/service/eks/optimized-ami/"+version+"/amazon-linux-2023/x86_64/standard/recommended/release_version", "--query", "Parameter.Value")
}

// RetireNode shuts down the machine of a drained node and makes its group
// smaller. On kind, the node only takes Pods again.
func (f *Framework) RetireNode(ctx context.Context, node string) {
	GinkgoHelper()
	if f.Provider == ProviderKind {
		_, err := f.Kubectl(ctx, "uncordon", node)
		Expect(err).NotTo(HaveOccurred())
		return
	}
	f.AWS(ctx, "autoscaling", "terminate-instance-in-auto-scaling-group", "--instance-id", f.instance(ctx, node), "--should-decrement-desired-capacity")
}

// KillNode takes a machine away without a shutdown, as a broken one disappears.
// A cloud replaces it. On kind, the same node comes back after a minute.
func (f *Framework) KillNode(ctx context.Context, node string) {
	GinkgoHelper()
	if f.Provider == ProviderKind {
		_, err := Run(ctx, "", "docker", "kill", node)
		Expect(err).NotTo(HaveOccurred())
		restart := time.AfterFunc(time.Minute, func() { _, _ = Run(context.Background(), "", "docker", "start", node) })
		DeferCleanup(func(ctx context.Context) error {
			restart.Stop()
			_, err := Run(ctx, "", "docker", "start", node)
			return err
		})
		return
	}
	f.AWS(ctx, "ec2", "terminate-instances", "--instance-ids", f.instance(ctx, node), "--skip-os-shutdown")
}

// OnNode runs a shell script as root on a node, with all of its processes in sight. It fails if the script does.
func (f *Framework) OnNode(ctx context.Context, node, script string) string {
	GinkgoHelper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "on-node-", Namespace: f.toolsNamespace()},
		Spec: corev1.PodSpec{
			NodeName: node, HostPID: true, RestartPolicy: corev1.RestartPolicyNever,
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name: "shell", Image: f.Image("fe", f.DorisVersion), Command: []string{"sh", "-c", script},
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true), RunAsUser: ptr.To[int64](0)},
			}},
		},
	}
	Expect(f.Client.Create(ctx, pod)).To(Succeed())
	Eventually(ctx, func() (corev1.PodPhase, error) {
		err := f.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod)
		return pod.Status.Phase, err
	}).WithTimeout(5 * time.Minute).WithPolling(200 * time.Millisecond).Should(BeElementOf(corev1.PodSucceeded, corev1.PodFailed))
	out, err := f.Kubectl(ctx, "-n", pod.Namespace, "logs", pod.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(pod.Status.Phase).To(Equal(corev1.PodSucceeded), out)
	Expect(f.Client.Delete(ctx, pod)).To(Succeed())
	return out
}

// HoldMachines stops the cloud from starting machines for the node group, as if it had none left. It goes back to normal
// with the returned function, and in any case at the end of the test.
func (f *Framework) HoldMachines(ctx context.Context) func(context.Context) {
	GinkgoHelper()
	group := f.AWS(ctx, "eks", "describe-nodegroup", "--cluster-name", f.CloudCluster, "--nodegroup-name", f.NodeGroup, "--query", "nodegroup.resources.autoScalingGroups[0].name")
	resume := func(ctx context.Context) {
		GinkgoHelper()
		f.AWS(ctx, "autoscaling", "resume-processes", "--auto-scaling-group-name", group, "--scaling-processes", "Launch")
	}
	DeferCleanup(func(ctx SpecContext) { resume(ctx) }, NodeTimeout(time.Minute))
	f.AWS(ctx, "autoscaling", "suspend-processes", "--auto-scaling-group-name", group, "--scaling-processes", "Launch")
	return resume
}

// NodesIn returns the nodes of the databases in an availability zone.
func (f *Framework) NodesIn(ctx context.Context, zone string) []string {
	GinkgoHelper()
	nodes := &corev1.NodeList{}
	Expect(f.Client.List(ctx, nodes, client.MatchingLabels{"doris-rt/pool": f.NodePool, corev1.LabelTopologyZone: zone})).To(Succeed())
	var names []string
	for _, node := range nodes.Items {
		names = append(names, node.Name)
	}
	return names
}

// PodsByZone returns the Pods of a StatefulSet by the availability zone that they run in.
func (f *Framework) PodsByZone(ctx context.Context, namespace, set string) map[string][]string {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(f.Client.List(ctx, pods, client.InNamespace(namespace))).To(Succeed())
	zones := map[string][]string{}
	for _, pod := range pods.Items {
		if ordinal.ReplaceAllString(pod.Name, "") == set && pod.Spec.NodeName != "" {
			zone := f.Node(ctx, &pod).Labels[corev1.LabelTopologyZone]
			zones[zone] = append(zones[zone], pod.Name)
		}
	}
	return zones
}

// PodsOn returns the Pods of a node that belong to the namespaces or to FoundationDB, as namespace/name.
func (f *Framework) PodsOn(ctx context.Context, node string, namespaces ...string) []string {
	GinkgoHelper()
	pods := &corev1.PodList{}
	Expect(f.Client.List(ctx, pods)).To(Succeed())
	var names []string
	for _, pod := range pods.Items {
		database := pod.Labels[processClassLabel] != ""
		if pod.Spec.NodeName == node && !shortLived(&pod) && (database || slices.Contains(namespaces, pod.Namespace)) {
			names = append(names, pod.Namespace+"/"+pod.Name)
		}
	}
	slices.Sort(names)
	return names
}

// Waiting tells for each Pod of the namespaces without a node why the scheduler has found none.
func (f *Framework) Waiting(ctx context.Context, namespaces ...string) (map[string]string, error) {
	reasons := map[string]string{}
	for _, namespace := range namespaces {
		pods := &corev1.PodList{}
		if err := f.Client.List(ctx, pods, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
		for _, pod := range pods.Items {
			for _, state := range pod.Status.Conditions {
				if state.Type == corev1.PodScheduled && state.Status == corev1.ConditionFalse && !shortLived(&pod) {
					reasons[namespace+"/"+pod.Name] = state.Message
				}
			}
		}
	}
	return reasons, nil
}

// PodOnSpot returns a Pod of a compute group of the clusters that runs on a Spot machine, or nil.
func (f *Framework) PodOnSpot(ctx context.Context, targets ...Target) *corev1.Pod {
	GinkgoHelper()
	for _, t := range targets {
		pods := &corev1.PodList{}
		Expect(f.Client.List(ctx, pods, client.InNamespace(t.Namespace), client.HasLabels{ComputeGroupLabel})).To(Succeed())
		for _, pod := range pods.Items {
			if pod.Spec.NodeName != "" && f.Node(ctx, &pod).Labels["karpenter.sh/capacity-type"] == "spot" {
				return &pod
			}
		}
	}
	return nil
}

// ReclaimSpot has AWS take back the Spot machine of a node, with the usual notice two minutes before. AWS Fault Injection
// Service does it with the role that SPOT_INTERRUPTION_ROLE names.
func (f *Framework) ReclaimSpot(ctx context.Context, node string) {
	GinkgoHelper()
	account := strings.Split(f.SpotRole, ":")
	Expect(len(account)).To(BeNumerically(">", 4), "SPOT_INTERRUPTION_ROLE has to be the ARN of a role")
	template, err := json.Marshal(map[string]any{
		"description":    "release tests of the Doris Operator: take back one Spot machine",
		"roleArn":        f.SpotRole,
		"stopConditions": []any{map[string]string{"source": "none"}},
		"targets": map[string]any{"machine": map[string]any{
			"resourceType": "aws:ec2:spot-instance", "selectionMode": "ALL",
			"resourceArns": []string{fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", f.Region, account[4], f.instance(ctx, node))},
		}},
		"actions": map[string]any{"interrupt": map[string]any{
			"actionId": "aws:ec2:send-spot-instance-interruptions", "parameters": map[string]string{"durationBeforeInterruption": "PT2M"},
			"targets": map[string]string{"SpotInstances": "machine"},
		}},
		"tags": map[string]string{"doris-rt": f.CloudCluster},
	})
	Expect(err).NotTo(HaveOccurred())
	id := f.AWS(ctx, "fis", "create-experiment-template", "--cli-input-json", string(template), "--query", "experimentTemplate.id")
	DeferCleanup(func(ctx SpecContext) {
		f.AWS(ctx, "fis", "delete-experiment-template", "--id", id)
	}, NodeTimeout(time.Minute))
	f.AWS(ctx, "fis", "start-experiment", "--experiment-template-id", id, "--query", "experiment.state.status")
}

// ProtectPods creates a PodDisruptionBudget for every component with two or more Pods, as an administrator does before
// maintenance, because the Operator creates none. So at most one Pod of each is away while the machines are replaced. It
// also protects FoundationDB. The budgets go away at the end of the test.
func (f *Framework) ProtectPods(ctx context.Context, targets ...Target) {
	GinkgoHelper()
	protect := func(namespace, name string, spec policyv1.PodDisruptionBudgetSpec) {
		GinkgoHelper()
		budget := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "release-e2e-" + name}, Spec: spec}
		Expect(client.IgnoreAlreadyExists(f.Client.Create(ctx, budget))).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(f.Client.Delete(ctx, budget)) })
		Eventually(ctx, func() (int32, error) {
			err := f.Client.Get(ctx, client.ObjectKeyFromObject(budget), budget)
			return budget.Status.DisruptionsAllowed, err
		}).WithTimeout(time.Minute).WithPolling(poll).Should(Equal(int32(1)), "a budget of 0 would block the maintenance: %s", budget.Name)
	}
	for _, t := range targets {
		sets := &appsv1.StatefulSetList{}
		Expect(f.Client.List(ctx, sets, client.InNamespace(t.Namespace))).To(Succeed())
		for _, set := range sets.Items {
			if strings.HasPrefix(set.Name, t.Name+"-") && ptr.Deref(set.Spec.Replicas, 1) > 1 {
				protect(t.Namespace, set.Name, policyv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1)), Selector: set.Spec.Selector})
			}
		}
	}
	// No StatefulSet owns the Pods of FoundationDB. Then Kubernetes only accepts the number of Pods that have to stay.
	pods, groups := &corev1.PodList{}, map[types.NamespacedName]int{}
	Expect(f.Client.List(ctx, pods, client.HasLabels{databaseLabel, processClassLabel})).To(Succeed())
	for _, pod := range pods.Items {
		groups[types.NamespacedName{Namespace: pod.Namespace, Name: pod.Labels[databaseLabel] + "/" + pod.Labels[processClassLabel]}]++
	}
	for group, count := range groups {
		if count < 2 {
			continue
		}
		database, class, _ := strings.Cut(group.Name, "/")
		protect(group.Namespace, database+"-"+class, policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(int32(count - 1))),
			Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{databaseLabel: database, processClassLabel: class}},
		})
	}
}

// Burn keeps CPU cores of a container busy until the returned function is called
// or the time is over.
func (f *Framework) Burn(ctx context.Context, namespace, pod, container string, cores int, limit time.Duration) func(context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "-n", namespace, "exec", pod, "-c", container, "--", "bash", "-c",
		fmt.Sprintf("for i in $(seq %d); do nohup timeout %d bash -c 'while :; do :; done' > /dev/null 2>&1 & done", cores, int(limit.Seconds())))
	Expect(err).NotTo(HaveOccurred())
	return func(ctx context.Context) {
		GinkgoHelper()
		// Each timeout process ends its own loop. Killing the loops too would fail for one that is gone already.
		_, err := f.Kubectl(ctx, "-n", namespace, "exec", pod, "-c", container, "--", "bash", "-c", "ps -eo pid,args | awk '/[t]imeout [0-9]+ bash -c while :; do :; done/ {print $1}' | xargs -r kill")
		Expect(err).NotTo(HaveOccurred())
	}
}

// GroupCPU measures on the node how many cores the workload groups of a BE use.
// Doris has a cgroup for each group, named by the ID of the group.
func (f *Framework) GroupCPU(ctx context.Context, pod *corev1.Pod) map[string]float64 {
	GinkgoHelper()
	name := "cpu-of-" + pod.Name
	f.ApplyManifest(ctx, "node-cpu.yaml", map[string]string{"NAMESPACE": f.toolsNamespace(), "NAME": name, "NODE": pod.Spec.NodeName, "POD_UID": strings.ReplaceAll(string(pod.UID), "-", "_")})
	_, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "wait", "pod/"+name, "--for=jsonpath={.status.phase}=Succeeded", "--timeout=2m")
	Expect(err).NotTo(HaveOccurred())
	out, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "logs", name)
	Expect(err).NotTo(HaveOccurred())
	_, err = f.Kubectl(ctx, "-n", f.toolsNamespace(), "delete", "pod", name, "--wait=false")
	Expect(err).NotTo(HaveOccurred())
	usage := map[string]float64{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			cores, err := strconv.ParseFloat(fields[1], 64)
			Expect(err).NotTo(HaveOccurred(), line)
			usage[fields[0]] = cores
		}
	}
	return usage
}

// InitSeconds returns how long the init containers of a Pod ran.
func InitSeconds(pod *corev1.Pod) map[string]int {
	seconds := map[string]int{}
	for _, status := range pod.Status.InitContainerStatuses {
		if end := status.State.Terminated; end != nil {
			seconds[status.Name] = int(end.FinishedAt.Sub(end.StartedAt.Time).Seconds())
		}
	}
	return seconds
}
