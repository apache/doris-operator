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
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// The FE Pod becomes ready before its Service has an address. No other
// events follow the address update. Without the Service labels, the watch
// cannot map the update to the cluster and the wait must retry on its own.
func TestBECreatedWhenFEEndpointsBecomeReadyAfterFEPod(t *testing.T) {
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{dorisv1.AddToScheme, appsv1.AddToScheme, autoscalingv2.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	direct, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager, err := ctrl.NewManager(config, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0"})
	if err != nil {
		t.Fatal(err)
	}
	(&DorisClusterReconciler{}).Init(manager, &Options{})
	stopped := make(chan error, 1)
	go func() { stopped <- manager.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("manager did not stop")
		}
	})

	for _, tc := range []struct {
		name           string
		labelEndpoints bool
		createdWithin  time.Duration
	}{
		{name: "watch on labelled FE endpoints", labelEndpoints: true, createdWithin: time.Second},
		{name: "retry while waiting for FE", labelEndpoints: false, createdWithin: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "fe-endpoints-"}}
			if err := direct.Create(ctx, namespace); err != nil {
				t.Fatal(err)
			}
			// An explicit identity skips the image identity probe, which needs a kubelet to run its Pod.
			identity := &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(1000)), RunAsGroup: ptr.To(int64(1000))}
			base := func(image string) dorisv1.BaseSpec {
				return dorisv1.BaseSpec{Replicas: ptr.To(int32(1)), Image: image, SecurityContext: identity}
			}
			cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: namespace.Name}, Spec: dorisv1.DorisClusterSpec{
				FeSpec:     &dorisv1.FeSpec{BaseSpec: base("doris:fe")},
				BeSpec:     &dorisv1.BeSpec{BaseSpec: base("doris:be")},
				CnSpec:     &dorisv1.CnSpec{BaseSpec: base("doris:cn")},
				BrokerSpec: &dorisv1.BrokerSpec{BaseSpec: base("doris:broker")},
			}}
			if err := direct.Create(ctx, cluster); err != nil {
				t.Fatal(err)
			}

			feStatefulSet := &appsv1.StatefulSet{}
			eventually(t, 30*time.Second, "FE StatefulSet created", func() bool {
				return direct.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: dorisv1.GenerateComponentStatefulSetName(cluster, dorisv1.Component_FE)}, feStatefulSet) == nil
			})
			feService := &corev1.Service{}
			feServiceName := dorisv1.GenerateExternalServiceName(cluster, dorisv1.Component_FE)
			eventually(t, 10*time.Second, "FE service created", func() bool {
				return direct.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: feServiceName}, feService) == nil
			})
			endpoints := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: feServiceName, Namespace: namespace.Name}}
			if tc.labelEndpoints {
				endpoints.Labels = feService.Labels
			}
			if err := direct.Create(ctx, endpoints); err != nil {
				t.Fatal(err)
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: feStatefulSet.Name + "-0", Namespace: namespace.Name, Labels: feStatefulSet.Spec.Template.Labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "doris:fe"}}},
			}
			if err := direct.Create(ctx, pod); err != nil {
				t.Fatal(err)
			}
			pod.Status.Phase = corev1.PodRunning
			pod.Status.PodIP = "10.0.0.10"
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "fe", Image: "doris:fe", Ready: true}}
			if err := direct.Status().Update(ctx, pod); err != nil {
				t.Fatal(err)
			}

			current := &dorisv1.DorisCluster{}
			reconciled := func() *metav1.Condition {
				if err := direct.Get(ctx, client.ObjectKeyFromObject(cluster), current); err != nil {
					return nil
				}
				return meta.FindStatusCondition(current.Status.Conditions, condition.Reconciled)
			}
			eventually(t, 10*time.Second, "FE Pod ready while dependents wait for the Service", func() bool {
				c := reconciled()
				return c != nil && c.Status == metav1.ConditionFalse && c.Reason == condition.ReasonWaitFEAvailable &&
					current.Status.FEStatus != nil && current.Status.FEStatus.ComponentCondition.Phase == dorisv1.Available
			})
			wait := meta.FindStatusCondition(current.Status.Conditions, condition.Reconciled)
			for _, field := range []string{"spec.beSpec", "spec.cnSpec", "spec.brokerSpec", feServiceName} {
				if !strings.Contains(wait.Message, field) {
					t.Fatalf("missing %s in wait message %q", field, wait.Message)
				}
			}
			// Let the Pod and status events drain before publishing the address.
			time.Sleep(time.Second)
			dependents := []dorisv1.ComponentType{dorisv1.Component_BE, dorisv1.Component_CN, dorisv1.Component_Broker}
			getWorkload := func(component dorisv1.ComponentType) error {
				key := client.ObjectKey{Namespace: namespace.Name, Name: dorisv1.GenerateComponentStatefulSetName(cluster, component)}
				return direct.Get(ctx, key, &appsv1.StatefulSet{})
			}
			for _, component := range dependents {
				if err := getWorkload(component); !apierrors.IsNotFound(err) {
					t.Fatalf("expected no %s StatefulSet before the FE address, got %v", component, err)
				}
			}

			endpoints.Subsets = []corev1.EndpointSubset{{
				Addresses: []corev1.EndpointAddress{{IP: pod.Status.PodIP}},
				Ports:     []corev1.EndpointPort{{Name: "query-port", Port: 9030}},
			}}
			if err := direct.Update(ctx, endpoints); err != nil {
				t.Fatal(err)
			}

			eventually(t, tc.createdWithin, "BE, CN and Broker created after the FE address appeared", func() bool {
				for _, component := range dependents {
					if err := getWorkload(component); err != nil {
						return false
					}
				}
				return true
			})
			eventually(t, 10*time.Second, "FE wait cleared", func() bool {
				c := reconciled()
				return c != nil && c.Status == metav1.ConditionTrue
			})
		})
	}
}

