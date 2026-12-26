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
	"errors"
	"fmt"
	"slices"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errIdentityEvidence = errors.New("image runtime identity requires probe evidence")

// identityProbeError keeps the cause of a failed live identity probe. The
// cause is built by the probe runner from API reasons and Pod states only, so
// it never contains supplied configuration values.
type identityProbeError struct{ cause error }

func (e identityProbeError) Error() string {
	return errIdentityEvidence.Error() + ": " + e.cause.Error()
}

func (e identityProbeError) Unwrap() []error { return []error{errIdentityEvidence, e.cause} }

// templateClient allows controller preparation to evaluate its normal policy
// against live reads. Its write methods record hypothetical mutations only.
type templateClient struct {
	client.Client
	// cluster adopts its objects without an owner.
	cluster        client.Object
	probes         probeRunner
	live           bool
	manifests      map[client.ObjectKey]*corev1.ConfigMap
	migrations     map[client.ObjectKey]*corev1.ConfigMap
	source, target *runtimeuser.IdentityEvidence
	reminders      []string
}

var (
	_ runtimeuser.ImageIdentityReader = (*templateClient)(nil)
	_ runtimeuser.IdentityObserver    = (*templateClient)(nil)
	_ runtimeuser.ReminderObserver    = (*templateClient)(nil)
)

func (c *templateClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if cm, ok := obj.(*corev1.ConfigMap); ok {
		if proposed := c.migrations[key]; proposed != nil {
			proposed.DeepCopyInto(cm)
			return nil
		}
		if supplied := c.manifests[key]; supplied != nil && !strings.HasPrefix(key.Name, "doris-volume-migration-") {
			supplied.DeepCopyInto(cm)
			return nil
		}
	}
	err := c.Client.Get(ctx, key, obj, opts...)
	if st, ok := obj.(*appsv1.StatefulSet); ok && err == nil {
		c.adopt(st)
	}
	return err
}

func (c *templateClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := c.Client.List(ctx, list, opts...)
	if workloads, ok := list.(*appsv1.StatefulSetList); ok && err == nil {
		for i := range workloads.Items {
			c.adopt(&workloads.Items[i])
		}
	}
	return err
}

// adopt shows a StatefulSet as the Operator has it when it renders the template.
func (c *templateClient) adopt(st *appsv1.StatefulSet) {
	if c.cluster != nil && k8s.LostOwner(c.cluster, st) {
		st.OwnerReferences = []metav1.OwnerReference{resource.GetOwnerReference(c.cluster)}
	}
}

func (c *templateClient) ReadImageIdentity(ctx context.Context, pod *corev1.Pod) (result corev1.ContainerStatus, err error) {
	if !c.live {
		return result, errIdentityEvidence
	}
	// Never copy the managed probe name, owner, or labels to the live probe.
	pod = pod.DeepCopy()
	pod.Name = ""
	pod.OwnerReferences = nil
	pod.Labels = map[string]string{"app.kubernetes.io/name": "doris-preflight"}
	err = c.probes.withProbePod(ctx, pod, "identity", func(_ *corev1.Pod, status corev1.ContainerStatus) error {
		result = status
		return nil
	})
	if err != nil {
		return result, identityProbeError{err}
	}
	return result, nil
}

func (c *templateClient) Create(_ context.Context, obj client.Object, opts ...client.CreateOption) error {
	options := client.CreateOptions{}
	options.ApplyOptions(opts)
	if _, pod := obj.(*corev1.Pod); pod && slices.Contains(options.DryRun, metav1.DryRunAll) {
		// Preparation dry-runs the Pods of a new PVC migration revision. The
		// report checks the admission of the complete representative Pod.
		return nil
	}
	return c.recordMigration(obj)
}

func (c *templateClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return c.recordMigration(obj)
}

func (c *templateClient) recordMigration(obj client.Object) error {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || !strings.HasPrefix(cm.Name, "doris-volume-migration-") {
		return fmt.Errorf("unexpected %T write during workload template preview", obj)
	}
	if c.migrations == nil {
		c.migrations = make(map[client.ObjectKey]*corev1.ConfigMap)
	}
	c.migrations[client.ObjectKeyFromObject(obj)] = cm.DeepCopy()
	return nil
}

func (c *templateClient) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	switch obj.(type) {
	case *v1.DorisCluster, *dv1.DorisDisaggregatedCluster, *corev1.PersistentVolumeClaim:
		// HTTP writes would change the live cluster. Preparation has already
		// decided which local annotations or finalizers it would submit.
		return nil
	default:
		return fmt.Errorf("unexpected %T patch during workload template preview", obj)
	}
}

func (*templateClient) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return fmt.Errorf("deletion is unavailable during workload template preview")
}

func (*templateClient) DeleteAllOf(context.Context, client.Object, ...client.DeleteAllOfOption) error {
	return fmt.Errorf("deletion is unavailable during workload template preview")
}

func (c *templateClient) ObserveIdentities(source, target *runtimeuser.IdentityEvidence) {
	c.source, c.target = source, target
}

func (c *templateClient) ObserveReminder(message string) {
	c.reminders = append(c.reminders, message)
}

func (*templateClient) Status() client.SubResourceWriter {
	return previewSubresource{}
}

func (c *templateClient) SubResource(name string) client.SubResourceClient {
	return previewSubresource{SubResourceReader: c.Client.SubResource(name)}
}

type previewSubresource struct{ client.SubResourceReader }

func (previewSubresource) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return fmt.Errorf("subresource writes are unavailable during workload template preview")
}

func (previewSubresource) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return fmt.Errorf("subresource writes are unavailable during workload template preview")
}

func (previewSubresource) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return fmt.Errorf("subresource writes are unavailable during workload template preview")
}
