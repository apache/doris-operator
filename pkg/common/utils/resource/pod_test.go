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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	kr "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/pointer"
)

func Test_NewPodTemplateSpec(t *testing.T) {
	for _, ct := range []v1.ComponentType{v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker} {
		pt := NewPodTemplateSpec(dcr, nil, ct)
		if want := dcr.Name + "-" + string(ct); pt.Name != want {
			t.Errorf("%s template name = %q, want %q", ct, pt.Name, want)
		}
		if got := pt.Labels[v1.ComponentLabelKey]; got != string(ct) {
			t.Errorf("%s template component label = %q", ct, got)
		}
	}
}

func TestDefaultBEInitOverridesNonRootPod(t *testing.T) {
	const image = "doris:nonroot"
	nonRoot := &corev1.PodSecurityContext{
		RunAsUser: pointer.Int64(10001), RunAsGroup: pointer.Int64(10001), RunAsNonRoot: pointer.Bool(true),
	}
	cluster := dcr.DeepCopy()
	cluster.Spec.BeSpec.SecurityContext = nonRoot
	cluster.Spec.BeSpec.Image = image
	cluster.Spec.BeSpec.SystemInitialization = nil
	common := &dv1.CommonSpec{Image: image, SecurityContext: nonRoot}
	for _, skip := range []bool{false, true} {
		cluster.Spec.BeSpec.SkipDefaultSystemInit = skip
		integrated := NewPodTemplateSpec(cluster, nil, v1.Component_BE)
		integrated.Spec.Containers = []corev1.Container{NewBaseMainContainer(cluster, nil, v1.Component_BE)}
		integrated.Spec.Containers[0].Name = string(v1.Component_BE)
		disaggregated := NewPodTemplateSpecWithCommonSpec(skip, common, dv1.DisaggregatedBE)
		disaggregated.Spec.Containers = []corev1.Container{NewContainerWithCommonSpec(common)}
		disaggregated.Spec.Containers[0].Name = DISAGGREGATED_BE_MAIN_CONTAINER_NAME
		for _, pod := range []*corev1.PodTemplateSpec{&integrated, &disaggregated} {
			if !reflect.DeepEqual(pod.Spec.SecurityContext, nonRoot) {
				t.Fatal("default init changed Pod security context")
			}
			if skip {
				if len(pod.Spec.InitContainers) != 0 {
					t.Fatalf("skipDefaultSystemInit left init containers: %+v", pod.Spec.InitContainers)
				}
				continue
			}
			if len(pod.Spec.InitContainers) != 1 {
				t.Fatalf("expected one default init container: %+v", pod.Spec.InitContainers)
			}
			init := pod.Spec.InitContainers[0]
			want := &corev1.SecurityContext{
				RunAsUser: pointer.Int64(0), RunAsGroup: pointer.Int64(0),
				RunAsNonRoot: pointer.Bool(false), Privileged: pointer.Bool(true),
			}
			if init.Name != DefaultSystemInitContainerName || init.Image != image || !reflect.DeepEqual(init.SecurityContext, want) {
				t.Fatalf("unexpected default init container: %+v (%+v)", init, init.SecurityContext)
			}
		}
	}
	var skipCheck bool
	for _, env := range NewBaseMainContainer(cluster, nil, v1.Component_BE).Env {
		skipCheck = skipCheck || env.Name == "SKIP_CHECK_ULIMIT" && env.Value == "true"
	}
	if !skipCheck {
		t.Fatal("skipping system init must retain the startup-check opt-out")
	}
}

