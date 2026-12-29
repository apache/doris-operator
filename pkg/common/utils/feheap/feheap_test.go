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

package feheap

import (
	"context"
	"reflect"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/internal/testcontainer"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testClient(objects ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = dv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func testOwner(ddc bool) client.Object {
	meta := metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "cluster-uid"}
	if ddc {
		return &dv1.DorisDisaggregatedCluster{ObjectMeta: meta}
	}
	return &v1.DorisCluster{ObjectMeta: meta}
}

func TestPolicySurvivesWorkloadRecreation(t *testing.T) {
	for _, ddc := range []bool{false, true} {
		for _, scenario := range []string{"new", "status", "conditions", "legacy-owner", "foreign-owner", "recreated", "replaced", "fixed-heap"} {
			t.Run(map[bool]string{false: "dcr/", true: "ddc/"}[ddc]+scenario, func(t *testing.T) {
				owner := testOwner(ddc)
				st := testWorkload("8Gi")
				objects := []client.Object{owner}
				want := Auto
				switch scenario {
				case "status", "replaced":
					switch o := owner.(type) {
					case *v1.DorisCluster:
						o.Status.FEStatus = &v1.ComponentStatus{}
					case *dv1.DorisDisaggregatedCluster:
						o.Status.FEStatus = dv1.FEStatus{ClusterId: "existing"}
					}
					want = Legacy
				}
				switch scenario {
				case "conditions":
					// The Operator records conditions when a policy check
					// fails, before it saves the policy of a new cluster.
					blocked := []metav1.Condition{{Type: "Reconciled", Status: metav1.ConditionFalse, Reason: "InvalidConfiguration"}}
					switch o := owner.(type) {
					case *v1.DorisCluster:
						o.Status.Conditions = blocked
					case *dv1.DorisDisaggregatedCluster:
						o.Status.Conditions = blocked
					}
				case "legacy-owner", "foreign-owner":
					uid := owner.GetUID()
					if scenario == "foreign-owner" {
						uid = "other"
					} else {
						want = Legacy
					}
					st.OwnerReferences = []metav1.OwnerReference{{UID: uid}}
					objects = append(objects, st)
				case "recreated", "replaced", "fixed-heap":
					// Only the FE sizes its heap. An old cluster can have a
					// fixed size, and must not opt in with it.
					rendering := testOwner(ddc)
					rendering.SetAnnotations(map[string]string{PolicyAnnotation: Auto})
					var heap *resource.Quantity
					if want = Auto; scenario == "fixed-heap" {
						want, heap = Legacy, ptr.To(resource.MustParse("4Gi"))
					}
					if err := Prepare(rendering, st, heap); err != nil {
						t.Fatal(err)
					}
					if scenario == "replaced" {
						// An unreleased Operator wrote the StatefulSet.
						st = testWorkload("8Gi")
						st.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "prepare-fe-heap", Command: []string{"/bin/bash", "-ec",
							"adapt_heap JAVA_OPTS_FOR_JDK_17 '-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80' \"$FE_HEAP_PRESERVE_JDK17\"\n"}}}
					}
					st.OwnerReferences = []metav1.OwnerReference{{UID: owner.GetUID()}}
					for _, name := range []string{"cluster-be", "cluster-ms"} {
						other := st.DeepCopy()
						other.Name = name
						objects = append(objects, other)
					}
					objects = append(objects, st)
				}
				c := testClient(objects...)
				if err := EnsurePolicy(context.Background(), c, owner); err != nil {
					t.Fatal(err)
				}
				if owner.GetAnnotations()[PolicyAnnotation] != want {
					t.Fatalf("annotations: %v", owner.GetAnnotations())
				}
				if scenario == "legacy-owner" {
					if err := c.Delete(context.Background(), st); err != nil {
						t.Fatal(err)
					}
				}
				// Read back the persisted decision, as after an operator restart.
				reloaded := testOwner(ddc)
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(owner), reloaded); err != nil {
					t.Fatal(err)
				}
				if err := EnsurePolicy(context.Background(), c, reloaded); err != nil {
					t.Fatal(err)
				}
				if reloaded.GetAnnotations()[PolicyAnnotation] != want {
					t.Fatal("decision changed")
				}
			})
		}
	}
}

