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
	"os"
	"sync"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/set"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func configRestartFixture(t *testing.T) (*SubDefaultController, client.Client, *dorisv1.DorisCluster, *corev1.ConfigMap) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "be-config", Namespace: "test"}, Data: map[string]string{"be.conf": "component_marker=be\nlog_dir=${DORIS_HOME}/log\nheartbeat_service_port=9050\n"}}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	live := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-be", Namespace: "test"}, Status: appsv1.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r1", UpdateRevision: "r1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm, live).Build()
	d := &SubDefaultController{K8sclient: c, K8srecorder: record.NewFakeRecorder(20)}
	cluster := &dorisv1.DorisCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"}, Spec: dorisv1.DorisClusterSpec{BeSpec: &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{ConfigMapInfo: dorisv1.ConfigMapInfo{ConfigMapName: cm.Name}}}}, Status: dorisv1.DorisClusterStatus{BEStatus: &dorisv1.ComponentStatus{ComponentCondition: dorisv1.ComponentCondition{Phase: dorisv1.Available}}}}
	cluster.Spec.EnableRestartWhenConfigChange = true
	config, err := d.GetConfig(context.Background(), &cluster.Spec.BeSpec.BaseSpec, cluster.Namespace, dorisv1.Component_BE)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Status.BEStatus.CoreConfigMapHashValue = set.Map2Hash(config)
	if cluster.Status.BEStatus.CoreConfigMapHashValue == "" {
		t.Fatal("missing baseline hash")
	}
	return d, c, cluster, cm
}

func prepareBEConfig(d *SubDefaultController, cluster *dorisv1.DorisCluster, old dorisv1.ComponentStatus) (*appsv1.StatefulSet, error) {
	ctx := context.Background()
	config, source, err := k8s.GetConfigWithSource(ctx, d.K8sclient, &cluster.Spec.BeSpec.BaseSpec, cluster.Namespace, dorisv1.Component_BE)
	if err != nil {
		return nil, err
	}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-be", Namespace: cluster.Namespace}}
	return st, d.PrepareRestart(ctx, cluster, dorisv1.Component_BE, old, config, source, st)
}

func TestUnchangedConfigDoesNotRestartDuringConcurrentDdcParsing(t *testing.T) {
	t.Setenv("DORIS_HOME", "/operator-home")
	d, _, cluster, _ := configRestartFixture(t)
	oldStatus := *cluster.Status.BEStatus.DeepCopy()
	var wg sync.WaitGroup
	errors := make(chan error, 4)
	start := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 300; i++ {
			current := cluster.DeepCopy()
			st, err := prepareBEConfig(d, current, oldStatus)
			if err != nil {
				errors <- err
				return
			}
			if st.Spec.Template.Annotations[CoreConfigHashAnnotation] != "" || current.Status.BEStatus.ComponentCondition.Phase != dorisv1.Available {
				errors <- fmt.Errorf("unchanged BE configuration triggered restart at iteration %d", i)
				return
			}
			if got := current.Status.BEStatus.CoreConfigMapHashValue; got != oldStatus.CoreConfigMapHashValue {
				errors <- fmt.Errorf("unchanged BE configuration changed hash at iteration %d: %s", i, got)
				return
			}
		}
	}()
	for _, key := range []string{resource.FE_RESOLVEKEY, resource.BE_RESOLVEKEY, resource.MS_RESOLVEKEY} {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			<-start
			ddc := &DisaggregatedSubDefaultController{}
			var firstError error
			for i := 0; i < 300; i++ {
				settings := ddc.resolveStartConfig([]byte("component_marker="+key+"\nlog_dir=${DORIS_HOME}/log\n"), key)
				if settings["component_marker"] != key && firstError == nil {
					firstError = fmt.Errorf("DDC %s read another component's configuration: %v", key, settings)
				}
			}
			if firstError != nil {
				errors <- firstError
			}
		}(key)
	}
	close(start)
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	if got := os.Getenv("DORIS_HOME"); got != "/operator-home" {
		t.Errorf("process home changed to %q", got)
	}
}

