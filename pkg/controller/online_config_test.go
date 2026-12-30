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

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// setKeep sets runtimeConfigPersistence.enabled, or removes the field.
func (w *nodesWorld) setKeep(enabled *bool) {
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		if c.Spec.RuntimeConfigPersistence = nil; enabled != nil {
			c.Spec.RuntimeConfigPersistence = &dorisv1.RuntimeConfigPersistenceSpec{Enabled: *enabled}
		}
	case *dv1.DorisDisaggregatedCluster:
		if c.Spec.RuntimeConfigPersistence = nil; enabled != nil {
			c.Spec.RuntimeConfigPersistence = &dv1.RuntimeConfigPersistenceSpec{Enabled: *enabled}
		}
	}
}

// keep changes the field, and lets the Operator finish.
func (w *nodesWorld) keep(enabled *bool) {
	w.t.Helper()
	w.change(func() { w.setKeep(enabled) })
	w.finish()
}

// setBackendVolumes gives each BE a volume for each of these directories, and no other.
func (w *nodesWorld) setBackendVolumes(dirs ...string) {
	claim := corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("10Gi")}}}
	switch c := w.cluster.(type) {
	case *dorisv1.DorisCluster:
		c.Spec.BeSpec.PersistentVolumes = nil
		for i, dir := range dirs {
			c.Spec.BeSpec.PersistentVolumes = append(c.Spec.BeSpec.PersistentVolumes,
				dorisv1.PersistentVolume{Name: fmt.Sprintf("volume-%d", i), MountPath: dir, PersistentVolumeClaimSpec: claim})
		}
	case *dv1.DorisDisaggregatedCluster:
		c.Spec.ComputeGroups[0].PersistentVolumes = nil
		if len(dirs) != 0 {
			c.Spec.ComputeGroups[0].PersistentVolumes = []dv1.PersistentVolume{{MountPaths: dirs, PersistentVolumeClaimSpec: claim}}
		}
	}
}

func (w *nodesWorld) setBackendConf(conf string) {
	w.t.Helper()
	w.must(w.api.Update(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "be-conf", Namespace: "test"}, Data: map[string]string{"be.conf": conf}}))
}

// reinstall creates the cluster again, with an edited definition.
func (w *nodesWorld) reinstall(edit func()) {
	w.t.Helper()
	ctx, inNamespace := context.Background(), client.InNamespace("test")
	w.must(w.api.DeleteAllOf(ctx, &appsv1.StatefulSet{}, inNamespace))
	w.must(w.api.DeleteAllOf(ctx, &corev1.Pod{}, inNamespace))
	var claims corev1.PersistentVolumeClaimList
	w.must(w.api.List(ctx, &claims, inNamespace))
	for i := range claims.Items {
		claims.Items[i].Finalizers = nil
		w.must(w.api.Update(ctx, &claims.Items[i]))
		w.must(w.api.Delete(ctx, &claims.Items[i]))
	}
	w.nodes = map[string]*node{}
	w.change(edit)
	w.finish()
}

// setOnline changes a setting in every node.
func (w *nodesWorld) setOnline(value string) {
	w.t.Helper()
	for _, name := range w.members() {
		w.set(name, "online", value)
	}
}

func (w *nodesWorld) expectOnline(when, value string) {
	w.t.Helper()
	w.expectSetting(when, "online", value)
}

func (w *nodesWorld) expectSetting(when, key, value string) {
	w.t.Helper()
	for _, name := range w.members() {
		if got := w.nodes[name].settings[key]; got != value {
			w.t.Errorf("%s: %s has the setting %q, want %q", when, name, got, value)
		}
	}
}

// hasStep reports whether a StatefulSet prepares a store for online settings.
func (w *nodesWorld) hasStep(name string) bool {
	w.t.Helper()
	st := w.workload(name)
	return st.Annotations[storageRecord] != "" ||
		slices.ContainsFunc(st.Spec.Template.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == prepareStep }) ||
		slices.ContainsFunc(st.Spec.Template.Spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return strings.Contains(m.SubPathExpr, "runtime-config") })
}

func (w *nodesWorld) expectSteps(when string, want bool) {
	w.t.Helper()
	for _, name := range w.workloads() {
		if got := w.hasStep(name); got != want {
			w.t.Errorf("%s: %s keeps the online settings: %t, want %t", when, name, got, want)
		}
	}
}

// By default, a node that starts again has the settings of the configuration file, as in
// the releases before. The Operator changes nothing in it.
func TestOnlineSettingsEndWithTheNode(t *testing.T) {
	for name, field := range map[string]*bool{"no field": nil, "false": ptr.To(false)} {
		t.Run(name, func(t *testing.T) {
			eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
				w.keep(field)
				w.expectReconciled()
				w.expectStarts(1)
				w.expectSteps("a new cluster", false)
				w.setOnline("5")
				w.restart()
				w.expectOnline("after a restart", "")
			})
		})
	}
}

