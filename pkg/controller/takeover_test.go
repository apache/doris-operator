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

package controller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/diff"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestTakeoverKeepsRunningPods upgrades the Operator under clusters of an
// earlier release. Nothing in the clusters changes, so neither the upgrade nor
// the first scale-out after it may change a Pod template, which would restart
// every member that is already running. The exception is a StatefulSet that
// still runs settings which were removed from the cluster: the upgrade drops
// them in one rollout. A rollout that an administrator halted with a partition
// or OnDelete stays halted. The next change of a component then brings its Pod
// template up to date in one step.
//
// Each file in testdata/takeover/<release> holds one cluster as that release
// left it in a Kubernetes 1.26 API server, one JSON object per line: its
// ConfigMaps, the custom resource with the changes the Operator made to it, its
// StatefulSets and, in some files, its Services and autoscaler. The files are
// exported from the API server without the fields that it assigns, such as the
// uid. Do not write them by hand. The templates contain the namespace, so the
// file name is the namespace.
func TestTakeoverKeepsRunningPods(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, dorisv1.AddToScheme, dv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	direct, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	// The manager's cache sets the kind of the objects that it returns.
	writes := 0
	api := interceptor.NewClient(direct, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*appsv1.StatefulSet); ok {
			writes++
		}
		return c.Patch(ctx, obj, patch, opts...)
	}, Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if kinds, _, err := scheme.ObjectKinds(obj); err == nil {
			obj.GetObjectKind().SetGroupVersionKind(kinds[0])
		}
		return nil
	}})
	files, err := filepath.Glob(filepath.Join("testdata", "takeover", "*", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no clusters of earlier releases: %v", err)
	}
	for _, file := range files {
		release := filepath.Base(filepath.Dir(file))
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(release+"/"+name, func(t *testing.T) {
			cluster := restoreCluster(t, api, file, name)
			if name == "dcr-dropped" {
				takeOverDroppedComponents(t, api, cluster.(*dorisv1.DorisCluster))
				return
			}
			takeOver(t, api, cluster, &writes)
		})
	}
}

// takeoverReminders lists what the Operator tells about these clusters.
var takeoverReminders = map[string][]string{
	"dcr-init":     {"InitImageChangePending d-cn", "InitImageChangePending d-fe"},
	"dcr-nonroot":  {"WorkloadGroupPending d-be"},
	"dcr-diskless": {"PodSettingsKept d-be", "PodSettingsKept d-fe"},
	"dcr-grace":    {"PodSettingsKept d-be"},
	"dcr-paused":   {"RolloutPaused d-be", "RolloutPaused d-broker", "RolloutPaused d-cn", "RolloutPaused d-fe"},
	"ddc":          {"InitImageChangePending d-ms", "WorkloadGroupPending d-limit"},
	"ddc-diskless": {"PodSettingsKept d-fe"},
	"ddc-grace":    {"PodSettingsKept d-w120", "PodSettingsKept d-w600", "ShutdownWaitUnknown d-variable"},
	"ddc-paused":   {"RolloutPaused d-cg1", "RolloutPaused d-fe", "RolloutPaused d-ms"},
}

// takeoverRollouts lists the StatefulSets that still run settings which were
// removed from the cluster. The upgrade replaces their Pods once. A restart of
// an FE, BE or CN without a persistent volume would lose its data, so the -diskless
// clusters keep the settings of these components until the next change.
var takeoverRollouts = map[string][]string{
	"dcr-diskless": {"d-broker"},
	"dcr-removed":  {"d-be", "d-broker", "d-fe"},
	"ddc-diskless": {"d-cg1", "d-ms"},
	"ddc-removed":  {"d-cg1", "d-fe", "d-ms"},
}

func takeoverReconciler(api client.Client, recorder record.EventRecorder, cluster client.Object) reconcile.Reconciler {
	if _, ok := cluster.(*dorisv1.DorisCluster); ok {
		return &DorisClusterReconciler{Client: api, Recorder: recorder, Scs: map[string]sc.SubController{
			feControllerName: fe.New(api, recorder), beControllerName: be.New(api, recorder),
			cnControllerName: cn.New(api, recorder), brokerControllerName: broker.New(api, recorder)}}
	}
	base := sc.DisaggregatedSubDefaultController{K8sclient: api, APIReader: api, K8srecorder: recorder}
	return &DisaggregatedClusterReconciler{Client: api, Recorder: recorder, Scs: map[string]sc.DisaggregatedSubController{
		"ms": &metaservice.DisaggregatedMSController{DisaggregatedSubDefaultController: base},
		"fe": &disaggregated_fe.DisaggregatedFEController{DisaggregatedSubDefaultController: base},
		"be": &computegroups.DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: base}}}
}