func TestDefaultBEInitOnlyRaisesMapCountAndDisablesActiveSwap(t *testing.T) {
	const (
		raise   = "vm.max_map_count is 1999999, raising it to 2000000\nsysctl -w vm.max_map_count=2000000\n"
		minimum = "vm.max_map_count is 2000000, at least 2000000\n"
		ready   = "vm.max_map_count is 2000000 and swap is off\n"
		node    = " on the node; this init container is retried until it succeeds. On nodes that are prepared in advance, systemInitMode: NodePrepared leaves it out.\n"
	)
	init := constructBeDefaultInitContainer("doris:be")
	if init.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
		t.Fatalf("termination message policy %q", init.TerminationMessagePolicy)
	}
	// Kubelet expands $(NAME) in arguments only for the container's own
	// variables, and turns $$ into $.
	if len(init.Env) != 0 || strings.Contains(init.Args[1], "$$") {
		t.Fatal("kubelet would change the script")
	}
	swaps := func(names ...string) string {
		path := filepath.Join(t.TempDir(), "swaps")
		content := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"
		for _, name := range names {
			content += name + "\tfile\t\t1048572\t\t0\t\t-2\n"
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name, mapCount string
		swaps          []string
		// sysctlExit and swapoffExit are the exit codes of the commands.
		// ignored makes them exit with 0 without changing anything, as
		// procps sysctl does when it is denied the write.
		sysctlExit, swapoffExit, exit int
		ignored                       bool
		want                          string
	}{
		{name: "low map count", mapCount: "1999999", want: raise + ready},
		{name: "at minimum", mapCount: "2000000", want: minimum + ready},
		{name: "above minimum", mapCount: "2000001",
			want: "vm.max_map_count is 2000001, at least 2000000\nvm.max_map_count is 2000001 and swap is off\n"},
		{name: "active swap", mapCount: "2000000", swaps: []string{"/swapfile"},
			want: minimum + "swap is active on the node (/swapfile), turning it off\nswapoff -a\n" + ready},
		{name: "two swaps", mapCount: "2000000", swaps: []string{"/swapfile", "/dev/sdb2"},
			want: minimum + "swap is active on the node (/swapfile /dev/sdb2), turning it off\nswapoff -a\n" + ready},
		{name: "both conditions", mapCount: "1999999", swaps: []string{"/swapfile"},
			want: raise + "swap is active on the node (/swapfile), turning it off\nswapoff -a\n" + ready},
		{name: "sysctl fails", mapCount: "1999999", sysctlExit: 255, exit: 1,
			want: raise + "sysctl exited with code 255. Set vm.max_map_count to at least 2000000" + node},
		{name: "sysctl write ignored", mapCount: "1999999", ignored: true, exit: 1,
			want: raise + "vm.max_map_count is still 1999999. Set vm.max_map_count to at least 2000000" + node},
		{name: "swap cannot be turned off", mapCount: "2000000", swaps: []string{"/var/lib/swap"}, swapoffExit: 32, exit: 1,
			want: minimum + "swap is active on the node (/var/lib/swap), turning it off\nswapoff -a\n" +
				"swapoff -a exited with code 32: swap cannot be turned off from this container. Turn swap off" + node},
		{name: "swap stays on", mapCount: "2000000", swaps: []string{"/swapfile"}, ignored: true, exit: 1,
			want: minimum + "swap is active on the node (/swapfile), turning it off\nswapoff -a\n" +
				"swap is still active (/swapfile). Turn swap off" + node},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Replace host reads and writes while running the generated
			// shell script. Its awk program reads a copy of /proc/swaps.
			script := `cat() { printf '%s\n' "$test_map_count"; }
awk() { command awk "$1" "$test_swaps"; }
sysctl() {
    printf 'sysctl %s\n' "$*"
    [ "$test_sysctl_exit" = 0 ] || return "$test_sysctl_exit"
    [ -n "$test_ignored" ] || test_map_count=${2#*=}
}
swapoff() {
    printf 'swapoff %s\n' "$*"
    [ "$test_swapoff_exit" = 0 ] || return "$test_swapoff_exit"
    [ -n "$test_ignored" ] || test_swaps=$test_no_swaps
}
`
			cmd := exec.Command(init.Command[0], "-c", script+init.Args[1])
			ignored := ""
			if tc.ignored {
				ignored = "yes"
			}
			cmd.Env = append(cmd.Environ(), "test_map_count="+tc.mapCount, "test_swaps="+swaps(tc.swaps...), "test_no_swaps="+swaps(),
				"test_sysctl_exit="+strconv.Itoa(tc.sysctlExit), "test_swapoff_exit="+strconv.Itoa(tc.swapoffExit), "test_ignored="+ignored)
			got, _ := cmd.CombinedOutput()
			if exit := cmd.ProcessState.ExitCode(); exit != tc.exit || string(got) != tc.want {
				t.Fatalf("got %q with exit code %d, want %q with %d", got, exit, tc.want, tc.exit)
			}
		})
	}
}

func TestBESystemInitPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		uid               int64
		mode              *string
		skip, defaultInit bool
		checksSkipped     bool
	}{
		{name: "root legacy default", defaultInit: true},
		{name: "non-root default", uid: 10001},
		{name: "root operator", mode: pointer.String(SystemInitOperator), defaultInit: true},
		{name: "non-root operator", uid: 10001, mode: pointer.String(SystemInitOperator), defaultInit: true},
		{name: "root prepared", mode: pointer.String(SystemInitNodePrepared)},
		{name: "non-root prepared", uid: 10001, mode: pointer.String(SystemInitNodePrepared)},
		{name: "root legacy skip", skip: true, checksSkipped: true},
		{name: "non-root legacy skip", uid: 10001, skip: true, checksSkipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, env := range []string{"", "false", "true"} {
				init := constructBeDefaultInitContainer("doris:be")
				custom := corev1.Container{Name: "init"}
				pod := corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{RunAsUser: pointer.Int64(tc.uid)},
					InitContainers:  []corev1.Container{init, custom},
					Containers:      []corev1.Container{{Name: "be"}},
				}
				if env != "" {
					pod.Containers[0].Env = []corev1.EnvVar{{Name: skipBEStartupCheckEnv, Value: env}}
				}
				before := pod.DeepCopy()
				policy, err := ApplyBESystemInit(&pod, tc.mode, tc.skip, nil)
				wantConflict := env == "true" && !tc.skip && (tc.mode != nil || tc.uid != 0)
				if wantConflict {
					if err == nil || !reflect.DeepEqual(before, &pod) {
						t.Fatalf("env=%q: conflict must leave the desired template intact, got %v", env, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("env=%q: %v", env, err)
				}
				wantInit := []corev1.Container{custom}
				if tc.defaultInit {
					wantInit = []corev1.Container{init, custom}
				}
				if !reflect.DeepEqual(pod.InitContainers, wantInit) || !reflect.DeepEqual(pod.SecurityContext, before.SecurityContext) {
					t.Fatalf("env=%q: unexpected init or main identity: %+v", env, pod)
				}
				_, value, _ := beStartupCheckSetting(&pod.Containers[0], nil)
				if (value == "true") != (tc.checksSkipped || env == "true") || policy.LegacySkip != tc.checksSkipped {
					t.Fatalf("env=%q: unexpected startup checks, policy=%+v envs=%+v", env, policy, pod.Containers[0].Env)
				}
			}
		})
	}
}

