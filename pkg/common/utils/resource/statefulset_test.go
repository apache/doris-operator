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
package resource

import (
	"slices"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func Test_NewStatefulset(t *testing.T) {
	cts := []v1.ComponentType{v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker}
	for _, ct := range cts {
		st := NewStatefulSet(dcr, map[string]interface{}{}, ct)
		wantName := dcr.Name + "-" + string(ct)
		if st.Name != wantName || st.Spec.Template.Name != wantName {
			t.Errorf("%s StatefulSet and template names = %q and %q, want %q", ct, st.Name, st.Spec.Template.Name, wantName)
		}
		if want := v1.GenerateInternalCommunicateServiceName(dcr, ct); st.Spec.ServiceName != want {
			t.Errorf("%s StatefulSet service name = %q, want %q", ct, st.Spec.ServiceName, want)
		}
	}
}

func Test_StatefulsetSetDeepEqual(t *testing.T) {
	nst := &appv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				"name":      "test",
				"namespace": "default",
			},
		},
		Spec: appv1.StatefulSetSpec{
			Replicas: GetInt32Pointer(1),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fe",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Image: "apache/doris:fe-4.1.6",
							Env:   buildEnvFromPod(),
							Name:  "fe",
						},
					},
				},
			},
		},
	}

	ost := nst.DeepCopy()
	envNotEqualNst := nst.DeepCopy()
	envNotEqualOst := nst.DeepCopy()
	envNotEqualOst.Spec.Template.Spec.Containers[0].Env = append(envNotEqualOst.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  config_env_name,
		Value: config_env_path,
	})

	annoExistEqualNst := nst.DeepCopy()
	annoExistEqualNst.Annotations = map[string]string{
		v1.ComponentResourceHash: "123456",
	}
	annoExistEqualOst := nst.DeepCopy()
	annoExistEqualOst.Annotations = map[string]string{
		v1.ComponentResourceHash: "123456",
	}

	nsts := []*appv1.StatefulSet{nst, envNotEqualNst, annoExistEqualNst}
	osts := []*appv1.StatefulSet{ost, envNotEqualOst, annoExistEqualOst}
	// Harmless legacy duplicates are compared against live fields, without requiring a hash annotation.
	ress := []bool{true, true, true}
	for i := 0; i < len(nsts); i++ {
		res := StatefulSetDeepEqual(nsts[i], osts[i], false)
		if res != ress[i] {
			t.Errorf("statefulsetDeepEqual failed in index %d", i)
		}
	}
}
func TestLegacyCompatibilityDoesNotHideNewConfigEnv(t *testing.T) {
	old := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "fe", Namespace: "test"}, Spec: appv1.StatefulSetSpec{Replicas: GetInt32Pointer(1), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "fe", Image: "fe:test", Env: []corev1.EnvVar{{Name: "A", Value: "value"}}}}}}}}
	desired := old.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Env = append(desired.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: config_env_name, Value: config_env_path})
	if StatefulSetDeepEqual(desired, old, false) {
		t.Fatal("legacy compatibility hid a newly configured environment variable")
	}
}

func TestLegacyReadinessProbe(t *testing.T) {
	const dns = `host=$(hostname -f); (getent hosts "$host" >/dev/null 2>&1 || nslookup "$host" >/dev/null 2>&1) && `
	const curl = "curl --fail --silent --output /dev/null "
	const tls = "--cacert /ca --cert /cert --key /key "
	config := map[string]interface{}{TLS_CA_CERTIFICATE_PATH_KEY: "/ca", TLS_CERTIFICATE_PATH_KEY: "/cert", TLS_PRIVATE_KEY_PATH_KEY: "/key"}
	spaces := map[string]interface{}{TLS_CA_CERTIFICATE_PATH_KEY: "/ca ", TLS_CERTIFICATE_PATH_KEY: "/cert\t", TLS_PRIVATE_KEY_PATH_KEY: " /key "}
	cases := []struct {
		name   string
		probe  *corev1.Probe
		script string
	}{
		{"fqdn", buildFQDNReadinessExecProbe("false", nil, 8030, "/health"), dns + curl + "http://$host:8030/health"},
		{"fqdn_tls", buildFQDNReadinessExecProbe("true", config, 8030, "/health"), dns + curl + tls + "https://$host:8030/health"},
		{"localhost_tls", buildTLSReadinessExecProbe(config, 8030, "/health"), curl + tls + "https://localhost:8030/health"},
		{"fqdn_tls_spaces", buildFQDNReadinessExecProbe("true", spaces, 8030, "/health"), dns + curl + "--cacert /ca  --cert /cert\t --key  /key  https://$host:8030/health"},
		{"localhost_tls_spaces", buildTLSReadinessExecProbe(spaces, 8030, "/health"), curl + "--cacert /ca  --cert /cert\t --key  /key  https://localhost:8030/health"},
	}
	for _, tc := range cases {
		for _, scenario := range []struct {
			name                        string
			scale, duplicate, partition bool
		}{
			{name: "upgrade"}, {name: "scale", scale: true}, {name: "upgrade_with_duplicates", duplicate: true},
			{name: "scale_with_duplicates", scale: true, duplicate: true}, {name: "partition", partition: true},
		} {
			t.Run(tc.name+"/"+scenario.name, func(t *testing.T) {
				desired := NewStatefulSet(dcr, nil, v1.Component_FE)
				desired.Spec.Template.Spec.Containers = []corev1.Container{{Name: string(v1.Component_FE)}}
				env := corev1.EnvVar{Name: config_env_name, Value: config_env_path}
				c := &desired.Spec.Template.Spec.Containers[0]
				c.Env = []corev1.EnvVar{env}
				c.ReadinessProbe = tc.probe.DeepCopy()
				live := desired.DeepCopy()
				old := &live.Spec.Template.Spec.Containers[0]
				old.ReadinessProbe.Exec.Command = []string{"bash", "-c", tc.script}
				if scenario.duplicate {
					old.Env = append(old.Env, env)
				}
				if scenario.scale {
					live.Spec.Replicas = GetInt32Pointer(1)
					desired.Spec.Replicas = GetInt32Pointer(2)
				}
				if scenario.partition {
					live.Spec.UpdateStrategy.RollingUpdate.Partition = GetInt32Pointer(1)
				}
				if got, want := StatefulSetDeepEqual(&desired, live, false), !scenario.scale && !scenario.partition; got != want {
					t.Fatalf("equal = %v, want %v", got, want)
				}
				c = &desired.Spec.Template.Spec.Containers[0]
				if !slices.Equal(c.ReadinessProbe.Exec.Command, old.ReadinessProbe.Exec.Command) || !slices.Equal(c.Env, old.Env) {
					t.Fatal("live probe and env were not preserved")
				}
			})
		}
	}
}