func TestOnlineSettingsAreKeptOnRequest(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		w.setOnline("5")
		w.keep(ptr.To(true))
		w.expectReconciled()
		w.expectStarts(2)
		w.expectSteps("switched on", true)
		w.expectOnline("switched on", "5")
		w.setOnline("6")
		w.restart()
		w.expectOnline("after a restart", "6")

		w.keep(ptr.To(false))
		w.expectReconciled()
		w.expectStarts(4)
		w.expectSteps("switched off", false)
		w.expectOnline("switched off", "")

		// The volumes still have the settings of the first time. The nodes have others now.
		w.set(w.members()[0], "online", "7")
		w.keep(ptr.To(true))
		w.expectStarts(5)
		for i, name := range w.members() {
			if got, want := w.nodes[name].settings["online"], map[bool]string{true: "7"}[i == 0]; got != want {
				t.Errorf("switched on again: %s has the setting %q, want %q", name, got, want)
			}
		}

		// Without the field, the default counts.
		w.keep(nil)
		w.expectReconciled()
		w.expectStarts(6)
		w.expectSteps("without the field", false)
	})
}

// The online settings are only inside the containers before the Operator saves them, so
// it must not restart a node whose settings it could not save.
func TestOnlineSettingsAreSavedBeforeTheRestart(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		w.setOnline("5")
		w.unreachable = w.backend() + "-1"
		w.keep(ptr.To(true))
		w.expectBlocked(condition.ReasonRuntimeConfigPersistenceBlocked, w.unreachable, "does not answer", "restarts no Pod of "+w.backend())
		for _, name := range w.members() {
			if w.nodes[name].kind == "be" && w.nodes[name].starts != 1 {
				t.Errorf("%s restarted before the settings of %s were saved", name, w.unreachable)
			}
		}
		if w.hasStep(w.backend()) {
			t.Errorf("%s changed before the settings of %s were saved", w.backend(), w.unreachable)
		}
		w.unreachable = ""
		w.finish()
		w.expectReconciled()
		w.expectStarts(2)
		w.expectOnline("after the node answers", "5")
	})
}

// A cluster that does not ask for it needs no place for the online settings.
func TestLayoutsWithoutAPlaceForOnlineSettings(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		w.setBackendConf("custom_config_dir = /tmp/custom\n")
		w.reinstall(func() {})
		w.expectReconciled()
		w.expectStarts(1)

		w.keep(ptr.To(true))
		w.expectBlocked(condition.ReasonRuntimeConfigPersistenceBlocked, "be.conf sets custom_config_dir to /tmp/custom", "not on a persistent volume",
			"Remove custom_config_dir, mount a volume there, or set runtimeConfigPersistence.enabled to false")
		for _, name := range w.members() {
			if got, want := w.nodes[name].starts, map[string]int{"fe": 2, "be": 1}[w.nodes[name].kind]; got != want {
				t.Errorf("%s started %d times, want %d: only the BEs have no place", name, got, want)
			}
		}
		w.keep(ptr.To(false))
		w.expectReconciled()
		w.keep(ptr.To(true))
		w.setBackendConf("")
		w.finish()
		w.expectReconciled()
		w.expectSteps("without custom_config_dir", true)
		w.setOnline("5")
		w.restart()
		w.expectOnline("without custom_config_dir", "5")
	})
}

func TestNoVolumeForOnlineSettings(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		w.reinstall(func() { w.setKeep(ptr.To(true)); w.setBackendVolumes() })
		w.expectBlocked(condition.ReasonRuntimeConfigPersistenceBlocked, "no persistent volume", "or set runtimeConfigPersistence.enabled to false")
		if len(w.members()) != 1 {
			t.Errorf("got the nodes %q, want only the FE", w.members())
		}
		w.change(func() { w.setBackendVolumes("/opt/apache-doris/be/log") })
		w.finish()
		w.expectReconciled()
		w.setOnline("5")
		w.restart()
		w.expectOnline("with a volume", "5")
	})
}

// Doris saves its settings in the conf directory. With a volume there, it needs no help.
func TestVolumeAtTheConfDirectory(t *testing.T) {
	for name, field := range map[string]*bool{"no field": nil, "true": ptr.To(true)} {
		t.Run(name, func(t *testing.T) {
			eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
				w.reinstall(func() { w.setKeep(field); w.setBackendVolumes("/opt/apache-doris/be/log", "/opt/apache-doris/be/conf") })
				w.expectReconciled()
				if w.hasStep(w.backend()) {
					t.Errorf("%s has a second place for the online settings", w.backend())
				}
				w.setOnline("5")
				w.restart()
				for _, name := range w.members() {
					if got := w.nodes[name].settings["online"]; w.nodes[name].kind == "be" && got != "5" {
						t.Errorf("%s has the setting %q, want 5", name, got)
					}
				}
			})
		})
	}
}

