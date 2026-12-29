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

package fe

import (
	"context"
	"crypto/sha1"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	corev1 "k8s.io/api/core/v1"
	kr "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func rootTestCluster() *v1.DorisCluster {
	return &v1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns", UID: "test-uid"},
		Spec: v1.DorisClusterSpec{FeSpec: &v1.FeSpec{
			InitialRootPasswordSecretProviderClass: "fe.bootstrap",
			BaseSpec: v1.BaseSpec{
				Image: "fe:test", ImagePullPolicy: corev1.PullAlways, Replicas: ptr.To(int32(1)),
				ContainerSecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001))},
				ResourceRequirements:     corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: kr.MustParse("4Gi")}},
			},
		}},
	}
}

func TestInitialRootPasswordOptIn(t *testing.T) {
	for _, mode := range []string{"passwordless", "authSecret", "adminUser"} {
		t.Run(mode, func(t *testing.T) {
			fc, _ := newFeController(t)
			cluster := rootTestCluster()
			fe := cluster.Spec.FeSpec
			fe.InitialRootPasswordSecretProviderClass = ""
			fe.ContainerSecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
			config := map[string]interface{}{}
			if mode != "passwordless" {
				fe.ConfigMapInfo.ConfigMapName = "fe-config"
				config["initial_root_password"] = "existing"
				if mode == "authSecret" {
					cluster.Spec.AuthSecret = "existing-management"
				} else {
					cluster.Spec.AdminUser = &v1.AdminUser{Name: "root", Password: "existing"}
				}
			}
			old := fc.buildFEStatefulSet(cluster, config)
			fc, _ = newFeController(t, &old, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-config", Namespace: "ns"}})
			got, err := fc.RenderStatefulSet(context.Background(), cluster, config)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Spec.Template.Spec, old.Spec.Template.Spec) {
				t.Fatal("upgrade changed an existing FE Pod spec without a class reference")
			}
		})
	}
}