func TestBESystemInitChecksEffectiveIdentityAndConfig(t *testing.T) {
	prepared := pointer.String(SystemInitNodePrepared)
	operator := pointer.String(SystemInitOperator)
	for _, tc := range []struct {
		name, config, wantError string
		mode                    *string
		skip, unverified        bool
		main                    *corev1.SecurityContext
	}{
		{name: "operator conflict", mode: operator, skip: true, wantError: "skipDefaultSystemInit"},
		{name: "prepared conflict", mode: prepared, skip: true, wantError: "skipDefaultSystemInit"},
		{name: "empty mode", mode: pointer.String(""), wantError: "invalid systemInitMode"},
		{name: "unknown mode", mode: pointer.String("other"), wantError: "invalid systemInitMode"},
		{name: "be.conf opts out", mode: prepared, config: "SKIP_CHECK_ULIMIT = 'true'\n", wantError: "be.conf"},
		{name: "be.conf opts out with inline comment", mode: prepared, config: "SKIP_CHECK_ULIMIT = true # skip startup checks\n", wantError: "be.conf"},
		{name: "lowercase property", mode: prepared, config: "skip_check_ulimit = true\n"},
		{name: "unresolved shell value", mode: prepared, config: "SKIP_CHECK_ULIMIT=$USER_CHOICE\n", unverified: true},
		{name: "container root overrides Pod UID", main: &corev1.SecurityContext{RunAsUser: pointer.Int64(0)}, wantError: "runAsUser: 0"},
		{name: "container non-root requirement overrides Pod", main: &corev1.SecurityContext{RunAsUser: pointer.Int64(0), RunAsNonRoot: pointer.Bool(false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := corev1.PodSpec{
				SecurityContext: &corev1.PodSecurityContext{RunAsUser: pointer.Int64(10001), RunAsNonRoot: pointer.Bool(true)},
				Containers:      []corev1.Container{{Name: "be", SecurityContext: tc.main}},
			}
			config, err := ParseDorisConfig([]byte(tc.config), DEFAULT_ROOT_PATH+"/be", true)
			if err != nil {
				t.Fatal(err)
			}
			policy, err := ApplyBESystemInit(&pod, tc.mode, tc.skip, config)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("want error containing %q, got %v", tc.wantError, err)
				}
			} else if err != nil || policy.StartupCheckUnverified != tc.unverified {
				t.Fatalf("unexpected policy %+v, error %v", policy, err)
			}
		})
	}
}

func TestNonRootSystemInitialization(t *testing.T) {
	si := &v1.SystemInitialization{Command: []string{"/sbin/sysctl", "-w", "vm.max_map_count=2000000"}}
	for _, tc := range []struct {
		name     string
		custom   bool
		pod, own *int64
		want     int64
	}{
		{name: "no custom init", pod: pointer.Int64(10001)},
		{name: "image identity", custom: true},
		{name: "root Pod", custom: true, pod: pointer.Int64(0)},
		{name: "non-root Pod", custom: true, pod: pointer.Int64(10001), want: 10001},
		{name: "init overrides a non-root Pod with root", custom: true, pod: pointer.Int64(10001), own: pointer.Int64(0)},
		{name: "init overrides a root Pod", custom: true, pod: pointer.Int64(0), own: pointer.Int64(20001), want: 20001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The default init is always present here and runs as root.
			pod := corev1.PodSpec{SecurityContext: &corev1.PodSecurityContext{RunAsUser: tc.pod}}
			if tc.custom {
				constructInitContainers(&pod, true, "doris:be", "", si)
				pod.InitContainers[1].SecurityContext.RunAsUser = tc.own
			} else {
				constructInitContainers(&pod, true, "doris:be", "", nil)
			}
			uid, nonRoot := NonRootSystemInitialization(&pod)
			if uid != tc.want || nonRoot != (tc.want != 0) {
				t.Fatalf("got %d, %v; want %d", uid, nonRoot, tc.want)
			}
		})
	}
	pod := corev1.PodSpec{SecurityContext: &corev1.PodSecurityContext{RunAsUser: pointer.Int64(10001)}}
	constructInitContainers(&pod, true, "doris:be", "", si)
	if uid, nonRoot := NonRootSystemInitialization(&pod); !nonRoot || uid != 10001 || pod.InitContainers[1].Name != SystemInitContainerName {
		t.Fatalf("compute group custom init: %d, %v, %+v", uid, nonRoot, pod.InitContainers)
	}
}

