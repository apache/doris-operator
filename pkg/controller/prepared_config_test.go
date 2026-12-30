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
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// preparations are the fields for which the Operator changes fe.conf or be.conf before Doris
// starts.
var preparations = map[string]func(*nodesWorld){
	"none":            func(*nodesWorld) {},
	"memory limit":    func(w *nodesWorld) { w.setMemory("8Gi") },
	"heapMemory":      func(w *nodesWorld) { w.setMemory("8Gi"); w.setHeap("2Gi") },
	"online settings": func(w *nodesWorld) { w.setKeep(ptr.To(true)) },
	"initial root password": func(w *nodesWorld) {
		if c, ok := w.cluster.(*dorisv1.DorisCluster); ok {
			c.Spec.FeSpec.InitialRootPasswordSecretProviderClass = "root-password"
		}
	},
}

func eachPreparation(t *testing.T, test func(t *testing.T, w *nodesWorld, prepare func())) {
	for name, prepare := range preparations {
		t.Run(name, func(t *testing.T) {
			eachNodesWorld(t, func(t *testing.T, w *nodesWorld) { test(t, w, func() { prepare(w) }) })
		})
	}
}

// Doris that fails because of a wrong value starts again in the same Pod, and must then read
// the corrected file.
func TestNodesReadTheCorrectedFile(t *testing.T) {
	eachPreparation(t, func(t *testing.T, w *nodesWorld, prepare func()) {
		w.setConf("enable_fqdn_mode = true\nsize = abc\n")
		w.setBackendConf("size = abc\n")
		w.reinstall(prepare)
		w.expectReconciled()
		w.expectSetting("with the wrong file", "size", "abc")
		w.setConf("enable_fqdn_mode = true\nsize = 5\n")
		w.setBackendConf("size = 5\n")
		for _, name := range w.members() {
			w.again(name)
		}
		w.expectSetting("with the corrected file", "size", "5")
		w.expectStarts(1)
	})
}

// An FE that registers its IP cannot join again in a new Pod. So an FE for which the user has
// no file must register its hostname, whatever else the Operator changes in the file.
func TestFrontendsWithoutAFileRegisterTheirHostname(t *testing.T) {
	eachPreparation(t, func(t *testing.T, w *nodesWorld, prepare func()) {
		w.reinstall(func() { prepare(); w.removeFrontendFile() })
		w.expectReconciled()
		if got := w.nodes["d-fe-0"].settings["enable_fqdn_mode"]; got != "true" {
			t.Errorf("FE has enable_fqdn_mode = %q, want true", got)
		}
	})
}

// An FE that has registered its IP must keep it, although its file does not say so.
func TestFrontendsInIPModeKeepTheirIP(t *testing.T) {
	eachPreparation(t, func(t *testing.T, w *nodesWorld, prepare func()) {
		w.useIPMode()
		w.setConf("http_port = 8030\n")
		w.change(prepare)
		w.finish()
		w.restart()
		w.expectReconciled()
		if got := w.nodes["d-fe-0"].settings["enable_fqdn_mode"]; got != "" {
			t.Errorf("FE has enable_fqdn_mode = %q, want none", got)
		}
	})
}

// A new cluster whose own fe.conf leaves the mode out would register the IPs.
func TestNewDisaggregatedClusterNeedsTheHostname(t *testing.T) {
	for name, conf := range map[string]string{"other settings": "http_port = 8030\n", "an empty file": "", "another value": "enable_fqdn_mode = yes\n"} {
		t.Run(name, func(t *testing.T) {
			w := newNodesWorld(t, &dv1.DorisDisaggregatedCluster{})
			w.setConf(conf)
			w.reinstall(func() {})
			w.expectBlocked(condition.ReasonFQDNModeRequired, "spec.feSpec: the fe.conf in ConfigMap fe-conf", "set enable_fqdn_mode = true in that fe.conf")
			key := client.ObjectKey{Namespace: "test", Name: "d-fe"}
			if err := w.api.Get(context.Background(), key, &appsv1.StatefulSet{}); client.IgnoreNotFound(err) != nil || err == nil {
				t.Errorf("the Operator created FE: %v", err)
			}
			w.setConf("enable_fqdn_mode = true\n" + conf)
			if name != "another value" {
				w.finish()
				w.expectReconciled()
			}
		})
	}
}

// heapMemory decides about the heap, and about nothing else in the JVM options of the user.
func TestHeapMemoryReplacesTheHeapInTheFile(t *testing.T) {
	eachNodesWorld(t, func(t *testing.T, w *nodesWorld) {
		expect := func(when, options string) {
			t.Helper()
			if got := w.nodes["d-fe-0"].settings["JAVA_OPTS_FOR_JDK_17"]; got != options {
				t.Errorf("%s: FE has the options %s, want %s", when, got, options)
			}
		}
		w.setConf("enable_fqdn_mode = true\n" + `JAVA_OPTS_FOR_JDK_17="-Dfirst=1 -Xmx4096m -Xms4096m -Dlast=2"` + "\n")
		w.change(func() { w.setMemory("8Gi") })
		w.finish()
		w.expectReconciled()
		expect("without heapMemory", `"-Dfirst=1 -Xmx4096m -Xms4096m -Dlast=2"`)

		w.change(func() { w.setHeap("2Gi") })
		w.finish()
		w.expectReconciled()
		expect("with heapMemory", `"-Xms2048m -Xmx2048m -Dfirst=1 -Dlast=2"`)

		// A wrong size changes nothing for the FE, also if it starts again.
		w.change(func() { w.setHeap("8Gi") })
		w.finish()
		w.expectBlocked(condition.ReasonInvalidConfiguration, "spec.feSpec.heapMemory", "limits.memory")
		w.again("d-fe-0")
		expect("with a wrong heapMemory", `"-Xms2048m -Xmx2048m -Dfirst=1 -Dlast=2"`)
		w.change(func() { w.setHeap("3Gi") })
		w.finish()
		w.expectReconciled()
		expect("with the corrected heapMemory", `"-Xms3072m -Xmx3072m -Dfirst=1 -Dlast=2"`)
	})
}