func TestInitialRootPasswordMounts(t *testing.T) {
	for _, mode := range []string{"image", "configmap", "heap and runtime"} {
		t.Run(mode, func(t *testing.T) {
			fc, _ := newFeController(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-config", Namespace: "ns"}})
			cluster := rootTestCluster()
			fe := cluster.Spec.FeSpec
			cluster.Spec.AuthSecret = "management"
			if mode != "image" {
				fe.ConfigMapInfo.ConfigMapName = "fe-config"
			}
			if mode == "heap and runtime" {
				cluster.Annotations = map[string]string{feheap.PolicyAnnotation: feheap.Auto}
				cluster.Spec.RuntimeConfigPersistence = &v1.RuntimeConfigPersistenceSpec{Enabled: true}
				fe.PersistentVolumes = []v1.PersistentVolume{{Name: "meta", MountPath: "/opt/apache-doris/fe/doris-meta", PVCProvisioner: v1.PVCProvisionerStatefulSet}}
			}
			st, err := fc.RenderStatefulSet(context.Background(), cluster, nil)
			if err != nil {
				t.Fatal(err)
			}
			pod := st.Spec.Template.Spec
			main := pod.Containers[0]
			init := pod.InitContainers[len(pod.InitContainers)-1]
			if init.Name != rootInitName || init.Image != main.Image || init.ImagePullPolicy != main.ImagePullPolicy ||
				!reflect.DeepEqual(init.Resources, main.Resources) || !reflect.DeepEqual(init.SecurityContext, resource.UnprivilegedInitSecurityContext(main.SecurityContext)) {
				t.Fatal("expected the final init to use the unprivileged FE identity, resources and image")
			}
			volumes := map[string]corev1.Volume{}
			for _, v := range pod.Volumes {
				volumes[v.Name] = v
			}
			csi := volumes[rootSecretVolume].CSI
			if csi == nil || csi.Driver != "secrets-store.csi.k8s.io" || !ptr.Deref(csi.ReadOnly, false) ||
				!reflect.DeepEqual(csi.VolumeAttributes, map[string]string{"secretProviderClass": "fe.bootstrap"}) {
				t.Fatalf("incorrect CSI source: %+v", csi)
			}
			if v := volumes[rootConfigVolume].EmptyDir; v == nil || v.Medium != corev1.StorageMediumMemory {
				t.Fatal("prepared configuration must be memory backed")
			}
			for _, c := range slices.Concat(pod.InitContainers[:len(pod.InitContainers)-1], pod.Containers) {
				for _, m := range c.VolumeMounts {
					if m.Name == rootSecretVolume {
						t.Fatalf("plaintext exposed to %s", c.Name)
					}
				}
			}
			if !slices.Contains(main.VolumeMounts, corev1.VolumeMount{Name: rootConfigVolume, MountPath: "/etc/doris", ReadOnly: true}) ||
				!slices.ContainsFunc(main.VolumeMounts, func(m corev1.VolumeMount) bool {
					return m.MountPath == "/etc/basic_auth" && volumes[m.Name].Secret.SecretName == "management"
				}) {
				t.Fatal("missing prepared config or independent management credentials")
			}
			mounts := map[string]corev1.VolumeMount{}
			for _, m := range init.VolumeMounts {
				mounts[m.MountPath] = m
				if m.MountPath == "/etc/basic_auth" || (m.Name != rootConfigVolume && !m.ReadOnly) {
					t.Fatalf("unexpected init mount: %+v", m)
				}
			}
			if mounts["/root-credentials"].Name != rootSecretVolume || mounts["/root-prepared"].Name != rootConfigVolume {
				t.Fatal("missing credential input or config output")
			}
			want := map[string]string{"image": "", "configmap": "fe-config", "heap and runtime": "runtime-config-prepared"}
			if mounts["/root-source"].Name != want[mode] {
				t.Fatal("wrong config source")
			}
			if mode == "heap and runtime" && (mounts[runtimeconfig.RuntimeDir].SubPathExpr == "" || pod.InitContainers[len(pod.InitContainers)-2].Name != "prepare-runtime-config") {
				t.Fatal("did not compose with persistent runtime overrides")
			}
		})
	}
}

func TestInitialRootPasswordInvalidConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*v1.FeSpec)
	}{
		{"conflict", nil},
		{"other namespace", func(fe *v1.FeSpec) { fe.InitialRootPasswordSecretProviderClass = "other/creds" }},
		{"reserved volume", func(fe *v1.FeSpec) { fe.ConfigMapInfo.ConfigMapName = rootSecretVolume }},
		{"dynamic source", func(fe *v1.FeSpec) {
			fe.EnvVars = []corev1.EnvVar{{Name: "CONFIGMAP_MOUNT_PATH", ValueFrom: &corev1.EnvVarSource{}}}
		}},
		{"masked configuration", func(fe *v1.FeSpec) {
			fe.ConfigMapInfo.ConfigMaps = []v1.MountConfigMapInfo{{ConfigMapName: "direct", MountPath: "/opt/apache-doris/fe/conf"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := rootTestCluster()
			config := map[string]interface{}{}
			if tc.mutate != nil {
				tc.mutate(cluster.Spec.FeSpec)
			} else {
				config["initial_root_password"] = "never-echo-this"
			}
			var configMaps []client.Object
			for _, ref := range resource.GetMountConfigMapInfo(cluster.Spec.FeSpec.ConfigMapInfo) {
				configMaps = append(configMaps, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ref.ConfigMapName, Namespace: "ns"}})
			}
			fc, _ := newFeController(t, configMaps...)
			st, err := fc.RenderStatefulSet(context.Background(), cluster, config)
			if reason, ok := condition.From(err); !ok || reason.Reason != condition.ReasonInvalidConfiguration || st != nil || strings.Contains(err.Error(), "never-echo-this") {
				t.Fatalf("expected a safe configuration error, got %v", err)
			}
		})
	}
}