func Test_NewContainerWithCommonSpec(t *testing.T) {
	cs := &dv1.CommonSpec{
		Replicas:                 pointer.Int32(1),
		Image:                    "apache/doris:be-4.1.6",
		ContainerSecurityContext: &corev1.SecurityContext{},
		ResourceRequirements: corev1.ResourceRequirements{
			Requests: map[corev1.ResourceName]kr.Quantity{
				"cpu":    kr.MustParse("4"),
				"memory": kr.MustParse("8Gi"),
			},
		},
	}
	c := NewContainerWithCommonSpec(cs)
	t.Log(c)
}

func Test_NewPodTemplateSpecWithCommonSpec(t *testing.T) {
	tm := make(map[dv1.DisaggregatedComponentType]*dv1.CommonSpec)
	ccs := &dv1.CommonSpec{
		Replicas: pointer.Int32(1),
		Image:    "apache/doris:be-4.1.6",
		ResourceRequirements: corev1.ResourceRequirements{
			Requests: map[corev1.ResourceName]kr.Quantity{
				"cpu":    kr.MustParse("4"),
				"memory": kr.MustParse("8Gi"),
			},
		},
		SystemInitialization: &dv1.SystemInitialization{
			InitImage: "registry.example/init:1",
		},
		PersistentVolume: &dv1.PersistentVolume{
			MountPaths:  []string{"/opt/apache-doris/be/storage"},
			LogNotStore: true,
			Annotations: map[string]string{
				"name":      "test",
				"namespace": "default",
			},
			PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: map[corev1.ResourceName]kr.Quantity{
						"storage": kr.MustParse("200Gi"),
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{"ReadAndWriteOnce"},
			},
		},
	}
	tm[dv1.DisaggregatedBE] = ccs
	fcs := &dv1.CommonSpec{
		Replicas: pointer.Int32(1),
		Image:    "apache/doris:fe-4.1.6",
		ResourceRequirements: corev1.ResourceRequirements{
			Requests: map[corev1.ResourceName]kr.Quantity{
				"cpu":    kr.MustParse("4"),
				"memory": kr.MustParse("8Gi"),
			},
		},
		PersistentVolume: &dv1.PersistentVolume{
			MountPaths:  []string{"/opt/apache-doris/fe/doris-meta"},
			LogNotStore: false,
			Annotations: map[string]string{
				"name":      "test",
				"namespace": "default",
			},
			PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: map[corev1.ResourceName]kr.Quantity{
						"storage": kr.MustParse("200Gi"),
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{"ReadAndWriteOnce"},
			},
		},
	}
	tm[dv1.DisaggregatedFE] = fcs
	mcs := &dv1.CommonSpec{
		Replicas: pointer.Int32(1),
		Image:    "apache/doris:ms-4.1.6",
		ResourceRequirements: corev1.ResourceRequirements{
			Requests: map[corev1.ResourceName]kr.Quantity{
				"cpu":    kr.MustParse("4"),
				"memory": kr.MustParse("8Gi"),
			},
		},
	}
	tm[dv1.DisaggregatedMS] = mcs

	for dct, cs := range tm {
		pts := NewPodTemplateSpecWithCommonSpec(false, cs, dct)
		if want := strings.ToLower(string(dct)); pts.Name != want {
			t.Errorf("%s template name = %q, want %q", dct, pts.Name, want)
		}
		wantInitContainers := 0
		if dct == dv1.DisaggregatedBE {
			wantInitContainers = 2
		}
		if got := len(pts.Spec.InitContainers); got != wantInitContainers {
			t.Errorf("%s template init container count = %d, want %d", dct, got, wantInitContainers)
		}
	}
}

func Test_NewBaseMainContainer(t *testing.T) {
	for _, dct := range []v1.ComponentType{v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker} {
		c := NewBaseMainContainer(dcr, cm, dct)
		t.Log(c)
	}
}

func Test_NewBaseMainContainer_ImagePullPolicy(t *testing.T) {
	// Unset keeps the previous behaviour, so existing clusters are unaffected by the new field.
	for _, dct := range []v1.ComponentType{v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker} {
		c := NewBaseMainContainer(dcr, cm, dct)
		if c.ImagePullPolicy != corev1.PullIfNotPresent {
			t.Errorf("%s: default imagePullPolicy = %q, want %q", dct, c.ImagePullPolicy, corev1.PullIfNotPresent)
		}
	}

	always := dcr.DeepCopy()
	always.Spec.FeSpec.ImagePullPolicy = corev1.PullAlways
	c := NewBaseMainContainer(always, cm, v1.Component_FE)
	if c.ImagePullPolicy != corev1.PullAlways {
		t.Errorf("imagePullPolicy = %q, want %q", c.ImagePullPolicy, corev1.PullAlways)
	}
}

