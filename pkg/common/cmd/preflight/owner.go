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

package preflight

import (
	"context"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// probeOwner is a ConfigMap that owns the probe Pods and claims of one run.
// A policy that rejects Pods without an owner then admits the probes, and
// deleting the ConfigMap also removes the probe objects that an interrupted
// run left behind. The first probe object creates it.
type probeOwner struct {
	api       client.Client
	namespace string

	mu        sync.Mutex
	configMap *corev1.ConfigMap
	err       error // why the ConfigMap could not be created
}

// reference returns the owner reference for a probe object. Without the
// ConfigMap, for example when the CLI user may not create ConfigMaps, probe
// objects have no owner.
func (o *probeOwner) reference(ctx context.Context) *metav1.OwnerReference {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.configMap == nil && o.err == nil {
		name := "doris-preflight-" + string(uuid.NewUUID())
		configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: o.namespace,
			Labels: map[string]string{"app.kubernetes.io/name": "doris-preflight", probeRunLabel: name}}}
		if err := o.api.Create(ctx, configMap); err != nil {
			o.err = err
		} else {
			o.configMap = configMap
		}
	}
	if o.configMap == nil {
		return nil
	}
	// Without blockOwnerDeletion, setting the reference needs no permission
	// on the owner.
	return &metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: o.configMap.Name, UID: o.configMap.UID, Controller: ptr.To(true)}
}

// failure returns why the probe objects had no owner, or nil.
func (o *probeOwner) failure() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err
}

// remove deletes the ConfigMap. The garbage collector then also deletes any
// probe object that its own cleanup missed.
func (o *probeOwner) remove(ctx context.Context) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.configMap == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := o.api.Delete(cleanup, o.configMap, client.Preconditions{UID: ptr.To(o.configMap.UID)},
		client.PropagationPolicy(metav1.DeletePropagationBackground))
	if client.IgnoreNotFound(err) != nil {
		return cleanupError{fmt.Errorf("cleanup %T %s/%s (%s)", o.configMap, o.namespace, o.configMap.Name, apiReason(err))}
	}
	o.configMap = nil
	return nil
}

// removeProbeOwner deletes the ConfigMap that owned the probe objects of the
// run, and says when they had to run without an owner.
func (r *report) removeProbeOwner(ctx context.Context, owner *probeOwner) {
	if err := owner.remove(ctx); err != nil {
		r.probeFailure("probe owner", err, false)
	}
	if err := owner.failure(); err != nil {
		r.add(advice, "probe owner", "the probe Pods and claims ran without an owner because the ConfigMap that owns them could not be created (%s); a policy that rejects Pods without an owner rejects them",
			apiReason(err))
	}
}