func TestExplicitPolicy(t *testing.T) {
	for _, policy := range []string{Auto, Legacy, "invalid"} {
		owner := testOwner(false)
		owner.SetAnnotations(map[string]string{PolicyAnnotation: policy})
		err := EnsurePolicy(context.Background(), testClient(owner), owner)
		if (err != nil) != (policy == "invalid") {
			t.Fatalf("policy %s: %v", policy, err)
		}
		if classified, ok := condition.From(err); err != nil && (!ok || classified.Waiting || classified.Reason != condition.ReasonInvalidConfiguration) {
			t.Fatalf("an invalid policy must block reconciliation as InvalidConfiguration: %v", err)
		}
	}
}

func testWorkload(limit string) *appsv1.StatefulSet {
	main := corev1.Container{Name: "fe", Image: "doris:test", ImagePullPolicy: corev1.PullIfNotPresent,
		Command: []string{"/opt/apache-doris/fe_entrypoint.sh"}, Args: []string{"$(FE_ADDR)"},
		Env:          []corev1.EnvVar{{Name: "DORIS_ROOT", Value: "/opt/apache-doris"}},
		VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/doris", ReadOnly: true}}}
	if limit != "" {
		main.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
	}
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cluster-fe", Namespace: "test"}, Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{main}, Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "user-config"}}}}},
	}}}}
}

func TestPrepareBoundaries(t *testing.T) {
	for _, scenario := range []string{"legacy", "unset-policy", "no-limit", "request-only", "direct-conf", "custom-root", "env-override"} {
		t.Run(scenario, func(t *testing.T) {
			owner := testOwner(false)
			owner.SetAnnotations(map[string]string{PolicyAnnotation: Auto})
			st := testWorkload("8Gi")
			switch scenario {
			case "legacy":
				owner.SetAnnotations(map[string]string{PolicyAnnotation: Legacy})
			case "unset-policy":
				owner.SetAnnotations(nil)
			case "no-limit", "request-only":
				st.Spec.Template.Spec.Containers[0].Resources.Limits = nil
				if scenario == "request-only" {
					st.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")}
				}
			case "direct-conf":
				st.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath = feHome + "/conf"
			case "custom-root":
				st.Spec.Template.Spec.Containers[0].Env[0].Value = "/custom"
			case "env-override":
				st.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "JAVA_OPTS", Value: "custom"}, {Name: "JAVA_OPTS_FOR_JDK_17", Value: "custom17"}}
			}
			before := st.DeepCopy()
			if err := Prepare(owner, st, nil); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, st) {
				t.Fatal("unchanged path mutated workload")
			}
		})
	}
}

func TestPrepareLimitsAndIdempotentRendering(t *testing.T) {
	for _, limit := range []string{"4Gi", "8Gi", "16Gi", "5000Mi"} {
		t.Run(limit, func(t *testing.T) {
			owner := testOwner(false)
			owner.SetAnnotations(map[string]string{PolicyAnnotation: Auto})
			st := testWorkload(limit)
			before := st.DeepCopy()
			if err := Prepare(owner, st, nil); err != nil {
				t.Fatal(err)
			}
			pod := st.Spec.Template.Spec
			wantHeap := map[string]string{"4Gi": "3276", "8Gi": "6553", "16Gi": "13107", "5000Mi": "4000"}[limit]
			if command := strings.Join(pod.Containers[0].Command, " "); !strings.Contains(command, "'-Xms"+wantHeap+"m -Xmx"+wantHeap+"m'") {
				t.Fatalf("wrong JDK8 heap for %s: %s", limit, command)
			}
			if len(pod.InitContainers) != 0 || pod.Volumes[0].ConfigMap.Name != "user-config" {
				t.Fatal("the user has other init containers or another ConfigMap")
			}
			if err := Prepare(owner, before, nil); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, st) {
				t.Fatal("re-render changed workload")
			}
		})
	}
}

