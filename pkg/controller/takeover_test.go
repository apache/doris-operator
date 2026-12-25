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
	"os"
	"path/filepath"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appsv1 "k8s.io/api/apps/v1"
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
// every member that is already running.
//
// Each file in testdata/takeover/<release> holds one cluster as that release
// left it in a Kubernetes 1.26 API server, one JSON object per line: its
// ConfigMaps, the custom resource with the changes the Operator made to it, and
// its StatefulSets. The files are exported from the API server without the
// fields that it assigns, such as the uid. Do not write them by hand. The
// templates contain the namespace, so the file name is the namespace.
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
	api := interceptor.NewClient(direct, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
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
			takeOver(t, api, restoreCluster(t, api, file, name))
		})
	}
}

func takeOver(t *testing.T, api client.Client, cluster client.Object) {
	ctx := context.Background()
	recorder := record.NewFakeRecorder(1000)
	var reconciler reconcile.Reconciler
	if _, ok := cluster.(*dorisv1.DorisCluster); ok {
		reconciler = &DorisClusterReconciler{Client: api, Recorder: recorder, Scs: map[string]sc.SubController{
			feControllerName: fe.New(api, recorder), beControllerName: be.New(api, recorder),
			cnControllerName: cn.New(api, recorder), brokerControllerName: broker.New(api, recorder)}}
	} else {
		base := sc.DisaggregatedSubDefaultController{K8sclient: api, APIReader: api, K8srecorder: recorder}
		reconciler = &DisaggregatedClusterReconciler{Client: api, Recorder: recorder, Scs: map[string]sc.DisaggregatedSubController{
			"ms": &metaservice.DisaggregatedMSController{DisaggregatedSubDefaultController: base},
			"fe": &disaggregated_fe.DisaggregatedFEController{DisaggregatedSubDefaultController: base},
			"be": &computegroups.DisaggregatedComputeGroupsController{DisaggregatedSubDefaultController: base}}}
	}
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
	reconcileCluster := func() {
		t.Helper()
		for i := 0; i < 4; i++ {
			// The test API server runs no StatefulSet controller.
			for _, st := range statefulSets() {
				replicas := *st.Spec.Replicas
				st.Status.ObservedGeneration = st.Generation
				st.Status.Replicas, st.Status.ReadyReplicas, st.Status.AvailableReplicas = replicas, replicas, replicas
				st.Status.CurrentReplicas, st.Status.UpdatedReplicas = replicas, replicas
				if err := api.Status().Update(ctx, st); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := api.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(*clusterConditions(cluster), condition.Reconciled); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("the cluster is not reconciled: %+v", c)
		}
	}
	before := statefulSets()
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
			if *st.Spec.Replicas != *old.Spec.Replicas+added {
				t.Errorf("%s changed the replicas of %s from %d to %d", step, name, *old.Spec.Replicas, *st.Spec.Replicas)
			}
		}
		if len(after) != len(before) {
			t.Errorf("%s left %d StatefulSets, want %d", step, len(after), len(before))
		}
	}

	reconcileCluster()
	check("the upgrade", 0)

	for _, obj := range scaleOut(cluster, statefulSets()) {
		if err := api.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	reconcileCluster()
	check("the first scale-out", 1)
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
			obj.OwnerReferences[0].UID = cluster.GetUID()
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
