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

package testclient

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestClientForgetsAfterAWrite compares every answer with the one of the fake client.
func TestClientForgetsAfterAWrite(t *testing.T) {
	ctx, asked := context.Background(), 0
	plain := fake.NewClientBuilder().Build()
	c := New(interceptor.NewClient(plain, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			asked++
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			asked++
			return c.List(ctx, list, opts...)
		},
	}))
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: map[string]string{"name": name}}}
	}
	merge := func(patch string) client.Patch { return client.RawPatch("application/merge-patch+json", []byte(patch)) }
	kept := pod("kept")
	for _, step := range []struct {
		name string
		do   func() error
	}{
		{"create", func() error { return c.Create(ctx, kept) }},
		{"create another", func() error { return c.Create(ctx, pod("other")) }},
		{"update", func() error { kept.Labels["step"] = "update"; return c.Update(ctx, kept) }},
		{"patch", func() error { return c.Patch(ctx, kept, merge(`{"metadata":{"labels":{"step":"patch"}}}`)) }},
		{"update the status", func() error { kept.Status.Phase = corev1.PodPending; return c.Status().Update(ctx, kept) }},
		{"patch the status", func() error { return c.Status().Patch(ctx, kept, merge(`{"status":{"phase":"Running"}}`)) }},
		{"write past the client", func() error {
			return c.Write(kept, func() error { kept.Labels["step"] = "past"; return plain.Update(ctx, kept) })
		}},
		{"write another type", func() error {
			return c.Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "test"}})
		}},
		{"delete", func() error { return c.Delete(ctx, pod("other")) }},
		{"delete all", func() error { return c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("test")) }},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		for range 2 {
			for _, name := range []string{"kept", "other"} {
				var got, want corev1.Pod
				gotErr, wantErr := c.Get(ctx, client.ObjectKeyFromObject(pod(name)), &got), plain.Get(ctx, client.ObjectKeyFromObject(pod(name)), &want)
				if got.String() != want.String() || client.IgnoreNotFound(gotErr) != nil || (gotErr == nil) != (wantErr == nil) {
					t.Errorf("after %s: Pod %s is %v (%v), not %v (%v)", step.name, name, got, gotErr, want, wantErr)
				}
				delete(got.Labels, "name") // The next reader has its own copy.
			}
			for _, opts := range [][]client.ListOption{nil, {client.InNamespace("test")}, {client.InNamespace("other")}, {client.MatchingLabels{"name": "kept"}},
				{client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(labels.Set{"name": "other"})}}} {
				var got, want corev1.PodList
				if err := c.List(ctx, &got, opts...); err != nil {
					t.Fatal(err)
				}
				if err := plain.List(ctx, &want, opts...); err != nil {
					t.Fatal(err)
				}
				if got.String() != want.String() {
					t.Errorf("after %s: %v lists %v, not %v", step.name, opts, got, want)
				}
				for i := range got.Items {
					delete(got.Items[i].Labels, "name")
				}
			}
		}
	}
	before := asked
	for range 5 {
		if err := c.List(ctx, &corev1.PodList{}); err != nil {
			t.Fatal(err)
		}
	}
	if asked != before {
		t.Errorf("the fake client was asked %d times without a write", asked-before)
	}
}