func TestComposesWithRuntimePersistence(t *testing.T) {
	owner := testOwner(false).(*v1.DorisCluster)
	owner.SetAnnotations(map[string]string{PolicyAnnotation: Auto})
	owner.Spec.RuntimeConfigPersistence = &v1.RuntimeConfigPersistenceSpec{Enabled: true}
	st := testWorkload("8Gi")
	st.Spec.Template.Spec.Containers[0].VolumeMounts = append(st.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "log", MountPath: feHome + "/log"})
	st.Spec.Template.Spec.Volumes = append(st.Spec.Template.Spec.Volumes, corev1.Volume{Name: "log", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "logs"}}})
	if err := Prepare(owner, st, nil); err != nil {
		t.Fatal(err)
	}
	if err := runtimeconfig.Prepare(context.Background(), testClient(), owner, st, nil); err != nil {
		t.Fatal(err)
	}
	c := testContainer(t, imageConfig, "")
	c.Write("/var/lib/doris/config-source/fe_custom.conf", "test_override=true")
	c.Write(runtimeconfig.RuntimeDir+"/other", "")
	if output, err := c.Start(st.Spec.Template.Spec.Containers[0]); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if got := c.Read("/etc/doris/fe.conf"); !strings.Contains(got, "MaxRAMPercentage=80") || !strings.Contains(got, "custom_config_dir = "+runtimeconfig.RuntimeDir) {
		t.Fatalf("composed config: %s", got)
	}
	if got := c.Read(runtimeconfig.RuntimeDir + "/fe_custom.conf"); got != "test_override=true" {
		t.Fatalf("runtime override lost: %s", got)
	}
}

const imageConfig = `# image configuration
JAVA_OPTS="-Dfile.encoding=UTF-8 -Xms8192m -Xmx8192m -XX:+UseG1GC -Xloggc:$LOG_DIR/fe.gc.log.$CUR_DATE"
JAVA_OPTS_FOR_JDK_17="-Dfile.encoding=UTF-8 -Xmx8192m -Xms8192m -XX:+HeapDumpOnOutOfMemoryError --add-opens=java.base/java.lang=ALL-UNNAMED -Xlog:gc*:$LOG_DIR/fe.gc.log.$CUR_DATE:time"
http_port=8030
`

// testContainer returns an FE container with the fe.conf of the image, and with the one of the
// user if there is one.
func testContainer(t *testing.T, image, own string) *testcontainer.Container {
	t.Helper()
	files := map[string]string{feHome + "/conf/fe.conf": image}
	if own != "" {
		files["/var/lib/doris/config-source/fe.conf"] = own
	}
	return testcontainer.New(t, files, map[string]string{"/etc/doris": operatorresource.PreparedConfigDir})
}

// startedWith returns the fe.conf with which FE starts.
func startedWith(t *testing.T, st *appsv1.StatefulSet, image, own string) string {
	t.Helper()
	c := testContainer(t, image, own)
	if output, err := c.Start(st.Spec.Template.Spec.Containers[0]); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	return c.Read("/etc/doris/fe.conf")
}

func automaticHeapConf(t *testing.T, image, own, limit string) string {
	t.Helper()
	owner, st := testOwner(false), testWorkload(limit)
	owner.SetAnnotations(map[string]string{PolicyAnnotation: Auto})
	if err := Prepare(owner, st, nil); err != nil {
		t.Fatal(err)
	}
	return startedWith(t, st, image, own)
}

func TestScriptAdaptsImageDefaults(t *testing.T) {
	for limit, heap := range map[string]string{"4Gi": "3276", "8Gi": "6553", "16Gi": "13107"} {
		got := automaticHeapConf(t, imageConfig, "", limit)
		for _, want := range []string{"-Xms" + heap + "m -Xmx" + heap + "m", "-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80", "--add-opens=java.base/java.lang=ALL-UNNAMED", "$LOG_DIR/fe.gc.log.$CUR_DATE", "http_port=8030"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %s", want, got)
			}
		}
		if strings.Count(got, "-Xms") != 1 || strings.Count(got, "-Xmx") != 1 {
			t.Fatalf("unexpected extra fixed heap flags: %s", got)
		}
	}
}