// takeOverDroppedComponents upgrades a cluster whose feSpec and cnSpec were
// removed while an earlier release, which ignored that, managed it. The cluster
// definition decides: the upgrade deletes both components and says so.
func takeOverDroppedComponents(t *testing.T, api client.Client, cluster *dorisv1.DorisCluster) {
	ctx := context.Background()
	recorder := record.NewFakeRecorder(1000)
	reconciler := takeoverReconciler(api, recorder, cluster)
	inNamespace := client.InNamespace(cluster.Namespace)
	templates := map[string]corev1.PodTemplateSpec{}
	var statefulSets appsv1.StatefulSetList
	if err := api.List(ctx, &statefulSets, inNamespace); err != nil {
		t.Fatal(err)
	}
	for _, st := range statefulSets.Items {
		templates[st.Name] = st.Spec.Template
	}
	for i := 0; i < 3; i++ {
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
			t.Fatal(err)
		}
		// The endpoints controller does not run here.
		if err := api.Delete(ctx, &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: "d-fe-service", Namespace: cluster.Namespace}}); client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
	}
	var left []string
	if err := api.List(ctx, &statefulSets, inNamespace); err != nil {
		t.Fatal(err)
	}
	for _, st := range statefulSets.Items {
		left = append(left, st.Name)
		if !equality.Semantic.DeepEqual(templates[st.Name], st.Spec.Template) {
			t.Errorf("the upgrade changed the Pod template of %s", st.Name)
		}
	}
	var services corev1.ServiceList
	var scalers autoscalingv2.HorizontalPodAutoscalerList
	if err := errors.Join(api.List(ctx, &services, inNamespace), api.List(ctx, &scalers, inNamespace)); err != nil {
		t.Fatal(err)
	}
	for _, service := range services.Items {
		left = append(left, service.Name)
	}
	for _, scaler := range scalers.Items {
		left = append(left, scaler.Name)
	}
	if want := []string{"d-be", "d-broker", "d-be-internal", "d-be-service", "d-broker-internal"}; !slices.Equal(left, want) {
		t.Errorf("the upgrade left %q, want %q", left, want)
	}
	removed := map[string]int{}
	for len(recorder.Events) != 0 {
		event := <-recorder.Events
		for name, section := range map[string]string{"d-fe": "feSpec", "d-cn": "cnSpec"} {
			if strings.HasPrefix(event, "Warning ComponentRemoved") && strings.Contains(event, name) && strings.Contains(event, section) {
				removed[name]++
			}
		}
	}
	if removed["d-fe"] != 1 || removed["d-cn"] != 1 {
		t.Errorf("events about the removed components: %v, want one for each", removed)
	}
	if err := api.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
		t.Fatal(err)
	}
	// The BE and the broker cannot run without an FE.
	c := meta.FindStatusCondition(cluster.Status.Conditions, condition.Reconciled)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(c.Message, "feSpec") || !strings.Contains(c.Message, "feAddress") {
		t.Errorf("the status does not explain the missing FE: %+v", c)
	}
}

