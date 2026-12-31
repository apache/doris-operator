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

package resource

import (
	"slices"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func recordedStatefulSet() *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "be", Generation: 2, Annotations: map[string]string{v1.ComponentResourceHash: "v2-hash"}},
		Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{}, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "be", Image: "be:1"}}, TerminationGracePeriodSeconds: ptr.To(int64(200)),
			Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 20}}}}}}},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 1, UpdateRevision: "new"},
	}
}

func TestTemplateRecordNamesKeptSettings(t *testing.T) {
	desired, live := recordedStatefulSet(), recordedStatefulSet()
	pod := &live.Spec.Template.Spec
	pod.TerminationGracePeriodSeconds = ptr.To(int64(120))
	pod.NodeSelector = map[string]string{"kubernetes.io/arch": "arm64"}
	pod.SecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(int64(1000))}
	pod.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = []corev1.PodAffinityTerm{{TopologyKey: "kubernetes.io/hostname"}}
	if kept := KeptSettings(live); kept != nil {
		t.Fatalf("kept %q before the takeover", kept)
	}
	RecordTemplate(desired, live, live)
	const want = `{"writer":"v2-hash","kept":{"spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution":null,"spec.nodeSelector":null,"spec.securityContext.fsGroup":null,"spec.terminationGracePeriodSeconds":200}}`
	if got := live.Annotations[TemplateRecordAnnotation]; got != want {
		t.Fatalf("got record %s, want %s", got, want)
	}
	if kept := KeptSettings(live); !slices.Equal(kept, []string{"spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution", "spec.nodeSelector", "spec.securityContext.fsGroup", "spec.terminationGracePeriodSeconds"}) {
		t.Fatalf("kept %q", kept)
	}
	if !KeepsPodTemplate(desired, live) {
		t.Fatal("the recorded differences must not replace Pods")
	}
	// Differences inside a list are changes of the cluster, not leftovers.
	for name, change := range map[string]func(*corev1.PodSpec){
		"container setting": func(pod *corev1.PodSpec) { pod.Containers[0].ImagePullPolicy = corev1.PullAlways },
		"container":         func(pod *corev1.PodSpec) { pod.Containers = append(pod.Containers, corev1.Container{Name: "sidecar"}) },
		"declared value":    func(pod *corev1.PodSpec) { pod.DNSPolicy = corev1.DNSDefault },
	} {
		changed := recordedStatefulSet()
		change(&changed.Spec.Template.Spec)
		if KeepsPodTemplate(desired, changed) {
			t.Errorf("%s: the takeover missed a real difference", name)
		}
	}
	live.Annotations[v1.ComponentResourceHash] = "earlier Operator"
	if kept := KeptSettings(live); kept != nil {
		t.Fatalf("kept %q after a rollback", kept)
	}
}