func TestBuildTLSReadinessExecProbeUsesCommandArguments(t *testing.T) {
	config := map[string]interface{}{
		TLS_CA_CERTIFICATE_PATH_KEY: "/etc/doris/tls/ca cert.pem",
		TLS_CERTIFICATE_PATH_KEY:    "/etc/doris/tls/client;cert.pem",
		TLS_PRIVATE_KEY_PATH_KEY:    "/etc/doris/tls/client$key.pem",
	}

	probe := buildTLSReadinessExecProbe(config, 8030, HEALTH_API_PATH)
	want := []string{
		"curl",
		"--fail", "--silent", "--output", "/dev/null",
		"--cacert", config[TLS_CA_CERTIFICATE_PATH_KEY].(string),
		"--cert", config[TLS_CERTIFICATE_PATH_KEY].(string),
		"--key", config[TLS_PRIVATE_KEY_PATH_KEY].(string),
		"https://localhost:8030/api/health",
	}

	if !reflect.DeepEqual(probe.Exec.Command, want) {
		t.Fatalf("unexpected command: got %#v, want %#v", probe.Exec.Command, want)
	}
}

func TestBuildFQDNReadinessExecProbePassesTLSPathsAsArguments(t *testing.T) {
	config := map[string]interface{}{
		TLS_CA_CERTIFICATE_PATH_KEY: "/etc/doris/tls/ca cert.pem",
		TLS_CERTIFICATE_PATH_KEY:    "/etc/doris/tls/client;cert.pem",
		TLS_PRIVATE_KEY_PATH_KEY:    "/etc/doris/tls/client$key.pem",
	}

	probe := buildFQDNReadinessExecProbe("true", config, 8030, HEALTH_API_PATH)
	command := probe.Exec.Command
	if len(command) != 9 {
		t.Fatalf("unexpected command length: got %d, command %#v", len(command), command)
	}
	if command[0] != "bash" || command[1] != "-c" {
		t.Fatalf("unexpected command prefix: %#v", command[:2])
	}
	for _, key := range []string{TLS_CA_CERTIFICATE_PATH_KEY, TLS_CERTIFICATE_PATH_KEY, TLS_PRIVATE_KEY_PATH_KEY} {
		if strings.Contains(command[2], config[key].(string)) {
			t.Fatalf("script contains the value for %s: %q", key, command[2])
		}
	}
	wantArgs := []string{
		"doris-readiness-probe",
		config[TLS_CA_CERTIFICATE_PATH_KEY].(string),
		config[TLS_CERTIFICATE_PATH_KEY].(string),
		config[TLS_PRIVATE_KEY_PATH_KEY].(string),
		"8030",
		HEALTH_API_PATH,
	}
	if !reflect.DeepEqual(command[3:], wantArgs) {
		t.Fatalf("unexpected script arguments: got %#v, want %#v", command[3:], wantArgs)
	}
}

// Doris reads the paths without the spaces around them, and so must curl.
func TestReadinessProbesTrimTLSPaths(t *testing.T) {
	config := map[string]interface{}{TLS_CA_CERTIFICATE_PATH_KEY: "/tls/ca cert.pem  ", TLS_CERTIFICATE_PATH_KEY: "/tls/cert.pem\t", TLS_PRIVATE_KEY_PATH_KEY: " /tls/key.pem"}
	want := []string{"/tls/ca cert.pem", "/tls/cert.pem", "/tls/key.pem"}
	if got := buildFQDNReadinessExecProbe("true", config, 8030, HEALTH_API_PATH).Exec.Command[4:7]; !reflect.DeepEqual(got, want) {
		t.Errorf("FQDN probe uses %q, want %q", got, want)
	}
	command := buildTLSReadinessExecProbe(config, 8030, HEALTH_API_PATH).Exec.Command
	if got := []string{command[6], command[8], command[10]}; !reflect.DeepEqual(got, want) {
		t.Errorf("localhost probe uses %q, want %q", got, want)
	}
}

func TestBuildFQDNReadinessExecProbeWithoutTLSUsesArguments(t *testing.T) {
	probe := buildFQDNReadinessExecProbe("false", nil, 8040, HEALTH_API_PATH)
	wantArgs := []string{"doris-readiness-probe", "8040", HEALTH_API_PATH}

	if !reflect.DeepEqual(probe.Exec.Command[3:], wantArgs) {
		t.Fatalf("unexpected script arguments: got %#v, want %#v", probe.Exec.Command[3:], wantArgs)
	}
}

func Test_LifeCycleWithPreStopScript(t *testing.T) {
	lcs := []*corev1.Lifecycle{nil, {}}
	for i, _ := range lcs {
		lc := LifeCycleWithPreStopScript(lcs[i], "/opt/apache-doris/prestop.sh")
		if lc.PreStop == nil {
			t.Errorf("build lifeCycleWithPreStopScript failed. %d", i)
		}
	}
}

func Test_AddTerminationGracePeriodSeconds_Default(t *testing.T) {
	pts := &corev1.PodTemplateSpec{}
	AddTerminationGracePeriodSeconds(pts, map[string]interface{}{}, DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS)
	if pts.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("expected terminationGracePeriodSeconds")
	}
	if *pts.Spec.TerminationGracePeriodSeconds != DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS {
		t.Errorf("expected default terminationGracePeriodSeconds=%d, got %d", DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS, *pts.Spec.TerminationGracePeriodSeconds)
	}
}