// The readiness check must use the address of the component being rendered.
// A failed API read must still be retried as an error.
func TestCheckFEAvailable(t *testing.T) {
	ctx := context.Background()
	cluster := availableDorisCluster()
	cluster.Spec.BeSpec = &dorisv1.BeSpec{}
	cluster.Spec.CnSpec = &dorisv1.CnSpec{}
	cluster.Spec.CnSpec.FeAddress = &dorisv1.FeAddress{Endpoints: dorisv1.Endpoints{Address: []string{"external-fe"}}}
	c := fake.NewClientBuilder().WithScheme(conditionScheme(t)).Build()
	d := sc.SubDefaultController{K8sclient: c}
	if err := d.CheckFEAvailable(ctx, cluster, dorisv1.Component_CN); err != nil {
		t.Fatalf("CN has an explicit address: %v", err)
	}
	err := d.CheckFEAvailable(ctx, cluster, dorisv1.Component_BE)
	if wait, ok := condition.From(err); !ok || !wait.Waiting || wait.Reason != condition.ReasonWaitFEAvailable {
		t.Fatalf("expected BE to wait for missing endpoints, got %v", err)
	}
	// No FE will ever appear if the cluster declares none.
	withoutFE := cluster.DeepCopy()
	withoutFE.Spec.FeSpec = nil
	err = d.CheckFEAvailable(ctx, withoutFE, dorisv1.Component_BE)
	if blocked, ok := condition.From(err); !ok || blocked.Waiting || blocked.Reason != condition.ReasonInvalidConfiguration ||
		!strings.Contains(err.Error(), "feSpec") || !strings.Contains(err.Error(), "beSpec.feAddress") {
		t.Fatalf("expected BE to ask for an FE, got %v", err)
	}
	if err := d.CheckFEAvailable(ctx, withoutFE, dorisv1.Component_CN); err != nil {
		t.Fatalf("CN has an explicit address: %v", err)
	}

	// The Operator deletes the FE and its Service, so BE must not follow a
	// template change now. A Service of the user can lead to an external FE.
	own := []metav1.OwnerReference{resource.GetOwnerReference(withoutFE)}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: dorisv1.GenerateExternalServiceName(cluster, dorisv1.Component_FE)}}
	endpoints := &corev1.Endpoints{ObjectMeta: service.ObjectMeta, Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "192.0.2.1"}}}}}
	deleting := service.DeepCopy()
	deleting.OwnerReferences = own
	for name, tc := range map[string]struct {
		objects   []client.Object
		available bool
	}{
		"the Service of the removed FE":  {objects: []client.Object{endpoints, deleting}},
		"endpoints of a deleted Service": {objects: []client.Object{endpoints}},
		"a Service of the user":          {objects: []client.Object{endpoints, service}, available: true},
	} {
		d.K8sclient = fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(tc.objects...).Build()
		err := d.CheckFEAvailable(ctx, withoutFE, dorisv1.Component_BE)
		if blocked, ok := condition.From(err); tc.available && err != nil || !tc.available && (!ok || blocked.Reason != condition.ReasonInvalidConfiguration) {
			t.Errorf("%s: available %v, got %v", name, tc.available, err)
		}
		if err := d.CheckFEAvailable(ctx, cluster, dorisv1.Component_BE); err != nil {
			t.Errorf("%s: the FE of the cluster is ready: %v", name, err)
		}
	}

	readErr := errors.New("cannot read endpoints")
	d.K8sclient = fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	}).Build()
	if err := d.CheckFEAvailable(ctx, cluster, dorisv1.Component_BE); !errors.Is(err, readErr) {
		t.Fatalf("expected endpoint read failure, got %v", err)
	}
	d.K8sclient = fake.NewClientBuilder().WithScheme(conditionScheme(t)).WithObjects(endpoints).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Service); ok {
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	if err := d.CheckFEAvailable(ctx, withoutFE, dorisv1.Component_BE); !errors.Is(err, readErr) {
		t.Fatalf("expected Service read failure, got %v", err)
	}
}

func TestFEEndpointsToDorisCluster(t *testing.T) {
	cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "doris-system"}}
	feAccessLabels := dorisv1.GenerateExternalServiceLabels(cluster, dorisv1.Component_FE)
	beAccessLabels := dorisv1.GenerateExternalServiceLabels(cluster, dorisv1.Component_BE)
	feInternalLabels := dorisv1.GenerateExternalServiceLabels(cluster, dorisv1.Component_FE)
	feInternalLabels[dorisv1.ServiceRoleForCluster] = string(dorisv1.Service_Role_Internal)
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   []string
	}{
		{name: "FE access service endpoints", labels: feAccessLabels, want: []string{"doris-system/doris"}},
		{name: "BE access service endpoints", labels: beAccessLabels},
		{name: "FE internal service endpoints", labels: feInternalLabels},
		{name: "unrelated endpoints", labels: map[string]string{"app": "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoints := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: "endpoints", Namespace: "doris-system", Labels: tc.labels}}
			var got []string
			for _, request := range feEndpointsToDorisCluster(context.Background(), endpoints) {
				got = append(got, request.NamespacedName.String())
			}
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("requests=%v, want %v", got, tc.want)
			}
		})
	}
}

func eventually(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, description)
}
