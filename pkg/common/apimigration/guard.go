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

// Package apimigration defines the handoff between the two DorisCluster APIs.
package apimigration

import (
	"context"
	"fmt"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
)

var (
	Legacy  = schema.GroupVersionResource{Group: "doris.selectdb.com", Version: "v1", Resource: "dorisclusters"}
	Current = v1.GroupVersion.WithResource("dorisclusters")
)

const (
	Source        = "doris.apache.org/migration-source-uid"
	SourceVersion = "doris.apache.org/migration-source-version"
	State         = "doris.apache.org/api-migration"
	Pending       = "pending"
	Complete      = "complete"
	Reverted      = "rolled-back"
)

// CheckReady prevents a normal upgrade from silently leaving old clusters
// unmanaged. Only the migration client may write the handoff markers.
func CheckReady(ctx context.Context, api metadata.Interface, namespace string) error {
	opts := metav1.ListOptions{Limit: 200}
	for {
		objects, err := api.Resource(Legacy).Namespace(namespace).List(ctx, opts)
		if apierrors.IsNotFound(err) && opts.Continue == "" {
			return nil
		}
		if err != nil {
			return fmt.Errorf("list legacy DorisClusters for migration check: %w", err)
		}
		for _, old := range objects.Items {
			next, err := api.Resource(Current).Namespace(old.Namespace).Get(ctx, old.Name, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			if err != nil || next.DeletionTimestamp != nil || old.DeletionTimestamp != nil ||
				next.Annotations[Source] != string(old.UID) || next.Annotations[SourceVersion] != old.ResourceVersion || next.Annotations[State] != Complete {
				return fmt.Errorf("legacy DorisCluster %s/%s has no verified handoff, run dorisctl migrate-api before starting the Operator", old.Namespace, old.Name)
			}
		}
		opts.Continue = objects.GetContinue()
		if opts.Continue == "" {
			return nil
		}
	}
}