func Test_AddTerminationGracePeriodSeconds_ConfigOverride(t *testing.T) {
	pts := &corev1.PodTemplateSpec{}
	AddTerminationGracePeriodSeconds(pts, map[string]interface{}{GRACE_SHUTDOWN_WAIT_SECONDS: "60"}, DEFAULT_BE_TERMINATION_GRACE_PERIOD_SECONDS)
	if pts.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("expected terminationGracePeriodSeconds")
	}
	if *pts.Spec.TerminationGracePeriodSeconds != 60 {
		t.Errorf("expected configured terminationGracePeriodSeconds=60, got %d", *pts.Spec.TerminationGracePeriodSeconds)
	}
}

func Test_BuildDisaggregatedProbe(t *testing.T) {
	c := &corev1.Container{}
	cs := &dv1.CommonSpec{
		StartTimeout: 600,
		LiveTimeout:  30,
	}
	BuildDisaggregatedProbe(c, cs, dv1.DisaggregatedBE)
	if c.StartupProbe == nil {
		t.Errorf("startupProbe not build")
	}
	fts := 600 / 5
	if c.StartupProbe.FailureThreshold != int32(fts) {
		t.Errorf("startupProbe failureThreshold build failed.")
	}
	if c.LivenessProbe.TimeoutSeconds != int32(30) {
		t.Errorf("livenessProbe TimeoutSeconds build failed.")
	}
}

func Test_ReadinessProbePolicy_NilPolicy(t *testing.T) {
	// nil policy should produce original defaults
	probe := readinessProbe(8040, HEALTH_API_PATH, nil, HttpGet, nil)
	if probe.PeriodSeconds != 5 {
		t.Errorf("expected PeriodSeconds=5, got %d", probe.PeriodSeconds)
	}
	if probe.FailureThreshold != 3 {
		t.Errorf("expected FailureThreshold=3, got %d", probe.FailureThreshold)
	}
	if probe.TimeoutSeconds != 0 {
		t.Errorf("expected TimeoutSeconds=0 (k8s default), got %d", probe.TimeoutSeconds)
	}
}

func Test_ReadinessProbePolicy_WithPolicy(t *testing.T) {
	policy := &v1.ReadinessProbePolicy{
		TimeoutSeconds:   5,
		FailureThreshold: 5,
		PeriodSeconds:    10,
	}
	probe := readinessProbe(8040, HEALTH_API_PATH, nil, HttpGet, policy)
	if probe.PeriodSeconds != 10 {
		t.Errorf("expected PeriodSeconds=10, got %d", probe.PeriodSeconds)
	}
	if probe.FailureThreshold != 5 {
		t.Errorf("expected FailureThreshold=5, got %d", probe.FailureThreshold)
	}
	if probe.TimeoutSeconds != 5 {
		t.Errorf("expected TimeoutSeconds=5, got %d", probe.TimeoutSeconds)
	}
}

func Test_ReadinessProbePolicy_PartialOverride(t *testing.T) {
	// only set TimeoutSeconds, others should keep defaults
	policy := &v1.ReadinessProbePolicy{
		TimeoutSeconds: 5,
	}
	probe := readinessProbe(8040, HEALTH_API_PATH, nil, HttpGet, policy)
	if probe.PeriodSeconds != 5 {
		t.Errorf("expected default PeriodSeconds=5, got %d", probe.PeriodSeconds)
	}
	if probe.FailureThreshold != 3 {
		t.Errorf("expected default FailureThreshold=3, got %d", probe.FailureThreshold)
	}
	if probe.TimeoutSeconds != 5 {
		t.Errorf("expected TimeoutSeconds=5, got %d", probe.TimeoutSeconds)
	}
}

func Test_BuildDisaggregatedProbe_NilCommonSpec(t *testing.T) {
	c := &corev1.Container{}
	BuildDisaggregatedProbe(c, nil, dv1.DisaggregatedBE)
	if c.ReadinessProbe != nil {
		t.Errorf("expected nil ReadinessProbe when cs is nil")
	}
}

func Test_BuildDisaggregatedProbe_ReadinessProbePolicy_PartialOverride(t *testing.T) {
	c := &corev1.Container{}
	cs := &dv1.CommonSpec{
		StartTimeout: 600,
		LiveTimeout:  30,
		ReadinessProbePolicy: &dv1.ReadinessProbePolicy{
			TimeoutSeconds: 8,
		},
	}
	BuildDisaggregatedProbe(c, cs, dv1.DisaggregatedBE)
	if c.ReadinessProbe.PeriodSeconds != 5 {
		t.Errorf("expected default PeriodSeconds=5, got %d", c.ReadinessProbe.PeriodSeconds)
	}
	if c.ReadinessProbe.FailureThreshold != 3 {
		t.Errorf("expected default FailureThreshold=3, got %d", c.ReadinessProbe.FailureThreshold)
	}
	if c.ReadinessProbe.TimeoutSeconds != 8 {
		t.Errorf("expected TimeoutSeconds=8, got %d", c.ReadinessProbe.TimeoutSeconds)
	}
}