func takeOver(t *testing.T, api client.Client, cluster client.Object, writes *int) {
	ctx := context.Background()
	recorder := record.NewFakeRecorder(1000)
	reconciler := takeoverReconciler(api, recorder, cluster)
	statefulSets := func() map[string]*appsv1.StatefulSet {
		t.Helper()
		var list appsv1.StatefulSetList
		if err := api.List(ctx, &list, client.InNamespace(cluster.GetNamespace())); err != nil {
			t.Fatal(err)
		}
		found := map[string]*appsv1.StatefulSet{}
		for i := range list.Items {
			found[list.Items[i].Name] = &list.Items[i]
		}
		return found
	}
	before := statefulSets()
	sameTemplate := func(st *appsv1.StatefulSet) bool {
		return equality.Semantic.DeepEqual(before[st.Name].Spec.Template, st.Spec.Template)
	}
	halted := func(st *appsv1.StatefulSet) bool {
		status := before[st.Name].Status
		return status.UpdatedReplicas < status.Replicas && sameTemplate(st)
	}
	// rollouts counts the changes of each Pod template.
	rollouts := map[string]int{}
	reconcileCluster := func() {
		t.Helper()
		for i := 0; i < 4; i++ {
			// The test API server runs no StatefulSet controller.
			last := statefulSets()
			for _, st := range last {
				replicas := *st.Spec.Replicas
				st.Status.ObservedGeneration = st.Generation
				st.Status.Replicas, st.Status.ReadyReplicas, st.Status.AvailableReplicas = replicas, replicas, replicas
				if !sameTemplate(st) {
					st.Status.UpdateRevision = st.Name + "-next"
				}
				if !halted(st) {
					st.Status.CurrentReplicas, st.Status.UpdatedReplicas = replicas, replicas
					st.Status.CurrentRevision = st.Status.UpdateRevision
				}
				if err := api.Status().Update(ctx, st); err != nil {
					t.Fatal(err)
				}
			}
			*writes = 0
			if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
				t.Fatal(err)
			}
			for name, st := range statefulSets() {
				if last[name] != nil && !equality.Semantic.DeepEqual(last[name].Spec.Template, st.Spec.Template) {
					rollouts[name]++
				}
			}
		}
		if *writes != 0 {
			t.Errorf("the Operator still writes %d StatefulSets after four rounds", *writes)
		}
		if err := api.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(*clusterConditions(cluster), condition.Reconciled); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("the cluster is not reconciled: %+v", c)
		}
	}
	check := func(step string, added int32) {
		t.Helper()
		after := statefulSets()
		for name, old := range before {
			st := after[name]
			if st == nil || st.UID != old.UID {
				t.Errorf("%s replaced StatefulSet %s", step, name)
				continue
			}
			if !equality.Semantic.DeepEqual(old.Spec.Template, st.Spec.Template) {
				t.Errorf("%s changed the Pod template of %s, which restarts its running Pods:\n%s", step, name, diff.ObjectReflectDiff(old.Spec.Template, st.Spec.Template))
			}
			if halted(old) {
				if !equality.Semantic.DeepEqual(old.Spec.UpdateStrategy, st.Spec.UpdateStrategy) {
					t.Errorf("%s changed the update strategy of %s from %v to %v, which resumes its halted rollout", step, name, old.Spec.UpdateStrategy, st.Spec.UpdateStrategy)
				}
			} else if partition(st) != 0 {
				t.Errorf("%s left partition %d on %s", step, partition(st), name)
			}
			if *st.Spec.Replicas != *old.Spec.Replicas+added {
				t.Errorf("%s changed the replicas of %s from %d to %d", step, name, *old.Spec.Replicas, *st.Spec.Replicas)
			}
		}
		if len(after) != len(before) {
			t.Errorf("%s left %d StatefulSets, want %d", step, len(after), len(before))
		}
	}

	reconcileCluster()
	after := statefulSets()
	var updated []string
	for name, times := range rollouts {
		if times != 1 {
			t.Errorf("the upgrade rewrote the Pod template of %s %d times, want 1", name, times)
		}
		updated = append(updated, name)
		checkLeftovers(t, after[name])
		before[name].Spec.Template = after[name].Spec.Template
	}
	slices.Sort(updated)
	if want := takeoverRollouts[cluster.GetNamespace()]; !slices.Equal(updated, want) {
		t.Errorf("the upgrade changed the Pod templates of %q, want %q", updated, want)
	}
	check("the upgrade", 0)
	checkOwners(t, api, cluster)
	var reminders []string
	for len(recorder.Events) != 0 {
		words := strings.Fields(<-recorder.Events)
		if reason := words[1]; words[0] == corev1.EventTypeWarning && (strings.HasSuffix(reason, "Pending") || strings.HasSuffix(reason, "Kept") || strings.HasSuffix(reason, "Paused") || strings.HasSuffix(reason, "Unknown")) {
			reminders = append(reminders, reason+" "+words[2])
		}
	}
	slices.Sort(reminders)
	if got, want := slices.Compact(reminders), takeoverReminders[cluster.GetNamespace()]; !slices.Equal(got, want) {
		t.Errorf("the Operator reminds of %q, want %q", got, want)
	}

	for _, obj := range scaleOut(cluster, statefulSets()) {
		if err := api.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	reconcileCluster()
	check("the first scale-out", 1)

	clear(rollouts)
	changeEnvironment(cluster)
	if err := api.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	reconcileCluster()
	for name, st := range statefulSets() {
		if rollouts[name] != 1 {
			t.Errorf("the next change rewrote the Pod template of %s %d times, want 1", name, rollouts[name])
		}
		if partition(st) != 0 {
			t.Errorf("the next change left partition %d on %s", partition(st), name)
		}
		pod := st.Spec.Template.Spec
		if main := pod.Containers[0].Name; (main == "be" || main == "cn" || main == "compute") && ptr.Deref(pod.TerminationGracePeriodSeconds, 0) < 200 {
			t.Errorf("the next change left %s only %d seconds to stop", name, ptr.Deref(pod.TerminationGracePeriodSeconds, 0))
		}
		if probe := pod.Containers[0].ReadinessProbe; probe != nil && probe.Exec != nil {
			for _, argument := range probe.Exec.Command {
				if argument != strings.TrimSpace(argument) {
					t.Errorf("the next change left spaces around %q in the readiness probe of %s", argument, name)
				}
			}
		}
		if namespace := cluster.GetNamespace(); strings.HasSuffix(namespace, "-removed") || strings.HasSuffix(namespace, "-diskless") {
			checkLeftovers(t, st)
		}
	}
}

