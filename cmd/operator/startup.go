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

package main

import (
	"context"
	"fmt"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/metadata"
)

// Keep startup checks and controller registration on the same list.
type clusterController struct {
	controller.Controller
	resource schema.GroupVersionResource
}

func clusterControllers(disaggregated bool) []clusterController {
	controllers := []clusterController{
		{&controller.DorisClusterReconciler{}, dorisv1.GroupVersion.WithResource("dorisclusters")},
	}
	if disaggregated {
		controllers = append(controllers, clusterController{
			&controller.DisaggregatedClusterReconciler{}, dv1.GroupVersion.WithResource("dorisdisaggregatedclusters"),
		})
	}
	return controllers
}

// The first Kubernetes release with autoscaling/v2, which the controllers watch. Older releases
// also reject the validation rules in the CRDs. Keep kubeVersion in the Helm charts the same.
var minKubernetesVersion = version.MustParseGeneric("1.23")

// Without this check, the controllers wait two minutes for an API that never appears. The Pod is
// ready in the meantime, so a rolling upgrade would remove the previous Operator.
func checkKubernetesVersion(client discovery.ServerVersionInterface) error {
	server, err := client.ServerVersion()
	if err != nil {
		// waitForClusterAPI retries and reports an API server that is not available.
		setupLog.Info("cannot read the Kubernetes version", "error", err.Error())
		return nil
	}
	if current, err := version.ParseGeneric(server.GitVersion); err == nil && current.LessThan(minKubernetesVersion) {
		return fmt.Errorf("Kubernetes %s is not supported, this Operator needs Kubernetes %s or later", server.GitVersion, minKubernetesVersion)
	}
	return nil
}

// Probe the same namespaced or cluster-wide APIs as the informers. This needs
// no permission to read cluster-scoped CRD definitions or perform access reviews.
func waitForClusterAPI(ctx context.Context, api metadata.Interface, resource schema.GroupVersionResource, namespace string, timeout time.Duration) error {
	client := api.Resource(resource).Namespace(namespace)
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		verb, err := probeClusterAPI(ctx, client)
		if err == nil {
			return true, nil
		}
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return false, fmt.Errorf("cannot %s %s, check Operator ServiceAccount and RBAC: %w", verb, resource, err)
		}
		// A newly installed CRD can take a moment to become served.
		if apierrors.IsNotFound(err) {
			lastErr = fmt.Errorf("%s is not served, run kubectl apply --server-side -f config/crd/bases/crds.yaml from the matching Operator release: %w", resource, err)
		} else if ctx.Err() == nil || lastErr == nil {
			lastErr = fmt.Errorf("cannot %s %s, check Kubernetes API availability: %w", verb, resource, err)
		}
		return false, nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if wait.Interrupted(err) && lastErr != nil {
		return lastErr
	}
	return err
}

// Only read a page of metadata and close the test watch as soon as it opens.
func probeClusterAPI(ctx context.Context, client metadata.ResourceInterface) (string, error) {
	list, err := client.List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return "list", err
	}
	stream, err := client.Watch(ctx, metav1.ListOptions{ResourceVersion: list.ResourceVersion})
	if err != nil {
		return "watch", err
	}
	stream.Stop()
	return "", nil
}