func Test_BuildDisaggregatedProbe_ReadinessProbePolicy_Nil(t *testing.T) {
	c := &corev1.Container{}
	cs := &dv1.CommonSpec{
		StartTimeout: 600,
		LiveTimeout:  30,
	}
	BuildDisaggregatedProbe(c, cs, dv1.DisaggregatedBE)
	if c.ReadinessProbe.PeriodSeconds != 5 {
		t.Errorf("expected default PeriodSeconds=5, got %d", c.ReadinessProbe.PeriodSeconds)
	}
	if c.ReadinessProbe.FailureThreshold != 3 {
		t.Errorf("expected default FailureThreshold=3, got %d", c.ReadinessProbe.FailureThreshold)
	}
}

func Test_BuildDisaggregatedProbe_ReadinessProbePolicy_WithPolicy(t *testing.T) {
	c := &corev1.Container{}
	cs := &dv1.CommonSpec{
		StartTimeout: 600,
		LiveTimeout:  30,
		ReadinessProbePolicy: &dv1.ReadinessProbePolicy{
			TimeoutSeconds:   10,
			FailureThreshold: 6,
			PeriodSeconds:    15,
		},
	}
	BuildDisaggregatedProbe(c, cs, dv1.DisaggregatedBE)
	if c.ReadinessProbe.PeriodSeconds != 15 {
		t.Errorf("expected PeriodSeconds=15, got %d", c.ReadinessProbe.PeriodSeconds)
	}
	if c.ReadinessProbe.FailureThreshold != 6 {
		t.Errorf("expected FailureThreshold=6, got %d", c.ReadinessProbe.FailureThreshold)
	}
	if c.ReadinessProbe.TimeoutSeconds != 10 {
		t.Errorf("expected TimeoutSeconds=10, got %d", c.ReadinessProbe.TimeoutSeconds)
	}
}

func TestBETerminationGracePeriodSeconds(t *testing.T) {
	for _, tc := range []struct {
		name string
		conf string
		want int64
	}{
		{"defaults", "", 200},
		{"explicit default wait", "grace_shutdown_wait_seconds = 120", 200},
		{"short wait keeps the default", "grace_shutdown_wait_seconds = 60", 200},
		{"longer wait", "grace_shutdown_wait_seconds = 121", 201},
		{"negative wait", "grace_shutdown_wait_seconds = -1\ngrace_shutdown_post_delay_seconds = 200", 250},
		{"wait from an environment variable", "grace_shutdown_wait_seconds = ${DORIS_TEST_UNSET}\ngrace_shutdown_post_delay_seconds = 40", 210},
		{"delay from an environment variable", "grace_shutdown_wait_seconds = 300\ngrace_shutdown_post_delay_seconds = ${DORIS_TEST_UNSET}", 380},
		{"post-delay only", "grace_shutdown_post_delay_seconds = 120", 290},
		{"both zero", "grace_shutdown_wait_seconds=0\ngrace_shutdown_post_delay_seconds=0", 200},
		{"trailing spaces", "grace_shutdown_wait_seconds = 0\ngrace_shutdown_post_delay_seconds = 180   \n", 230},
		{"wait with whitespace", "grace_shutdown_wait_seconds = 300   \n", 380},
		{"max int32", "grace_shutdown_wait_seconds=2147483647\ngrace_shutdown_post_delay_seconds=2147483647", 4294967344},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseDorisConfig([]byte(tc.conf), DEFAULT_ROOT_PATH+"/be", false)
			if err != nil {
				t.Fatal(err)
			}
			var tpl corev1.PodTemplateSpec
			if err := AddBETerminationGracePeriodSeconds(&tpl, cfg); err != nil {
				t.Fatal(err)
			}
			if got := tpl.Spec.TerminationGracePeriodSeconds; got == nil || *got != tc.want {
				t.Fatalf("expected %d seconds for %q, got %v", tc.want, tc.conf, pointer.Int64Deref(got, -1))
			}
		})
	}
}

func TestBETerminationRejectsInvalidSeconds(t *testing.T) {
	for _, key := range []string{GRACE_SHUTDOWN_WAIT_SECONDS, GRACE_SHUTDOWN_POST_DELAY_SECONDS} {
		values := []interface{}{"2147483648", "9223372036854775807", "-2147483649", "bad", nil, 42}
		if key == GRACE_SHUTDOWN_POST_DELAY_SECONDS {
			values = append(values, "-1") // BE would never exit.
		}
		for _, value := range values {
			var tpl corev1.PodTemplateSpec
			err := AddBETerminationGracePeriodSeconds(&tpl, map[string]interface{}{key: value})
			if err == nil || !strings.Contains(err.Error(), key) || tpl.Spec.TerminationGracePeriodSeconds != nil {
				t.Errorf("%s=%v: expected rejection naming the key and no grace period, got %v, %v", key, value, err, tpl.Spec.TerminationGracePeriodSeconds)
			}
		}
	}
}

