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

package preflight

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAPIReasonNamesTimeoutsCancellationAndMissingCRDs(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timed out"},
		{&url.Error{Op: "Get", URL: "https://api.example/api/v1/pods", Err: context.DeadlineExceeded}, "timed out"},
		{fmt.Errorf("client rate limiter Wait returned an error: %w", context.DeadlineExceeded), "timed out"},
		{context.Canceled, "canceled"},
		{&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "doris.selectdb.com", Kind: "DorisCluster"}, SearchedVersions: []string{"v1"}},
			"the API server does not serve this kind; install the matching Doris CRDs"},
		{apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("sensitive admission detail")), "Forbidden"},
		{errors.New("dial tcp 127.0.0.1:6443: connection refused"), "transport or client error"},
	} {
		if got := apiReason(tc.err); got != tc.want {
			t.Errorf("apiReason(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// The settings of a component also decide the templates of the others, so a line
// that cannot be read is shown where it matters, and never with its value.
func TestPreflightNamesUnreadableSettings(t *testing.T) {
	const cluster = `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: d, namespace: doris}
spec:
  feSpec: {image: doris:fe, replicas: 1, containerSecurityContext: {runAsUser: 0, runAsGroup: 0}, configMapInfo: {configMapName: conf}}
  beSpec: {image: doris:be, replicas: 1}
`
	const disaggregated = `apiVersion: disaggregated.cluster.doris.com/v1
kind: DorisDisaggregatedCluster
metadata: {name: d, namespace: doris}
spec:
  metaService: {image: doris:ms, fdb: {address: "fdb:id@192.0.2.9:4500"}}
  feSpec: {image: doris:fe, containerSecurityContext: {runAsUser: 0, runAsGroup: 0}, configMaps: [{name: conf, mountPath: /etc/doris}]}
  computeGroups: [{uniqueId: cg1, image: doris:be}]
`
	for _, tc := range []struct{ cluster, content, blocked, reminder string }{
		{cluster, "query_port = ${secret\n", `fe.conf in ConfigMap "conf": the Operator needs query_port and cannot read it. Check query_port for `, ""},
		{disaggregated, "query_port = ${secret\n", `fe.conf in ConfigMap "conf": the Operator needs query_port and cannot read it. Check query_port for `, ""},
		{cluster, "unused = ${secret\n", "", `d-fe is managed without the settings that the Operator cannot read from fe.conf in ConfigMap "conf": unused. Check them for `},
		{disaggregated, "unused = ${secret\n", "", `d-fe is managed without the settings that the Operator cannot read from fe.conf in ConfigMap "conf": unused. Check them for `},
		{cluster, "PATH = ${PATH}:/lib\n", "", ""},
		{disaggregated, "PATH = ${PATH}:/lib\n", "", ""},
	} {
		m, err := decodeManifest(strings.NewReader(tc.cluster))
		if err != nil {
			t.Fatal(err)
		}
		api := testTemplateClient(t)
		conf := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "doris"}, Data: map[string]string{"fe.conf": tc.content}}
		if err := api.Client.Create(context.Background(), conf); err != nil {
			t.Fatal(err)
		}
		components, _, err := buildComponents(context.Background(), api, m.object)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range components {
			var results report
			if c.renderErr != nil {
				results.renderFailure(c.name, c.renderErr)
			}
			for _, reminder := range c.reminders {
				results.add(advice, c.name, "%s", reminder)
			}
			for _, f := range results {
				if strings.Contains(f.Message, "secret") {
					t.Errorf("%q: the result shows the value: %s", tc.content, f.Message)
				}
				if c.name == "spec.feSpec" {
					found = true
					if want := tc.blocked + tc.reminder; want == "" || !strings.HasPrefix(f.Message, want) || (f.Status == blocked) != (tc.blocked != "") {
						t.Errorf("%q: got %+v, want %q", tc.content, f, want)
					}
				}
			}
		}
		if want := tc.blocked+tc.reminder != ""; found != want {
			t.Errorf("%q in a %s: reported %t, want %t", tc.content, m.object.GetKind(), found, want)
		}
	}
}

// The pre-check prints what the message of the Reconciled condition says, so that the user
// can correct the manifest before the Operator stops there.
func TestPreflightNamesWhyOnlineSettingsCannotBeKept(t *testing.T) {
	const cluster = `apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata: {name: d, namespace: doris}
spec:
  runtimeConfigPersistence: {enabled: ENABLED}
  feSpec: {image: doris:fe, replicas: 1, containerSecurityContext: {runAsUser: 0, runAsGroup: 0}, configMapInfo: {configMapName: conf}}
  beSpec: {image: doris:be, replicas: 1, containerSecurityContext: {runAsUser: 0, runAsGroup: 0}}
`
	for enabled, want := range map[string]map[string]string{
		"false": {},
		"true": {
			"spec.feSpec": "fe.conf sets custom_config_dir to /tmp/custom, which is not on a persistent volume",
			"spec.beSpec": "Create the component with one for a storage directory or the log directory of BE, or set runtimeConfigPersistence.enabled to false",
		},
	} {
		m, err := decodeManifest(strings.NewReader(strings.Replace(cluster, "ENABLED", enabled, 1)))
		if err != nil {
			t.Fatal(err)
		}
		api := testTemplateClient(t)
		conf := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "doris"}, Data: map[string]string{"fe.conf": "custom_config_dir = /tmp/custom\n"}}
		if err := api.Client.Create(context.Background(), conf); err != nil {
			t.Fatal(err)
		}
		components, _, err := buildComponents(context.Background(), api, m.object)
		if err != nil || len(components) != 2 {
			t.Fatalf("got %d components and error %v", len(components), err)
		}
		for _, c := range components {
			var results report
			if c.renderErr != nil {
				results.renderFailure(c.name, c.renderErr)
			}
			if text := want[c.name]; text == "" && len(results) != 0 || text != "" &&
				(len(results) != 1 || results[0].Status != blocked || !strings.Contains(results[0].Message, text)) {
				t.Errorf("enabled: %s, %s: got %+v, want %q", enabled, c.name, results, text)
			}
		}
	}
}

