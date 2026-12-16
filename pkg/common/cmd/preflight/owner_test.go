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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// denyBarePods rejects a Pod without an owner, as Kyverno's
// prevent-bare-pods policy or a ValidatingAdmissionPolicy can.
func denyBarePods(obj client.Object) error {
	if _, pod := obj.(*corev1.Pod); pod && len(obj.GetOwnerReferences()) == 0 {
		return statusError(422, metav1.StatusReasonInvalid, `pods "probe" is forbidden: ValidatingAdmissionPolicy 'deny-bare-pods' with binding 'deny-bare-pods' denied request: failed expression: has(object.metadata.ownerReferences)`)
	}
	return nil
}

// The probe Pods and claims of a run are owned by one ConfigMap, which the
// run deletes at the end.
func TestProbeObjectsAreOwnedByAConfigMapOfTheRun(t *testing.T) {
	var mu sync.Mutex
	var owners []string
	cluster := &probeCluster{policy: func(obj client.Object) error {
		if _, configMap := obj.(*corev1.ConfigMap); !configMap {
			mu.Lock()
			for _, ref := range obj.GetOwnerReferences() {
				owners = append(owners, ref.Kind+"/"+ref.Name+"/"+ref.APIVersion)
			}
			mu.Unlock()
		}
		return denyBarePods(obj)
	}}
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "test"}, Provisioner: "example.com/csi",
		ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
	api := cluster.client(t, class)
	owner := &probeOwner{api: api, namespace: "test"}
	probes := probeRunner{api: api, kube: kubefake.NewClientset(), timeout: 10 * time.Second,
		pods: newProbeLimits(4), claims: newProbeLimits(4), owner: owner}
	ctx := context.Background()
	if got := statuses(runIdentityProbes(ctx, probes, 3)); !reflect.DeepEqual(got, []string{"PASS 0", "PASS 1", "PASS 2"}) {
		t.Fatalf("a policy that rejects Pods without an owner rejected a probe: %q", got)
	}
	be := testBE
	be.claims = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
		StorageClassName: ptr.To("test"), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}}}}}
	var volume report
	volume.checkVolume(ctx, probes, be, be.claims[0])
	if len(volume) != 1 || !strings.Contains(volume[0].Message, "identity probe did not return a numeric UID/GID") {
		t.Fatalf("the volume probe did not write to its claim: %+v", volume)
	}
	var configMaps corev1.ConfigMapList
	if err := api.List(ctx, &configMaps, client.InNamespace("test")); err != nil || len(configMaps.Items) != 1 {
		t.Fatalf("expected one owner ConfigMap: %+v %v", configMaps.Items, err)
	}
	want := "ConfigMap/" + configMaps.Items[0].Name + "/v1"
	if len(owners) != 5 {
		t.Fatalf("expected an owner on three identity Pods, the claim and its write Pod, got %q", owners)
	}
	for _, got := range owners {
		if got != want {
			t.Fatalf("probe object owned by %s, want %s", got, want)
		}
	}
	var results report
	results.removeProbeOwner(ctx, owner)
	if err := api.List(ctx, &configMaps, client.InNamespace("test")); err != nil || len(configMaps.Items) != 0 || len(results) != 0 {
		t.Fatalf("the run did not remove its owner: %+v %+v %v", results, configMaps.Items, err)
	}
}

// Without permission to create the ConfigMap, the probes run without an
// owner as before, and the report says so.
func TestProbesRunWithoutAnOwnerWhenTheConfigMapIsForbidden(t *testing.T) {
	cluster := &probeCluster{policy: func(obj client.Object) error {
		if _, configMap := obj.(*corev1.ConfigMap); configMap {
			return forbidden(`User "alice" cannot create resource "configmaps" in API group "" in the namespace "test"`)
		}
		if len(obj.GetOwnerReferences()) != 0 {
			return apierrors.NewBadRequest("unexpected owner")
		}
		return nil
	}}
	owner := &probeOwner{api: cluster.client(t), namespace: "test"}
	probes := probeRunner{api: owner.api, timeout: 10 * time.Second, pods: newProbeLimits(2), owner: owner}
	if got := statuses(runIdentityProbes(context.Background(), probes, 2)); !reflect.DeepEqual(got, []string{"PASS 0", "PASS 1"}) {
		t.Fatalf("probes without an owner failed: %q", got)
	}
	var results report
	results.removeProbeOwner(context.Background(), owner)
	want := "the probe Pods and claims ran without an owner because the ConfigMap that owns them could not be created (Forbidden: the CLI user cannot create configmaps); a policy that rejects Pods without an owner rejects them"
	if len(results) != 1 || results[0].Status != advice || results[0].Message != want {
		t.Fatalf("got %+v", results)
	}
}

// The representative Pod names the controller of the real Pods: the
// StatefulSet, or the cluster before the StatefulSet exists.
func TestRepresentativePodNamesTheControllerOfTheRealPods(t *testing.T) {
	m, err := decodeManifest(strings.NewReader(`apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: demo, namespace: test}
spec:
  feSpec: {image: example/fe, replicas: 1, securityContext: {runAsUser: 10001, runAsGroup: 10001}}
`))
	if err != nil {
		t.Fatal(err)
	}
	// The API dry-run of a new cluster returns the object with a UID.
	m.object.SetUID("cluster")
	cluster := &probeCluster{policy: denyBarePods}
	api := cluster.client(t)
	components, _, err := buildComponents(context.Background(), &templateClient{Client: api}, m.object)
	if err != nil || components[0].renderErr != nil {
		t.Fatalf("%v %+v", err, components)
	}
	fe := components[0]
	want := []metav1.OwnerReference{{APIVersion: "doris.selectdb.com/v1", Kind: "DorisCluster", Name: "demo", UID: "cluster", Controller: ptr.To(true)}}
	if got := fe.admissionPod().OwnerReferences; !reflect.DeepEqual(got, want) {
		t.Fatalf("new cluster: got %+v, want %+v", got, want)
	}
	var results report
	results.checkComponent(context.Background(), probeRunner{api: api}, fe, false, true, false, "the administrator")
	if results[0].Check != "spec.feSpec Pod admission" || results[0].Status != passed {
		t.Fatalf("a policy that rejects Pods without an owner rejected the representative Pod: %+v", results[0])
	}

	fe.previous = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "demo-fe", Namespace: "test", UID: "statefulset"}}
	want = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "demo-fe", UID: "statefulset", Controller: ptr.To(true)}}
	if got := fe.admissionPod().OwnerReferences; !reflect.DeepEqual(got, want) {
		t.Fatalf("existing StatefulSet: got %+v, want %+v", got, want)
	}

	fe.previous, fe.statefulSet = nil, fe.statefulSet.DeepCopy()
	fe.statefulSet.OwnerReferences[0].UID = ""
	if got := fe.admissionPod().OwnerReferences; got != nil {
		t.Fatalf("an owner without a UID was named: %+v", got)
	}
}
