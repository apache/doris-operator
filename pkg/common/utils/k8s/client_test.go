// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
package k8s

import (
	"context"
	"strings"
	"testing"

	"github.com/FoundationDB/fdb-kubernetes-operator/api/v1beta2"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/pointer"
	client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func Test_ApplyService(t *testing.T) {
	svcs := []client.Object{
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test1",
				Namespace: "test",
			}, Spec: corev1.ServiceSpec{}},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: corev1.ServiceSpec{Selector: map[string]string{"namespace": "test", "name": "test2"}}}}

	fakeClient := fake.NewClientBuilder().WithObjects(svcs...).Build()
	tsvcs := []*corev1.Service{
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testnoexist",
				Namespace: "test",
			},
			Spec: corev1.ServiceSpec{},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"namespace": "test", "name": "test2"}},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"namespace": "test", "name": "test2"}, Type: corev1.ServiceTypeNodePort},
		},
	}

	for _, svc := range tsvcs {
		err := ApplyService(context.Background(), fakeClient, record.NewFakeRecorder(10), &dorisv1.DorisCluster{}, svc, resource.ServiceDeepEqual)
		if err != nil {
			t.Errorf("apply service %s failed, err %s", svc.Name, err.Error())
		}
	}
}

func Test_ApplyStatefulSet(t *testing.T) {
	svcs := []client.Object{
		&appv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test1",
				Namespace: "test",
			}, Spec: appv1.StatefulSetSpec{}},
		&appv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: appv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"namespace": "test", "name": "test2"}},
				Replicas: pointer.Int32(1),
			}}}

	fakeClient := fake.NewClientBuilder().WithObjects(svcs...).Build()
	tsts := []*appv1.StatefulSet{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testnoexist",
				Namespace: "test",
			},
			Spec: appv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"namespace": "test", "name": "testnoexist"}},
				Replicas: pointer.Int32(1),
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "test", Env: []corev1.EnvVar{{Name: "k", Value: "v"}}}}}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			},
			Spec: appv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"namespace": "test", "name": "test2"}},
				Replicas: pointer.Int32(1),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			},
			Spec: appv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"namespace": "test", "name": "test2"}},
				Replicas: pointer.Int32(1),
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "test"}}}},
			},
		},
	}

	for _, st := range tsts {
		err := ApplyStatefulSet(context.Background(), fakeClient, st, func(st1 *appv1.StatefulSet, st2 *appv1.StatefulSet) bool {
			return resource.StatefulSetDeepEqual(st1, st2, false)
		})
		if err != nil {
			t.Errorf("apply service %s failed, err %s", st.Name, err.Error())
		}
	}
}

func Test_ApplyFoundationDBCluster(t *testing.T) {
	fdbs := []client.Object{
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test1",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{}},
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{Version: "7.1.38"}}}

	scheme := runtime.NewScheme()
	v1beta2.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fdbs...).Build()
	tfdbs := []*v1beta2.FoundationDBCluster{
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testnoexist",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{}},
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{Version: "7.1.38", UseUnifiedImage: pointer.Bool(true)}}}

	for _, tfdb := range tfdbs {
		err := ApplyFoundationDBCluster(context.Background(), fakeClient, tfdb)
		if err != nil {
			t.Errorf("apply foundationdb cluster %s failed, err=%s", tfdb.Name, err.Error())
		}
	}
}

func Test_DeleteFoundationDBCluster(t *testing.T) {
	fdbs := []client.Object{
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test1",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{}},
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{Version: "7.1.38"}}}
	scheme := runtime.NewScheme()
	v1beta2.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fdbs...).Build()
	tfdbs := []*v1beta2.FoundationDBCluster{
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testnoexist",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{}},
		&v1beta2.FoundationDBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test2",
				Namespace: "test",
			}, Spec: v1beta2.FoundationDBClusterSpec{Version: "7.1.38", UseUnifiedImage: pointer.Bool(true)}}}

	for _, tfdb := range tfdbs {
		err := DeleteFoundationDBCluster(context.Background(), fakeClient, tfdb.Namespace, tfdb.Name)
		if err != nil {
			t.Errorf("apply foundationdb cluster %s failed, err=%s", tfdb.Name, err.Error())
		}
	}
}

func Test_DeletePVC(t *testing.T) {
	pvcs := []client.Object{
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test1",
				Namespace: "test",
			},
			Spec: corev1.PersistentVolumeClaimSpec{},
		},
	}
	fakeClient := fake.NewClientBuilder().WithObjects(pvcs...).Build()

	testInnamespaces := []types.NamespacedName{
		{
			Namespace: "test",
			Name:      "noexist",
		},
		{
			Name:      "test1",
			Namespace: "test",
		},
	}
	for _, nn := range testInnamespaces {
		err := DeletePVC(context.Background(), fakeClient, nn.Namespace, nn.Name, map[string]string{})
		if err != nil {
			t.Errorf("delete pvc failed, pvc name=%s, err=%s", nn.Name, err.Error())
		}
	}
}