func TestScriptPreservesUserJVMSettings(t *testing.T) {
	for _, source := range []string{
		"JAVA_OPTS_FOR_JDK_17=\"-Xms8192m -Xmx8192m -Dcustom=true\"\nhttp_port=18030\n",
		"JAVA_OPTS_FOR_JDK_17='-XX:InitialRAMPercentage=10 -XX:MaxRAMPercentage=60'\n",
		"JAVA_OPTS=\"-Xmx512m\"\nJAVA_OPTS_FOR_JDK_17=\"-Xmx1g\"\n",
		"JAVA_OPTS_FOR_JDK_17=\n",
	} {
		got := automaticHeapConf(t, imageConfig, source, "4Gi")
		for _, line := range strings.Split(strings.TrimSpace(source), "\n") {
			if !strings.Contains(got, line) {
				t.Fatalf("user setting lost: %s in %s", line, got)
			}
		}
		if strings.Contains(got, "MaxRAMPercentage=80") {
			t.Fatal("overwrote user JDK17 settings")
		}
	}
}

func TestScriptFillsMissingJVMSettings(t *testing.T) {
	got := automaticHeapConf(t, imageConfig, "# JAVA_OPTS=ignored\nhttp_port=18030\ncustom_config_dir=/custom\n", "4Gi")
	if !strings.Contains(got, "-Xms3276m -Xmx3276m") || !strings.Contains(got, "MaxRAMPercentage=80") || !strings.Contains(got, "custom_config_dir=/custom") || !strings.Contains(got, "http_port=18030") {
		t.Fatal(got)
	}
	// JDK 8 images need not contain JDK 17 options; do not create an incomplete entry.
	got = automaticHeapConf(t, "JAVA_OPTS='-Xmx8192m -XX:+UseG1GC'\n", "", "4Gi")
	if strings.Contains(got, "JAVA_OPTS_FOR_JDK_17") || !strings.Contains(got, "-Xms3276m -Xmx3276m") {
		t.Fatal(got)
	}
}

func TestFixedHeap(t *testing.T) {
	for _, policy := range []string{Auto, Legacy} {
		t.Run(policy, func(t *testing.T) {
			owner := testOwner(false)
			owner.SetAnnotations(map[string]string{PolicyAnnotation: policy})
			st := testWorkload("8Gi")
			if err := Prepare(owner, st, ptr.To(resource.MustParse("1.5Gi"))); err != nil {
				t.Fatal(err)
			}
			if owner.GetAnnotations()[PolicyAnnotation] != policy {
				t.Fatal("fixed heap changed default policy")
			}
			got := startedWith(t, st, imageConfig, "enable_fqdn_mode=true\n")
			if strings.Count(got, "-Xms1536m -Xmx1536m") != 2 || strings.Contains(got, "8192m") || strings.Contains(got, "RAMPercentage=") {
				t.Fatal(got)
			}
			for _, flag := range []string{"-XX:+UseG1GC", "--add-opens=java.base/java.lang=ALL-UNNAMED", "enable_fqdn_mode=true"} {
				if !strings.Contains(got, flag) {
					t.Fatalf("missing %s in %s", flag, got)
				}
			}
			restored, want := testWorkload("8Gi"), testWorkload("8Gi")
			if err := Prepare(owner, restored, nil); err != nil {
				t.Fatal(err)
			}
			if policy == Legacy && !reflect.DeepEqual(restored, want) || policy == Auto && !strings.Contains(startedWith(t, restored, imageConfig, ""), "MaxRAMPercentage=80") {
				t.Fatal("removing heapMemory did not restore the recorded policy")
			}
		})
	}
}