// A setting that was removed from the cluster goes at once, unless new Pods
// would lose data or continue a rollout that was halted by hand.
func TestLeftoverSettingsWaitOnlyWhereNewPodsDoHarm(t *testing.T) {
	const claim = "volume"
	halted := func(st *appsv1.StatefulSet) { st.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType }
	for _, tc := range []struct {
		name, container, mount string
		edit                   func(*appsv1.StatefulSet)
		kept                   bool
	}{
		{"FE without a volume", "fe", "", nil, true},
		{"FE with a volume for its logs", "fe", "/opt/apache-doris/fe/log", nil, true},
		{"FE with a volume for its metadata", "fe", "/opt/apache-doris/fe/doris-meta", nil, false},
		{"BE without a volume", "be", "", nil, true},
		{"BE with a volume for its data", "be", "/opt/apache-doris/be/storage", nil, false},
		{"BE with a volume in a custom directory", "be", "/data1", nil, false},
		{"CN without a volume", "cn", "", nil, true},
		{"CN with a volume for its data", "cn", "/opt/apache-doris/be/storage", nil, false},
		{"broker", "broker", "", nil, false},
		{"meta service", "metaservice", "", nil, false},
		{"compute group", "compute", "", nil, false},
		{"halted rollout", "be", "/opt/apache-doris/be/storage", halted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired, live := recordedStatefulSet(), recordedStatefulSet()
			for _, st := range []*appsv1.StatefulSet{desired, live} {
				main := &st.Spec.Template.Spec.Containers[0]
				main.Name = tc.container
				if tc.mount != "" {
					main.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: "/etc/doris"}, {Name: claim, MountPath: tc.mount}}
					st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: claim}}}
				}
			}
			if tc.edit != nil {
				tc.edit(live)
			}
			live.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(120))
			if !KeepsPodTemplate(desired, live) {
				t.Error("the shutdown limit of an earlier Operator must not replace Pods")
			}
			live.Spec.Template.Spec.NodeSelector = map[string]string{"kubernetes.io/arch": "arm64"}
			if kept := KeepsPodTemplate(desired, live); kept != tc.kept {
				t.Errorf("kept a removed setting: %t, want %t", kept, tc.kept)
			}
			live.Spec.Template.Spec.NodeSelector = nil

			// An earlier Operator can have been unable to read the configuration file.
			useDefaults, useConfig := live.DeepCopy(), desired.DeepCopy()
			addConfigured(&useDefaults.Spec.Template.Spec, "/etc/krb5.conf", "/opt/apache-doris/be/log")
			addConfigured(&useConfig.Spec.Template.Spec, "/etc/doris/krb5.conf", "/data/log")
			if kept := KeepsPodTemplate(useConfig, useDefaults); kept != tc.kept {
				t.Errorf("kept the krb5.conf and the temporary directory: %t, want %t", kept, tc.kept)
			}
			useConfig.Spec.Template.Spec.Containers[0].Env[0].Value = "changed"
			if KeepsPodTemplate(useConfig, useDefaults) {
				t.Error("missed a change of another variable")
			}

			// An earlier Operator can have used the ports of another configuration file.
			useWebPort(&live.Spec.Template.Spec.Containers[0], 8140)
			useWebPort(&desired.Spec.Template.Spec.Containers[0], 8040)
			if kept := KeepsPodTemplate(desired, live); kept != tc.kept {
				t.Errorf("kept the ports: %t, want %t", kept, tc.kept)
			}
			if !tc.kept {
				return
			}
			RecordTemplate(desired, live, live)
			if kept := KeptSettings(live); !slices.Equal(kept, []string{"spec.containers.ports", "spec.containers.readinessProbe", "spec.terminationGracePeriodSeconds"}) {
				t.Errorf("recorded %q", kept)
			}
			if !KeepsPodTemplate(desired, live) {
				t.Error("the recorded ports must not replace Pods")
			}
			useWebPort(&desired.Spec.Template.Spec.Containers[0], 8240)
			if KeepsPodTemplate(desired, live) {
				t.Error("missed the next change of the ports")
			}
		})
	}
}

// The default fe.conf and be.conf set the Arrow Flight port. An earlier Operator
// that could not read the file declared only the other ports, with their defaults.
func TestMissingArrowFlightPortWaitsForNextChange(t *testing.T) {
	render := func(config map[string]interface{}) *appsv1.StatefulSet {
		st := recordedStatefulSet()
		container := &st.Spec.Template.Spec.Containers[0]
		container.Ports = getBeContainerPorts(config)
		container.VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data1"}}
		st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		return st
	}
	live, desired := render(nil), render(map[string]interface{}{ARROW_FLIGHT_SQL_PORT: "8050"})
	if !KeepsPodTemplate(desired, live) {
		t.Fatal("a missing Arrow Flight port must not replace Pods")
	}
	if KeepsPodTemplate(render(map[string]interface{}{ARROW_FLIGHT_SQL_PORT: "8050", BE_PORT: "9160"}), live) {
		t.Error("kept another port that is wrong")
	}
	RecordTemplate(desired, live, live)
	if kept := KeptSettings(live); !slices.Equal(kept, []string{"spec.containers.ports"}) || !KeepsPodTemplate(desired, live) {
		t.Errorf("recorded %q", kept)
	}
	if KeepsPodTemplate(render(map[string]interface{}{ARROW_FLIGHT_SQL_PORT: "8051"}), live) {
		t.Error("missed the next change of the port")
	}

	// This Operator reads the file, so the port is a change by the user.
	written := render(nil)
	RecordTemplate(written, written, written)
	if KeepsPodTemplate(desired, written) {
		t.Error("missed a port that the user has added")
	}
}