// A new volume has no settings. The migration tool of an unreleased Operator left an
// annotation and files with which a node refused to start with such a volume.
func TestNewVolumeStartsWithTheConfigurationFile(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		for _, name := range w.members() {
			w.write(filepath.Join(filepath.Dir(w.custom(w.nodes[name])), ".migration-complete"), "")
		}
		w.change(func() {
			w.setKeep(ptr.To(true))
			annotations := w.cluster.GetAnnotations()
			annotations["doris.apache.org/runtime-config-policy"] = "enabled"
			annotations["doris.apache.org/runtime-config-migration"] = `{"clusterUID":"cluster","workloads":{"d-fe":{"replicas":1},"d-be":{"replicas":2},"d-cg1":{"replicas":2}}}`
			w.cluster.SetAnnotations(annotations)
		})
		w.finish()
		w.expectReconciled()
		w.setOnline("5")
		w.restart()
		w.expectOnline("before the volume is replaced", "5")

		replaced := w.backend() + "-1"
		for _, v := range w.nodes[replaced].pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && strings.HasSuffix(v.PersistentVolumeClaim.ClaimName, replaced) {
				w.must(w.api.Delete(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: v.PersistentVolumeClaim.ClaimName, Namespace: "test"}}))
			}
		}
		w.restart()
		for _, name := range w.members() {
			if got, want := w.nodes[name].settings["online"], map[bool]string{false: "5"}[name == replaced]; got != want {
				t.Errorf("%s has the setting %q, want %q", name, got, want)
			}
		}
	})
}

// A BE notes in the same file what it learned: the address of the meta service, and a
// broken disk. A BE that starts again must learn them again.
func TestBackendForgetsWhatItLearned(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		w.keep(ptr.To(true))
		w.setOnline("5")
		for _, name := range w.members() {
			if w.nodes[name].kind == "be" {
				w.set(name, "broken_storage_path", "/opt/apache-doris/be/storage;")
				w.set(name, metaService, "former:5000")
			}
		}
		w.restart()
		w.expectOnline("after a restart", "5")
		for _, name := range w.members() {
			for _, key := range []string{"broken_storage_path", metaService} {
				if got := w.nodes[name].settings[key]; got != "" && got != w.endpoint() {
					t.Errorf("%s still has %s = %s", name, key, got)
				}
			}
		}
	})
}

// The meta service of Doris 3.0.5 ignores its configuration file if it has such a store.
func TestMetaServiceKeepsNoOnlineSettings(t *testing.T) {
	w := newNodesWorld(t, &dv1.DorisDisaggregatedCluster{})
	w.keep(ptr.To(true))
	if w.hasStep("d-ms") {
		t.Error("the Operator prepares a store for the online settings of the meta service")
	}
	if got := w.nodes["d-ms-0"].starts; got != 1 {
		t.Errorf("the meta service started %d times, want 1", got)
	}
}

// Unreleased Operators kept the online settings of every new cluster, without the field.
// These clusters go on until the user writes the field.
func TestTrialClustersKeepOnlineSettings(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			eachNodesWorld(t, func(t *testing.T, w *nodesWorld) { testTrialCluster(t, w, enabled) })
		})
	}
}

func testTrialCluster(t *testing.T, w *nodesWorld, enabled bool) {
	w.keep(ptr.To(true))
	for _, name := range w.workloads() {
		st := w.workload(name)
		st.Annotations[storageRecord] = strings.Replace(st.Annotations[storageRecord], `,"requested":true`, `,"mountPath":"/volume"`, 1)
		step := slices.IndexFunc(st.Spec.Template.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == prepareStep })
		st.Spec.Template.Spec.InitContainers[step].Command[2] += "\n# an earlier script"
		w.must(w.api.Update(context.Background(), st))
	}
	w.settle()
	w.settle()
	w.expectStarts(3)
	w.setOnline("5")
	w.keep(nil)
	w.expectReconciled()
	w.expectStarts(4)
	w.expectSteps("after the upgrade", true)
	w.expectOnline("after the upgrade", "5")

	w.keep(&enabled)
	w.expectStarts(map[bool]int{true: 4, false: 5}[enabled])
	w.expectSteps("with the field", enabled)
	w.keep(nil)
	w.expectStarts(5)
	w.expectSteps("the field is removed", false)
}
