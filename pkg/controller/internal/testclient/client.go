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

// Package testclient makes the fake client of the tests faster. The Operator does not use it.
package testclient

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Client repeats an answer until an object of the same type is written. The fake client
// turns an object into JSON and back for every read, which took most of the time of the
// tests that run the Operator for many steps.
type Client struct {
	client.WithWatch
	mu sync.Mutex
	// answers has the objects and lists of a type, by the question.
	answers map[string]map[string]runtime.Object
}

// New returns a client that asks c.
func New(c client.WithWatch) *Client {
	cached := &Client{answers: map[string]map[string]runtime.Object{}}
	cached.WithWatch = interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return cached.read(obj, "get "+key.String(), func() error { return c.Get(ctx, key, obj, opts...) })
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			question := fmt.Sprintf("list %+v", *(&client.ListOptions{}).ApplyOptions(opts))
			return cached.read(list, question, func() error { return c.List(ctx, list, opts...) })
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return cached.Write(obj, func() error { return c.Create(ctx, obj, opts...) })
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return cached.Write(obj, func() error { return c.Delete(ctx, obj, opts...) })
		},
		DeleteAllOf: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
			return cached.Write(obj, func() error { return c.DeleteAllOf(ctx, obj, opts...) })
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return cached.Write(obj, func() error { return c.Update(ctx, obj, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return cached.Write(obj, func() error { return c.Patch(ctx, obj, patch, opts...) })
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return cached.Write(obj, func() error { return c.SubResource(name).Update(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			return cached.Write(obj, func() error { return c.SubResource(name).Patch(ctx, obj, patch, opts...) })
		},
	})
	return cached
}

func typeName(obj runtime.Object) string {
	return strings.TrimSuffix(fmt.Sprintf("%T", obj), "List")
}

func (c *Client) read(obj runtime.Object, question string, ask func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if answer := c.answers[typeName(obj)][question]; answer != nil {
		reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(answer.DeepCopyObject()).Elem())
		return nil
	}
	if err := ask(); err != nil {
		return err
	}
	if c.answers[typeName(obj)] == nil {
		c.answers[typeName(obj)] = map[string]runtime.Object{}
	}
	c.answers[typeName(obj)][question] = obj.DeepCopyObject()
	return nil
}

// Write forgets the answers that have an object of this type. The function writes it.
func (c *Client) Write(obj runtime.Object, do func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer delete(c.answers, typeName(obj))
	return do()
}
