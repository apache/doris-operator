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

package sub_controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ExecInPod runs a command in a container. Tests replace it.
var ExecInPod = k8s.ExecInPod

// SaveOnlineConfig saves the settings that were changed online on the volumes, before the
// restart after which the nodes keep them there. Until then, only the running containers
// have them. A reader bypasses the informer cache.
func SaveOnlineConfig(ctx context.Context, c client.Client, reader client.Reader, config *rest.Config, desired *appsv1.StatefulSet) error {
	var live appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !runtimeconfig.Moves(&live, desired) {
		return nil
	}
	if reader == nil {
		reader = c
	}
	pods, err := podsOf(ctx, reader, &live)
	if err != nil {
		return err
	}
	for i := range pods {
		pod := &pods[i]
		container, command := runtimeconfig.SaveCommand(desired, pod)
		running := slices.ContainsFunc(pod.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool { return c.Name == container && c.State.Running != nil })
		if !running || !pod.DeletionTimestamp.IsZero() {
			continue // The settings ended with the container.
		}
		if _, output, err := ExecInPod(ctx, config, pod.Namespace, pod.Name, container, command, 10*time.Second); err != nil {
			if output = strings.TrimSpace(output); output != "" {
				err = fmt.Errorf("%w: %s", err, output)
			}
			return condition.Wait(condition.ReasonRuntimeConfigPersistenceBlocked, fmt.Errorf(
				"cannot save the settings that were changed online in Pod %s: %w. The Operator tries again, and restarts no Pod of %s before", pod.Name, err, live.Name))
		}
	}
	return nil
}