func TestApplyStatefulSetReturnsConflict(t *testing.T) {
	st := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cg", Namespace: "default"}}
	c := fake.NewClientBuilder().WithObjects(st).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, obj.GetName(), nil)
		},
	}).Build()
	err := ApplyStatefulSet(context.Background(), c, st.DeepCopy(), func(_, _ *appv1.StatefulSet) bool { return false })
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict to stop reconciliation, got %v", err)
	}
}

// Right after the previous reconcile changed the count, the informer cache
// can still hold the older StatefulSet. The patch carries the cached
// resourceVersion and conflicts. With a reader that bypasses the cache, the
// apply reads the current version and succeeds within the same reconcile.
func TestApplyStatefulSetReadsAgainAfterAConflict(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "ddc-cg1"}
	api := fake.NewClientBuilder().WithObjects(&appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec:       appv1.StatefulSetSpec{Replicas: pointer.Int32(2)},
	}).Build()
	var cached appv1.StatefulSet
	if err := api.Get(ctx, key, &cached); err != nil {
		t.Fatal(err)
	}
	// The previous reconcile declared 3; the cache has not seen it yet.
	current := cached.DeepCopy()
	current.Spec.Replicas = pointer.Int32(3)
	if err := api.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	stale := interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if sts, ok := obj.(*appv1.StatefulSet); ok && k == key {
				cached.DeepCopyInto(sts)
				return nil
			}
			return c.Get(ctx, k, obj, opts...)
		},
	})
	equal := func(n, e *appv1.StatefulSet) bool { return *n.Spec.Replicas == *e.Spec.Replicas }
	desired := func(replicas int32) *appv1.StatefulSet {
		st := current.DeepCopy()
		st.ResourceVersion = ""
		st.Spec.Replicas = pointer.Int32(replicas)
		return st
	}
	// Without a reader, the patch on the cached version conflicts as before.
	if err := ApplyStatefulSet(ctx, stale, desired(3), equal); !apierrors.IsConflict(err) {
		t.Fatalf("a patch on the cached version should conflict, got %v", err)
	}
	// The current version already has 3 replicas: nothing is left to do.
	if err := ApplyStatefulSetWithReader(ctx, stale, api, desired(3), equal); err != nil {
		t.Fatalf("the conflict should be resolved with the current version: %v", err)
	}
	// A further change is patched onto the current version.
	if err := ApplyStatefulSetWithReader(ctx, stale, api, desired(4), equal); err != nil {
		t.Fatalf("the change should be applied on the current version: %v", err)
	}
	var got appv1.StatefulSet
	if err := api.Get(ctx, key, &got); err != nil || *got.Spec.Replicas != 4 {
		t.Fatalf("replicas = %v, err %v", got.Spec.Replicas, err)
	}
}

// A conflict that keeps coming back still fails the reconcile, after a
// bounded number of attempts.
func TestApplyStatefulSetGivesUpOnRepeatedConflicts(t *testing.T) {
	st := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cg", Namespace: "default"}}
	patches := 0
	c := fake.NewClientBuilder().WithObjects(st).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, obj.GetName(), nil)
		},
	}).Build()
	err := ApplyStatefulSetWithReader(context.Background(), c, c, st.DeepCopy(), func(_, _ *appv1.StatefulSet) bool { return false })
	if !apierrors.IsConflict(err) || patches != statefulSetConflictAttempts {
		t.Fatalf("expected %d attempts and the conflict, got %d and %v", statefulSetConflictAttempts, patches, err)
	}
}

func TestGetManagementSecret(t *testing.T) {
	ctx := context.Background()
	if secret, err := GetManagementSecret(ctx, nil, "test", ""); err != nil || secret != nil {
		t.Fatal("an unset authSecret should skip the Secret lookup")
	}

	denied := apierrors.NewForbidden(corev1.Resource("secrets"), "login", nil)
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return denied
		},
	}).Build()
	if secret, err := GetManagementSecret(ctx, c, "test", "login"); secret != nil || !apierrors.IsForbidden(err) {
		t.Fatalf("expected the API error, got %v", err)
	}

	for _, tc := range []struct {
		name  string
		data  map[string][]byte
		valid bool
	}{
		{"no data", nil, false},
		{"missing password", map[string][]byte{"username": []byte("sensitive-user")}, false},
		{"explicit empty password", map[string][]byte{"password": {}}, true},
		{"password only", map[string][]byte{"password": []byte("configured")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "login"}, Data: tc.data}
			c := fake.NewClientBuilder().WithObjects(obj).Build()
			secret, err := GetManagementSecret(ctx, c, "test", "login")
			if tc.valid {
				if err != nil || secret == nil || string(secret.Data["password"]) != string(tc.data["password"]) {
					t.Fatalf("valid Secret rejected or changed: %v", err)
				}
			} else if err == nil || secret != nil || !strings.Contains(err.Error(), "test/login") || !strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "sensitive-user") {
				t.Fatalf("expected an error identifying only the Secret and missing key, got %v", err)
			}
		})
	}
}