// heapMemory wins over a heap in the fe.conf of the user. The rest of the options stays.
func TestFixedHeapReplacesTheHeapOfTheUser(t *testing.T) {
	st := testWorkload("8Gi")
	if err := Prepare(testOwner(true), st, ptr.To(resource.MustParse("2Gi"))); err != nil {
		t.Fatal(err)
	}
	const heap = "-Xms2048m -Xmx2048m"
	for own, want := range map[string]string{
		`JAVA_OPTS_FOR_JDK_17="-Dfirst=1 -Xmx8192m -Xms8192m -Dlast=$LOG_DIR"`:             `JAVA_OPTS_FOR_JDK_17="` + heap + ` -Dfirst=1 -Dlast=$LOG_DIR"`,
		`  JAVA_OPTS_FOR_JDK_17 = '-Xmx8g' # my heap`:                                      `  JAVA_OPTS_FOR_JDK_17 = '` + heap + `' # my heap`,
		`JAVA_OPTS_FOR_JDK_17=-Xmx8g`:                                                      `JAVA_OPTS_FOR_JDK_17=` + heap,
		`JAVA_OPTS_FOR_JDK_17="-XX:MaxRAMPercentage=60 -XX:InitialRAMPercentage=10 -Da=b"`: `JAVA_OPTS_FOR_JDK_17="` + heap + ` -Da=b"`,
		`JAVA_OPTS_FOR_JDK_17="-XX:MaxHeapSize=8g -XX:InitialHeapSize=8g -Xmn1g"`:          `JAVA_OPTS_FOR_JDK_17="` + heap + ` -Xmn1g"`,
		`JAVA_OPTS_FOR_JDK_17=""`:                                                          `JAVA_OPTS_FOR_JDK_17="` + heap + ` "`,
	} {
		got := startedWith(t, st, imageConfig, "enable_fqdn_mode=true\n"+own+"\nhttp_port=8030\n")
		if !strings.HasPrefix(got, "enable_fqdn_mode=true\n"+want+"\nhttp_port=8030\n") {
			t.Errorf("%s: got\n%s\nwant\n%s", own, got, want)
		}
		if !strings.Contains(got, `JAVA_OPTS="`+heap) {
			t.Errorf("%s: no heap for JDK 8 in\n%s", own, got)
		}
	}
}

func TestInvalidFixedHeap(t *testing.T) {
	for _, tc := range []struct{ name, heap, limit string }{
		{"zero", "0", "8Gi"}, {"negative", "-1Mi", "8Gi"},
		{"fractional", "1.5Mi", "8Gi"}, {"rounded", "1048575.9", "8Gi"},
		{"limit", "8Gi", "8Gi"}, {"over", "9Gi", "8Gi"}, {"missing-limit", "4Gi", ""},
		{"env", "4Gi", "8Gi"}, {"direct", "4Gi", "8Gi"}, {"reserved volume", "4Gi", "8Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testWorkload(tc.limit)
			main := &st.Spec.Template.Spec.Containers[0]
			if tc.name == "env" {
				main.Env = append(main.Env, corev1.EnvVar{Name: "JAVA_OPTS", Value: "-Xmx1g"})
			}
			if tc.name == "direct" {
				main.VolumeMounts[0].MountPath = feHome + "/conf"
			}
			want := "heapMemory"
			if tc.name == "reserved volume" {
				want = "doris-config-prepared"
				st.Spec.Template.Spec.Volumes = append(st.Spec.Template.Spec.Volumes, corev1.Volume{Name: want})
			}
			before := st.DeepCopy()
			heap := resource.MustParse(tc.heap)
			err := Prepare(testOwner(true), st, &heap)
			if c, ok := condition.From(err); !ok || c.Waiting || c.Reason != condition.ReasonInvalidConfiguration || !strings.Contains(err.Error(), want) || !reflect.DeepEqual(before, st) {
				t.Fatalf("expected configuration block without mutation, got %v", err)
			}
		})
	}
}