// 26.0.1 used the probe for FQDN mode if it could not read the configuration
// file. The HTTP probe checks the same address.
func TestLegacyReadinessProbeOfUnreadConfig(t *testing.T) {
	const script = `host=$(hostname -f); (getent hosts "$host" >/dev/null 2>&1 || nslookup "$host" >/dev/null 2>&1) && curl --fail --silent --output /dev/null http://$host:8030/api/health`
	probe := func(port int, path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt(port)}}}
	}
	for name, tc := range map[string]struct {
		desired *corev1.Probe
		kept    bool
	}{
		"same address": {probe(8030, HEALTH_API_PATH), true},
		"other port":   {probe(8130, HEALTH_API_PATH), false},
		"other path":   {probe(8030, "/api/ready"), false},
	} {
		live := newReadinessExecProbe([]string{"bash", "-c", script})
		if kept := preserveLegacyReadinessCommand(tc.desired, live); kept != tc.kept || kept != equality.Semantic.DeepEqual(tc.desired.ProbeHandler, live.ProbeHandler) {
			t.Errorf("%s: kept %t, want %t: %+v", name, kept, tc.kept, tc.desired.ProbeHandler)
		}
	}
}

func TestLegacyReadinessProbeWithTemplateChange(t *testing.T) {
	const script = `host=$(hostname -f); (getent hosts "$host" >/dev/null 2>&1 || nslookup "$host" >/dev/null 2>&1) && curl --fail --silent --output /dev/null --cacert /ca --cert /cert --key /key https://$host:8030/health`
	config := map[string]interface{}{TLS_CA_CERTIFICATE_PATH_KEY: "/ca", TLS_CERTIFICATE_PATH_KEY: "/cert", TLS_PRIVATE_KEY_PATH_KEY: "/key"}
	for _, tc := range []struct {
		name   string
		change func(c, live *corev1.Container)
	}{
		{"port", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[7] = "8040" }},
		{"path", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[8] = "/other" }},
		{"ca", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[4] = "/new-ca" }},
		{"cert", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[5] = "/new-cert" }},
		{"key", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[6] = "/new-key" }},
		{"image", func(c, l *corev1.Container) { c.Image = "changed" }},
		{"probe_period", func(c, l *corev1.Container) { c.ReadinessProbe.PeriodSeconds++ }},
		{"live_command", func(c, l *corev1.Container) { l.ReadinessProbe.Exec.Command[2] += " --insecure" }},
		{"desired_command", func(c, l *corev1.Container) { c.ReadinessProbe.Exec.Command[2] += " " }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired := NewStatefulSet(dcr, nil, v1.Component_BE)
			desired.Spec.Template.Spec.Containers = []corev1.Container{{Name: string(v1.Component_BE)}}
			c := &desired.Spec.Template.Spec.Containers[0]
			// Without a volume for its data, a BE keeps the probe of the live template.
			c.VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: be_storage_path}}
			desired.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
			c.ReadinessProbe = buildFQDNReadinessExecProbe("true", config, 8030, "/health")
			live := desired.DeepCopy()
			old := &live.Spec.Template.Spec.Containers[0]
			old.ReadinessProbe.Exec.Command = []string{"bash", "-c", script}
			tc.change(c, old)
			want := slices.Clone(c.ReadinessProbe.Exec.Command)
			if StatefulSetDeepEqual(&desired, live, false) {
				t.Fatal("template change must trigger update")
			}
			if got := desired.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec.Command; !slices.Equal(got, want) {
				t.Fatalf("desired probe changed to %q", got)
			}
		})
	}
}

func TestStatefulSetServiceAccountAlias(t *testing.T) {
	desired := &appv1.StatefulSet{}
	desired.Spec.Template.Spec.ServiceAccountName = "nodes"
	live := desired.DeepCopy()
	live.Spec.Template.Spec.DeprecatedServiceAccount = "nodes"
	if !StatefulsetDeepEqualWithKey(desired, live, "hash", false) {
		t.Fatal("the API server's serviceAccount alias must not trigger an update")
	}
	RecordTemplate(desired, live, live)
	for _, account := range []string{"other", ""} {
		next := desired.DeepCopy()
		next.Spec.Template.Spec.ServiceAccountName = account
		if StatefulSetDeepEqual(next, live, false) {
			t.Fatalf("missed a real change to serviceAccountName %q", account)
		}
	}
}