func TestSystemInitUsesComponentImage(t *testing.T) {
	const component = "offline.example/doris@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, override := range []string{"", "registry.example/init:1", LegacyInitImage, "docker.io/" + LegacyInitImage} {
		// Earlier Operators did not run LegacyInitImage where replaced is true,
		// or wrote it into the custom resource themselves.
		check := func(pod corev1.PodTemplateSpec, builtIn, replaced bool, policy corev1.PullPolicy) {
			t.Helper()
			want := override
			if override == "" || (replaced && override == LegacyInitImage) {
				want = component
			} else {
				policy = corev1.PullIfNotPresent
			}
			inits := pod.Spec.InitContainers
			wantCount := 1
			if builtIn {
				wantCount++
			}
			if len(inits) != wantCount || (builtIn && inits[0].Name != DefaultSystemInitContainerName) {
				t.Fatalf("unexpected init sequence: %+v", inits)
			}
			for _, init := range inits {
				if init.Image != want || init.ImagePullPolicy != policy {
					t.Fatalf("got %s (%s), want %s (%s)", init.Image, init.ImagePullPolicy, want, policy)
				}
			}
			last := inits[len(inits)-1]
			if last.Name != SystemInitContainerName || !reflect.DeepEqual(last.Command, []string{"true"}) {
				t.Fatalf("changed custom init: %+v", last)
			}
		}
		for _, ct := range []v1.ComponentType{v1.Component_BE, v1.Component_CN, v1.Component_FE, v1.Component_Broker} {
			cluster := dcr.DeepCopy()
			spec := getBaseSpecFromCluster(cluster, ct)
			spec.Image, spec.ImagePullPolicy = component, corev1.PullNever
			spec.SystemInitialization = &v1.SystemInitialization{InitImage: override, Command: []string{"true"}}
			check(NewPodTemplateSpec(cluster, nil, ct), ct == v1.Component_BE || ct == v1.Component_CN, ct == v1.Component_BE, corev1.PullNever)
			if spec.SystemInitialization.InitImage != override {
				t.Fatal("mutated cluster spec")
			}
		}
		for _, ct := range []dv1.DisaggregatedComponentType{dv1.DisaggregatedBE, dv1.DisaggregatedMS, dv1.DisaggregatedFE} {
			spec := &dv1.CommonSpec{Image: component, SystemInitialization: &dv1.SystemInitialization{InitImage: override, Command: []string{"true"}}}
			check(NewPodTemplateSpecWithCommonSpec(false, spec, ct), ct == dv1.DisaggregatedBE, true, corev1.PullIfNotPresent)
			if spec.SystemInitialization.InitImage != override {
				t.Fatal("mutated disaggregated spec")
			}
		}
	}
	pod := NewPodTemplateSpecWithCommonSpec(true, &dv1.CommonSpec{Image: component, SystemInitialization: &dv1.SystemInitialization{}}, dv1.DisaggregatedBE)
	if len(pod.Spec.InitContainers) != 0 {
		t.Fatal("empty initialization must not launch the server image")
	}
}

// Without a command an init container runs the entrypoint of its image. That
// is useful in a tool image, but starts the server in a Doris image, which a
// user names to replace the image of default-init. An upgrade changes the tag
// of the component image only.
func TestInitImageWithoutCommand(t *testing.T) {
	const component = "registry.example:5000/doris:be-4.1.7"
	for _, tc := range []struct {
		image string
		runs  bool
	}{
		{component, false},
		{"registry.example:5000/doris:be-4.1.6", false},
		{"registry.example:5000/doris@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", false},
		{"registry.example:5000/tools:1", true},
		{"registry.example:5000/doris-tools", true},
	} {
		spec := &dv1.CommonSpec{Image: component, SystemInitialization: &dv1.SystemInitialization{InitImage: tc.image}}
		inits := NewPodTemplateSpecWithCommonSpec(false, spec, dv1.DisaggregatedBE).Spec.InitContainers
		if inits[0].Name != DefaultSystemInitContainerName || inits[0].Image != tc.image {
			t.Errorf("%s: default-init runs %s", tc.image, inits[0].Image)
		}
		if runs := len(inits) == 2 && inits[1].Name == SystemInitContainerName && inits[1].Image == tc.image; runs != tc.runs {
			t.Errorf("%s: runs its entrypoint=%t, want %t", tc.image, runs, tc.runs)
		}
	}
}

func TestComponentPriorityClass(t *testing.T) {
	cluster := dcr.DeepCopy()
	for _, ct := range []v1.ComponentType{v1.Component_FE, v1.Component_BE, v1.Component_CN, v1.Component_Broker} {
		spec := getBaseSpecFromCluster(cluster, ct)
		for _, value := range []string{"batch", ""} {
			spec.PriorityClassName = value
			if got := NewPodTemplateSpec(cluster, nil, ct).Spec.PriorityClassName; got != value {
				t.Errorf("%s priorityClassName = %q, want %q", ct, got, value)
			}
		}
	}
	for _, ct := range []dv1.DisaggregatedComponentType{dv1.DisaggregatedFE, dv1.DisaggregatedMS, dv1.DisaggregatedBE} {
		for _, value := range []string{"interactive", ""} {
			spec := &dv1.CommonSpec{PriorityClassName: value}
			if got := NewPodTemplateSpecWithCommonSpec(true, spec, ct).Spec.PriorityClassName; got != value {
				t.Errorf("%s priorityClassName = %q, want %q", ct, got, value)
			}
		}
	}
}