func TestIdentityProbeFailureKeepsItsCause(t *testing.T) {
	probe := identityProbeError{fmt.Errorf("test/doris-preflight-1: %s (%s)", "read probe Pod (timed out)", "ContainerCreating")}
	var live report
	live.renderFailure("spec.beSpec template preparation", fmt.Errorf("target runtime identity for be:new: %w", probe))
	if len(live) != 1 || live[0].Status != pending ||
		!strings.HasSuffix(live[0].Message, "(probe: test/doris-preflight-1: read probe Pod (timed out) (ContainerCreating))") {
		t.Fatalf("a live probe failure must report its cause: %v", live)
	}
	var offline report
	offline.renderFailure("spec.beSpec template preparation", fmt.Errorf("target runtime identity for be:new: %w", errIdentityEvidence))
	if len(offline) != 1 || strings.Contains(offline[0].Message, "probe:") {
		t.Fatalf("without --probe the message stays the generic advice: %v", offline)
	}
}

func TestProbeStateUsesTheProbeContainer(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{
		{Name: "identity", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}}}}}
	if got := probeState(pod, "identity"); got != "ErrImagePull" {
		t.Fatalf("probeState = %q, want the identity container's waiting reason", got)
	}
}

func TestCleanupReportsFinalizersThatKeepAProbeObject(t *testing.T) {
	previous := cleanupTimeout
	cleanupTimeout = 500 * time.Millisecond
	defer func() { cleanupTimeout = previous }()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "doris-preflight-1", Namespace: "test", UID: "claim",
		Labels: map[string]string{probeRunLabel: "doris-preflight-1"}, Finalizers: []string{"kubernetes.io/pvc-protection"}}}
	c := fake.NewClientBuilder().WithObjects(pvc).Build()
	err := (probeRunner{api: c}).cleanup(context.Background(), pvc)
	var cleanup cleanupError
	if !errors.As(err, &cleanup) ||
		!strings.Contains(err.Error(), "(timed out; still terminating with finalizers kubernetes.io/pvc-protection)") {
		t.Fatalf("cleanup must report the finalizer that keeps the claim: %v", err)
	}
}

// A probe Pod that no node can take ends after a quarter of the timeout with
// the scheduler's reason, unless it waits for preemption or for a claim.
func TestProbeStopsWaitingForAnUnschedulablePod(t *testing.T) {
	const message = "0/3 nodes are available: 3 node(s) were unschedulable. preemption: 0/3 nodes are available: 3 Preemption is not helpful for scheduling."
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
		early  bool
	}{
		{"cordoned nodes", corev1.PodStatus{Phase: corev1.PodPending}, true},
		{"preemption", corev1.PodStatus{Phase: corev1.PodPending, NominatedNodeName: "worker"}, false},
		{"claim provisioning", corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available: pod has unbound immediate PersistentVolumeClaims."}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status.Conditions == nil {
				tc.status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: message}}
			}
			api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetUID("probe")
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if pod, ok := obj.(*corev1.Pod); ok {
						pod.Status = *tc.status.DeepCopy()
					}
					return nil
				},
			}).Build()
			probes := probeRunner{api: api, timeout: 2 * time.Second}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: "example/be"}}}}
			start := time.Now()
			_, _, err := probes.runPod(context.Background(), pod)
			elapsed := time.Since(start)
			early := err != nil && strings.Contains(err.Error(), ": could not be scheduled for 500ms: 0/3 nodes are available: 3 node(s) were unschedulable. (Unschedulable)")
			if early != tc.early || err == nil || strings.Contains(err.Error(), "preemption:") || tc.early && elapsed >= probes.timeout || !tc.early && elapsed < probes.timeout {
				t.Fatalf("after %s: %v", elapsed, err)
			}
		})
	}
}