// Releases before 26.0.0 wrote some settings differently for the same cluster.
func TestSettingsOfEarlierReleaseWaitForNextChange(t *testing.T) {
	desired := recordedStatefulSet()
	pod := &desired.Spec.Template.Spec
	pod.Volumes = []corev1.Volume{{Name: "conf", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: GracefulRuntimeVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	main := &pod.Containers[0]
	main.Env = []corev1.EnvVar{{Name: "FIRST", Value: "1"}, {Name: DNS_READY_TIMEOUT, Value: DEFAULT_DNS_READY_TIMEOUT}, {Name: DNS_READY_INTERVAL, Value: DEFAULT_DNS_READY_INTERVAL},
		{Name: "SECOND", Value: "2"}, {Name: HOST_TYPE, Value: START_MODEL_FQDN}, {Name: DNS_READY_TIMEOUT, Value: "60"}}
	main.VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: be_storage_path}, {Name: "conf", MountPath: "/etc/doris"}, {Name: GracefulRuntimeVolume, MountPath: "/var/run/doris-operator"}}
	desired.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
	main.StartupProbe = startupProbe(9050, 0, "", nil, TcpSocket)
	main.ReadinessProbe = buildFQDNReadinessExecProbe("", nil, 8040, HEALTH_API_PATH)

	earlier := desired.DeepCopy()
	pod = &earlier.Spec.Template.Spec
	pod.Volumes = pod.Volumes[:1]
	main = &pod.Containers[0]
	main.Env = []corev1.EnvVar{main.Env[0], main.Env[3], main.Env[5]}
	main.VolumeMounts = []corev1.VolumeMount{main.VolumeMounts[1], main.VolumeMounts[0]}
	main.StartupProbe.FailureThreshold = 60
	main.ReadinessProbe = readinessProbe(8040, HEALTH_API_PATH, nil, HttpGet, nil)

	if !KeepsPodTemplate(desired, earlier) {
		t.Fatal("the settings of an earlier release must not replace Pods")
	}
	for name, change := range map[string]func(desired, live *corev1.Container){
		"a longer start":                func(c, _ *corev1.Container) { c.StartupProbe.FailureThreshold = 73 },
		"a start that was cut short":    func(_, l *corev1.Container) { l.StartupProbe.FailureThreshold = 59 },
		"another port":                  func(c, _ *corev1.Container) { c.StartupProbe.TCPSocket.Port = intstr.FromInt32(9051) },
		"another port for health":       func(c, _ *corev1.Container) { c.ReadinessProbe.Exec.Command[4] = "8041" },
		"another period for health":     func(c, _ *corev1.Container) { c.ReadinessProbe.PeriodSeconds = 6 },
		"a variable of the user":        func(c, _ *corev1.Container) { c.Env[0].Value = "changed" },
		"another wait for the hostname": func(c, _ *corev1.Container) { c.Env[1].Value = "300" },
		"another address mode":          func(c, _ *corev1.Container) { c.Env[4].Value = START_MODEL_IP },
		"a variable that was removed":   func(_, l *corev1.Container) { l.Env = append(l.Env, corev1.EnvVar{Name: "THIRD", Value: "3"}) },
		"another directory":             func(c, _ *corev1.Container) { c.VolumeMounts[1].MountPath = "/etc/other" },
		"a volume that was added": func(c, _ *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "certs", MountPath: "/etc/certs"})
		},
	} {
		changed, live := desired.DeepCopy(), earlier.DeepCopy()
		change(&changed.Spec.Template.Spec.Containers[0], &live.Spec.Template.Spec.Containers[0])
		if KeepsPodTemplate(changed, live) {
			t.Errorf("missed %s", name)
		}
	}

	live := earlier.DeepCopy()
	RecordTemplate(desired, live, live)
	want := []string{"spec.containers.env.DNS_READY_INTERVAL", "spec.containers.env.DNS_READY_TIMEOUT", "spec.containers.env.HOST_TYPE", "spec.containers.readinessProbe",
		"spec.containers.startupProbe", "spec.containers.volumeMounts.doris-graceful-runtime", "spec.volumes.doris-graceful-runtime"}
	if kept := KeptSettings(live); !slices.Equal(kept, want) || !KeepsPodTemplate(desired, live) {
		t.Errorf("recorded %q, want %q", kept, want)
	}

	// This Operator writes all of it, so a difference is an edit by hand.
	written := desired.DeepCopy()
	RecordTemplate(written, written, written)
	for name, edit := range map[string]func(pod, earlier *corev1.PodSpec){
		"variables": func(pod, earlier *corev1.PodSpec) { pod.Containers[0].Env = earlier.Containers[0].Env },
		"volume": func(pod, earlier *corev1.PodSpec) {
			pod.Volumes, pod.Containers[0].VolumeMounts = earlier.Volumes, earlier.Containers[0].VolumeMounts
		},
		"startup probe": func(pod, earlier *corev1.PodSpec) {
			pod.Containers[0].StartupProbe = earlier.Containers[0].StartupProbe
		},
		"readiness probe": func(pod, earlier *corev1.PodSpec) {
			pod.Containers[0].ReadinessProbe = earlier.Containers[0].ReadinessProbe
		},
	} {
		edited := written.DeepCopy()
		edit(&edited.Spec.Template.Spec, &earlier.DeepCopy().Spec.Template.Spec)
		if KeepsPodTemplate(desired, edited) {
			t.Errorf("missed an edit of the %s by hand", name)
		}
	}
}