func TestChangedConfigStillTriggersRestart(t *testing.T) {
	d, c, cluster, cm := configRestartFixture(t)
	oldStatus := *cluster.Status.BEStatus.DeepCopy()
	cm.Data["be.conf"] = "component_marker=be\nheartbeat_service_port=9150\n"
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	st, err := prepareBEConfig(d, cluster, oldStatus)
	if err != nil {
		t.Fatal(err)
	}
	if st.Spec.Template.Annotations[CoreConfigHashAnnotation] == "" || cluster.Status.BEStatus.ComponentCondition.Phase != dorisv1.Restarting {
		t.Fatal("real configuration change did not trigger restart")
	}
}

// The ConfigMap in /etc/doris can start with other files only. Doris then uses
// the be.conf of its image, and a be.conf that is added later is a change.
func TestAddedConfigFileTriggersRestart(t *testing.T) {
	d, c, cluster, cm := configRestartFixture(t)
	ctx := context.Background()
	config := cm.Data["be.conf"]
	cm.Data = map[string]string{"hdfs-site.xml": "<configuration/>"}
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	// Earlier releases stored no hash in this case.
	cluster.Status.BEStatus.CoreConfigMapHashValue = ""
	st, err := prepareBEConfig(d, cluster, *cluster.Status.BEStatus.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	if st.Spec.Template.Annotations[CoreConfigHashAnnotation] != "" || cluster.Status.BEStatus.CoreConfigMapHashValue == "" {
		t.Fatalf("the upgrade restarts BE or stores no hash: %+v", cluster.Status.BEStatus)
	}
	cm.Data["be.conf"] = config
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	st, err = prepareBEConfig(d, cluster, *cluster.Status.BEStatus.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	if st.Spec.Template.Annotations[CoreConfigHashAnnotation] == "" {
		t.Fatal("the added be.conf did not trigger a restart")
	}
}

func TestInvalidConfigDoesNotTriggerRestart(t *testing.T) {
	d, c, cluster, cm := configRestartFixture(t)
	oldStatus := *cluster.Status.BEStatus.DeepCopy()
	cm.Data["be.conf"] = "bad=${bad}"
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareBEConfig(d, cluster, oldStatus); err == nil || cluster.Status.BEStatus.CoreConfigMapHashValue != oldStatus.CoreConfigMapHashValue {
		t.Fatal("invalid configuration advanced status")
	}
}

func TestConfigRolloutAcceptsCorrectionsWhileUnready(t *testing.T) {
	d, c, cluster, cm := configRestartFixture(t)
	ctx := context.Background()
	old := *cluster.Status.BEStatus.DeepCopy()
	var live appsv1.StatefulSet
	key := client.ObjectKey{Name: "test-be", Namespace: cluster.Namespace}
	if err := c.Get(ctx, key, &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Template.Annotations = map[string]string{CoreConfigHashAnnotation: old.CoreConfigMapHashValue}
	if err := c.Update(ctx, &live); err != nil {
		t.Fatal(err)
	}
	live.Status.UpdateRevision = "r2"
	live.Status.ReadyReplicas = 0
	if err := c.Status().Update(ctx, &live); err != nil {
		t.Fatal(err)
	}
	var expected string
	for _, level := range []string{"WARN", "ERROR"} {
		cm.Data["be.conf"] = "sys_log_level = " + level
		if err := c.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
		st, err := prepareBEConfig(d, cluster, old)
		if err != nil {
			t.Fatal(err)
		}
		expected = set.Map2Hash(map[string]interface{}{"sys_log_level": level})
		if st.Spec.Template.Annotations[CoreConfigHashAnnotation] != expected {
			t.Fatalf("lost %s while unready", level)
		}
		live.Spec.Template = st.Spec.Template
		if err := c.Update(ctx, &live); err != nil {
			t.Fatal(err)
		}
	}
	// Replay with stale status, as after a failed status write.
	cluster.Status.BEStatus = old.DeepCopy()
	next, err := prepareBEConfig(d, cluster, old)
	if err != nil || next.Spec.Template.Annotations[CoreConfigHashAnnotation] != expected || cluster.Status.BEStatus.ComponentCondition.Phase != dorisv1.Available {
		t.Fatalf("duplicate rollout after retry: %v", err)
	}
}

func TestDdcConfigParsingPreservesLocalExpansionAndEnvironmentPolicy(t *testing.T) {
	t.Setenv("DORIS_HOME", "/operator-home")
	t.Setenv("QUERY_PORT", "9040")
	d := &DisaggregatedSubDefaultController{}
	for _, tt := range []struct{ key, home string }{{resource.FE_RESOLVEKEY, "/opt/apache-doris/fe"}, {resource.BE_RESOLVEKEY, "/opt/apache-doris/be"}, {resource.MS_RESOLVEKEY, "/opt/apache-doris/ms"}} {
		values := d.resolveStartConfig([]byte("query_port=9030\nlog_dir=${DORIS_HOME}/log\n"), tt.key)
		if values["query_port"] != "9030" || values["log_dir"] != tt.home+"/log" {
			t.Errorf("%s values=%v", tt.key, values)
		}
		if _, ok := values["doris_home"]; ok {
			t.Error("default home leaked into parsed configuration")
		}
	}
	values := d.resolveStartConfig([]byte("DORIS_HOME=/custom\nlog_dir=${DORIS_HOME}/log\n"), resource.FE_RESOLVEKEY)
	if values["doris_home"] != "/custom" || values["log_dir"] != "/custom/log" {
		t.Errorf("explicit home changed: %v", values)
	}
	if values := d.resolveStartConfig([]byte("bad=${bad}"), resource.MS_RESOLVEKEY); values != nil {
		t.Errorf("invalid DDC configuration accepted: %v", values)
	}
	if got := os.Getenv("DORIS_HOME"); got != "/operator-home" {
		t.Errorf("process home changed to %q", got)
	}
}

func TestConfigRestartReenable(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		d, c, cluster, cm := configRestartFixture(t)
		ctx := context.Background()
		original := *cluster.Status.BEStatus.DeepCopy()
		if !legacy {
			var live appsv1.StatefulSet
			if err := c.Get(ctx, client.ObjectKey{Name: "test-be", Namespace: cluster.Namespace}, &live); err != nil {
				t.Fatal(err)
			}
			live.Spec.Template.Annotations = map[string]string{CoreConfigHashAnnotation: original.CoreConfigMapHashValue}
			if err := c.Update(ctx, &live); err != nil {
				t.Fatal(err)
			}
		}
		cluster.Spec.EnableRestartWhenConfigChange = false
		cm.Data["be.conf"] = "sys_log_level=WARN"
		if err := c.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
		disabled, err := prepareBEConfig(d, cluster, original)
		if err != nil || disabled.Spec.Template.Annotations[CoreConfigHashAnnotation] != "" {
			t.Fatalf("disabled option triggered restart: %v", err)
		}
		observed := *cluster.Status.BEStatus.DeepCopy()
		cluster.Spec.EnableRestartWhenConfigChange = true
		enabled, err := prepareBEConfig(d, cluster, observed)
		if err != nil {
			t.Fatal(err)
		}
		hash := enabled.Spec.Template.Annotations[CoreConfigHashAnnotation]
		if legacy && hash != "" {
			t.Fatal("legacy baseline adoption triggered restart")
		}
		if !legacy && (hash == original.CoreConfigMapHashValue || hash != observed.CoreConfigMapHashValue) {
			t.Fatal("missed change since last submitted digest")
		}
	}
}