// checkLeftovers fails if st still has settings that the cluster declared for a
// while.
func checkLeftovers(t *testing.T, st *appsv1.StatefulSet) {
	t.Helper()
	leftovers := *st.Spec.Template.Spec.DeepCopy()
	leftovers.Containers, leftovers.Volumes, leftovers.TerminationGracePeriodSeconds = nil, nil, nil
	if inits := leftovers.InitContainers; len(inits) == 1 && inits[0].Name == resource.DefaultSystemInitContainerName {
		leftovers.InitContainers = nil
	}
	if leftovers.Affinity != nil && leftovers.Affinity.PodAntiAffinity != nil {
		leftovers.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = nil
	}
	want := corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways, DNSPolicy: corev1.DNSClusterFirst, SchedulerName: corev1.DefaultSchedulerName,
		SecurityContext: &corev1.PodSecurityContext{}, Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}}
	if !equality.Semantic.DeepEqual(leftovers, want) {
		t.Errorf("%s still has settings that the cluster no longer declares:\n%s", st.Name, diff.ObjectReflectDiff(want, leftovers))
	}
}

// checkOwners fails if an object of the cluster has another owner or none.
func checkOwners(t *testing.T, api client.Client, cluster client.Object) {
	t.Helper()
	for _, list := range []client.ObjectList{&appsv1.StatefulSetList{}, &corev1.ServiceList{}, &autoscalingv2.HorizontalPodAutoscalerList{}} {
		if err := api.List(context.Background(), list, client.InNamespace(cluster.GetNamespace())); err != nil {
			t.Fatal(err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if refs := obj.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != cluster.GetUID() || refs[0].Name != cluster.GetName() {
				t.Errorf("%T %s has the owners %+v", obj, obj.GetName(), refs)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func partition(st *appsv1.StatefulSet) int32 {
	if update := st.Spec.UpdateStrategy.RollingUpdate; update != nil {
		return ptr.Deref(update.Partition, 0)
	}
	return 0
}

// changeEnvironment makes a change to every component that replaces its Pods.
func changeEnvironment(cluster client.Object) {
	env := corev1.EnvVar{Name: "NEXT_CHANGE", Value: "1"}
	switch cluster := cluster.(type) {
	case *dorisv1.DorisCluster:
		cluster.Spec.FeSpec.EnvVars = append(cluster.Spec.FeSpec.EnvVars, env)
		cluster.Spec.BeSpec.EnvVars = append(cluster.Spec.BeSpec.EnvVars, env)
		if cn := cluster.Spec.CnSpec; cn != nil {
			cn.EnvVars = append(cn.EnvVars, env)
		}
		if broker := cluster.Spec.BrokerSpec; broker != nil {
			broker.EnvVars = append(broker.EnvVars, env)
		}
	case *dv1.DorisDisaggregatedCluster:
		cluster.Spec.MetaService.EnvVars = append(cluster.Spec.MetaService.EnvVars, env)
		cluster.Spec.FeSpec.EnvVars = append(cluster.Spec.FeSpec.EnvVars, env)
		for i := range cluster.Spec.ComputeGroups {
			group := &cluster.Spec.ComputeGroups[i]
			group.EnvVars = append(group.EnvVars, env)
		}
	}
}

// scaleOut adds one member to every component and returns the changed objects.
func scaleOut(cluster client.Object, live map[string]*appsv1.StatefulSet) []client.Object {
	changed := []client.Object{cluster}
	next := func(name string) *int32 { return ptr.To(*live[name].Spec.Replicas + 1) }
	switch cluster := cluster.(type) {
	case *dorisv1.DorisCluster:
		cluster.Spec.FeSpec.Replicas = next("d-fe")
		cluster.Spec.BeSpec.Replicas = next("d-be")
		if cn := cluster.Spec.CnSpec; cn != nil && cn.AutoScalingPolicy != nil {
			// The HorizontalPodAutoscaler scales the StatefulSet.
			live["d-cn"].Spec.Replicas = next("d-cn")
			changed = append(changed, live["d-cn"])
		} else if cn != nil {
			cn.Replicas = next("d-cn")
		}
		if cluster.Spec.BrokerSpec != nil {
			cluster.Spec.BrokerSpec.Replicas = next("d-broker")
		}
	case *dv1.DorisDisaggregatedCluster:
		cluster.Spec.MetaService.Replicas = next("d-ms")
		cluster.Spec.FeSpec.Replicas = next("d-fe")
		for i := range cluster.Spec.ComputeGroups {
			group := &cluster.Spec.ComputeGroups[i]
			group.Replicas = next("d-" + group.UniqueId)
		}
	}
	return changed
}

func clusterConditions(cluster client.Object) *[]metav1.Condition {
	if dcr, ok := cluster.(*dorisv1.DorisCluster); ok {
		return &dcr.Status.Conditions
	}
	return &cluster.(*dv1.DorisDisaggregatedCluster).Status.Conditions
}

// restoreCluster creates the objects of an exported cluster and returns its
// custom resource.
func restoreCluster(t *testing.T, api client.Client, file, namespace string) client.Object {
	t.Helper()
	ctx := context.Background()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	var cluster client.Object
	create := func(obj client.Object, status func()) {
		t.Helper()
		obj.SetNamespace(namespace)
		if err := api.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if status == nil {
			return
		}
		status()
		if err := api.Status().Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	decoder := serializer.NewCodecFactory(api.Scheme()).UniversalDeserializer()
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, len(raw)+1)
	for lines.Scan() {
		decoded, _, err := decoder.Decode(lines.Bytes(), nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if child := decoded.(client.Object); len(child.GetOwnerReferences()) != 0 {
			owner := child.GetOwnerReferences()[0]
			owner.UID = cluster.GetUID()
			child.SetOwnerReferences([]metav1.OwnerReference{owner})
		}
		switch obj := decoded.(type) {
		case *dorisv1.DorisCluster:
			status := obj.Status
			create(obj, func() { obj.Status = status })
			cluster = obj
		case *dv1.DorisDisaggregatedCluster:
			status := obj.Status
			create(obj, func() { obj.Status = status })
			cluster = obj
		case *appsv1.StatefulSet:
			status := obj.Status
			create(obj, func() {
				obj.Status = status
				obj.Status.ObservedGeneration = obj.Generation
			})
		default:
			create(decoded.(client.Object), nil)
		}
	}
	if cluster == nil {
		t.Fatalf("%s holds no cluster", file)
	}
	// The components wait for a ready address of the Services they depend on.
	services := []string{"d-ms", "d-fe"}
	if _, ok := cluster.(*dorisv1.DorisCluster); ok {
		services = []string{"d-fe-service"}
	}
	for _, name := range services {
		create(&corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: name},
			Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "192.0.2.1"}}, Ports: []corev1.EndpointPort{{Port: 9030}}}}}, nil)
	}
	return cluster
}