func addConfigured(pod *corev1.PodSpec, krb5, logs string) {
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "logs", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	container := &pod.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "logs", MountPath: logs})
	container.Env = []corev1.EnvVar{{Name: "OTHER", Value: "same"}, {Name: KRB5_CONFIG, Value: krb5}}
}

func useWebPort(container *corev1.Container, port int32) {
	container.Ports = []corev1.ContainerPort{{Name: "webserver-port", ContainerPort: port}}
	container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: HEALTH_API_PATH, Port: intstr.FromInt32(port)}}}
}

func TestRolloutPaused(t *testing.T) {
	onDelete := func(st *appsv1.StatefulSet) { st.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType }
	partition := func(n int32) func(*appsv1.StatefulSet) {
		return func(st *appsv1.StatefulSet) {
			st.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(n)}
		}
	}
	record := func(record string) func(*appsv1.StatefulSet) {
		return func(st *appsv1.StatefulSet) { st.Annotations[TemplateRecordAnnotation] = record }
	}
	complete := func(st *appsv1.StatefulSet) { st.Status.UpdatedReplicas = 3 }
	for _, tc := range []struct {
		name  string
		edits []func(*appsv1.StatefulSet)
		want  bool
	}{
		{"partition", []func(*appsv1.StatefulSet){partition(2)}, true},
		{"OnDelete", []func(*appsv1.StatefulSet){onDelete}, true},
		{"default strategy", nil, false},
		{"no partition", []func(*appsv1.StatefulSet){partition(0)}, false},
		{"complete", []func(*appsv1.StatefulSet){partition(2), complete}, false},
		{"no revision yet", []func(*appsv1.StatefulSet){onDelete, func(st *appsv1.StatefulSet) { st.Status.UpdateRevision = "" }}, false},
		{"compute group rollout", []func(*appsv1.StatefulSet){onDelete, func(st *appsv1.StatefulSet) { st.Annotations[ComputeGroupActionAnnotation] = "{}" }}, false},
		{"FE rollout", []func(*appsv1.StatefulSet){onDelete, func(st *appsv1.StatefulSet) { st.Annotations[FrontendActionAnnotation] = "{}" }}, false},
		{"unobserved", []func(*appsv1.StatefulSet){partition(2), complete, func(st *appsv1.StatefulSet) { st.Generation++ }}, true},
		{"unobserved without a partition", []func(*appsv1.StatefulSet){func(st *appsv1.StatefulSet) { st.Generation++ }}, false},
		{"recorded", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"v2-hash","paused":"new"}`)}, true},
		{"recorded and unobserved", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"v2-hash","paused":"new"}`), func(st *appsv1.StatefulSet) { st.Generation++ }}, true},
		{"rollout of this Operator", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"v2-hash"}`)}, false},
		{"unobserved rollout of this Operator", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"v2-hash"}`), func(st *appsv1.StatefulSet) { st.Generation++ }}, false},
		{"next rollout", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"v2-hash","paused":"old"}`)}, false},
		{"after a rollback", []func(*appsv1.StatefulSet){onDelete, record(`{"writer":"other"}`)}, true},
		{"broken record", []func(*appsv1.StatefulSet){onDelete, record(`{`)}, true},
	} {
		st := recordedStatefulSet()
		for _, edit := range tc.edits {
			edit(st)
		}
		if got := RolloutPaused(st); got != tc.want {
			t.Errorf("%s: paused = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestUnknownBEShutdownSettings(t *testing.T) {
	config, err := ParseDorisConfig([]byte("grace_shutdown_wait_seconds = ${DORIS_TEST_UNSET}\ngrace_shutdown_post_delay_seconds = 40\n"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := UnknownBEShutdownSettings(config); !slices.Equal(got, []string{GRACE_SHUTDOWN_WAIT_SECONDS}) {
		t.Fatalf("unknown settings %q", got)
	}
	if got := UnknownBEShutdownSettings(nil); got != nil {
		t.Fatalf("unknown settings %q without a configuration", got)
	}
}