// Execute the embedded script against disposable mounts. Compare with an
// independent implementation, including binary first-stage hashes and whitespace.
func TestInitialRootPasswordScript(t *testing.T) {
	const secret = "  p@$$(echo bad) '\"\\*  密码  "
	const user = "root"
	const dorisHash = "*A00C34073A26B40AB4307650BFB9309D6BFA6999" // root@123
	const base = "# initial_root_password = ignored\nquery_port = 9030"
	const conflict = "  initial_root_password = never-echo-this"
	for _, tc := range []struct {
		name, username, password, passwordHash string
		source, custom, runtime                string
		want                                   string
	}{
		{name: "image defaults", username: user, password: "root@123", want: "root@123"},
		{name: "precomputed", username: user, passwordHash: dorisHash, want: "root@123"},
		{name: "lowercase hash", username: user, passwordHash: strings.ToLower(dorisHash) + "\r\n", source: base, want: "root@123"},
		{name: "hash shaped plaintext", username: user, password: dorisHash, want: dorisHash},
		{name: "both inputs", username: user, password: secret, passwordHash: dorisHash},
		{name: "empty hash and password", username: user, password: secret, passwordHash: "<empty>"},
		{name: "hash without username", passwordHash: dorisHash},
		{name: "hash for other user", username: "not-root", passwordHash: dorisHash},
		{name: "empty hash", username: user, passwordHash: "<empty>"},
		{name: "plaintext in hash file", username: user, passwordHash: secret},
		{name: "missing star", username: user, passwordHash: dorisHash[1:]},
		{name: "short hash", username: user, passwordHash: dorisHash[:40]},
		{name: "long hash", username: user, passwordHash: dorisHash + "0"},
		{name: "invalid hex", username: user, passwordHash: dorisHash[:40] + "G"},
		{name: "hash with space", username: user, passwordHash: dorisHash + " "},
		{name: "hash with NUL", username: user, passwordHash: dorisHash + "\x00"},
		{name: "hash with extra setting", username: user, passwordHash: dorisHash + "\nquery_port=1"},
		{name: "hash and config conflict", username: user, passwordHash: dorisHash, source: conflict},
		{name: "special characters", username: user + "\n", password: secret + "\r\n", source: base, want: secret},
		{name: "prepared", username: user, password: secret, source: base + "\ncustom_config_dir = " + runtimeconfig.RuntimeDir, runtime: "max_connection=100", want: secret},
		{name: "missing username", password: secret},
		{name: "missing password", username: user},
		{name: "empty password", username: user, password: "<empty>"},
		{name: "wrong user", username: "not-root", password: secret},
		{name: "blank", username: user, password: "  \t\n"},
		{name: "multiline", username: user, password: secret + "\nmore"},
		{name: "extra newline", username: user, password: secret + "\n\r\n"},
		{name: "NUL", username: user, password: secret + "\x00tail"},
		{name: "config changed", username: user, password: secret, source: conflict},
		{name: "empty assignment", username: user, password: secret, source: "initial_root_password="},
		{name: "custom override", username: user, password: secret, custom: "initial_root_password: never-echo-this"},
		{name: "CR separated override", username: user, password: secret, custom: "max_connection=100\r" + conflict},
		{name: "escaped key", username: user, password: secret, custom: "initial_root_pass\\u0077ord=never-echo-this"},
		{name: "runtime override", username: user, password: secret, source: "custom_config_dir = " + runtimeconfig.RuntimeDir, runtime: conflict},
		{name: "unknown overrides", username: user, password: secret, source: "custom_config_dir=/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if content == "" {
					return
				}
				if content == "<empty>" {
					content = ""
				}
				if err := os.MkdirAll(filepath.Dir(root+name), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(root+name, []byte(content), 0444); err != nil {
					t.Fatal(err)
				}
			}
			write("/root-credentials/username", tc.username)
			write("/root-credentials/password", tc.password)
			write("/root-credentials/passwordHash", tc.passwordHash)
			write("/opt/apache-doris/fe/conf/fe.conf", base)
			source := strings.ReplaceAll(tc.source, runtimeconfig.RuntimeDir, root+runtimeconfig.RuntimeDir)
			write("/root-source/fe.conf", source)
			write("/root-source/fe_custom.conf", tc.custom)
			write(runtimeconfig.RuntimeDir+"/fe_custom.conf", tc.runtime)
			out := root + "/root-prepared"
			if err := os.Mkdir(out, 0700); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("/root-", root+"/root-", "/opt/apache-doris", root+"/opt/apache-doris", runtimeconfig.RuntimeDir, root+runtimeconfig.RuntimeDir).Replace(initialPasswordScript)
			if tc.passwordHash != "" && tc.want != "" {
				// A precomputed hash must work even when the image has no OpenSSL.
				script = "openssl() { return 127; }\n" + script
			}
			first := sha1.Sum([]byte(tc.want))
			want := fmt.Sprintf("*%X", sha1.Sum(first[:]))
			for attempt := 0; attempt < 2; attempt++ {
				log, err := exec.Command("bash", "-ec", script).CombinedOutput()
				for _, value := range []string{secret, "not-root", "never-echo-this", want, dorisHash[1:], strings.TrimSpace(tc.passwordHash)} {
					if value != "" && strings.Contains(strings.ToUpper(string(log)), strings.ToUpper(value)) {
						t.Fatal("initializer printed sensitive data")
					}
				}
				if tc.want == "" {
					if err == nil {
						t.Fatal("invalid input allowed FE startup")
					}
					return
				}
				if err != nil {
					t.Fatalf("preparation failed: %v: %s", err, log)
				}
				conf := out + "/fe.conf"
				data, err := os.ReadFile(conf)
				expected := source
				if expected == "" {
					expected = base
				}
				if err != nil || string(data) != "initial_root_password = "+want+"\n"+expected {
					t.Fatal("incorrect hash or modified startup settings")
				}
				if info, err := os.Stat(conf); err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("prepared configuration must be private")
				}
			}
		})
	}
}
