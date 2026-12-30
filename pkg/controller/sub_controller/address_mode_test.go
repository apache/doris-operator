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
	"errors"
	"fmt"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	fqdnFE = "doris-fe-0.doris-fe-internal.test.svc.cluster.local"
	// sqlUnused fails a test that reads the frontends although it should not.
	sqlUnused = "unexpected SHOW FRONTENDS"
)

// addressModeFixture is a DorisCluster named doris in namespace test with an
// FE ConfigMap fe-conf, and a controller whose SHOW FRONTENDS returns hosts or
// fails with queryErr.
type addressModeFixture struct {
	dcr      *dorisv1.DorisCluster
	objects  []client.Object
	hosts    []string
	queryErr error
	queried  int
}

func newAddressModeFixture(feConf string) *addressModeFixture {
	f := &addressModeFixture{dcr: &dorisv1.DorisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "doris", Namespace: "test"},
		Spec: dorisv1.DorisClusterSpec{
			FeSpec: &dorisv1.FeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(3)), Image: "doris:fe"}},
			BeSpec: &dorisv1.BeSpec{BaseSpec: dorisv1.BaseSpec{Replicas: ptr.To(int32(3)), Image: "doris:be"}},
		},
	}}
	if feConf != "" {
		f.dcr.Spec.FeSpec.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMapName: "fe-conf", ResolveKey: "fe.conf"}
		f.objects = append(f.objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fe-conf", Namespace: "test"},
			Data: map[string]string{"fe.conf": feConf}})
	}
	return f
}

// withFE adds the FE StatefulSet of a running cluster.
func (f *addressModeFixture) withFE() *addressModeFixture {
	f.objects = append(f.objects, &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-fe", Namespace: "test"}})
	return f
}

// feContainer is the FE container that the Operator builds for a mode.
func feContainer(mode string) corev1.Container {
	probe := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/api/health"}}
	if mode == resource.START_MODEL_FQDN {
		probe = corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"bash", "-c", "host=$(hostname -f); curl http://$host:8030/api/health"}}}
	}
	return corev1.Container{Name: "fe", Env: []corev1.EnvVar{{Name: resource.DNS_READY_TIMEOUT, Value: "120"}}, ReadinessProbe: &corev1.Probe{ProbeHandler: probe}}
}

// withIPModeFE adds the FE StatefulSet of a cluster that runs in IP mode.
func (f *addressModeFixture) withIPModeFE() *addressModeFixture {
	st := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "doris-fe", Namespace: "test"}}
	st.Spec.Template.Spec.Containers = []corev1.Container{feContainer(resource.START_MODEL_IP)}
	f.objects = append(f.objects, st)
	return f
}

// withFEClaim adds a PVC that an FE StatefulSet left behind.
func (f *addressModeFixture) withFEClaim() *addressModeFixture {
	f.objects = append(f.objects, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "meta-doris-fe-0", Namespace: "test",
		Labels: dorisv1.GenerateStatefulSetSelector(f.dcr, dorisv1.Component_FE)}})
	return f
}

func (f *addressModeFixture) controller(t *testing.T) (*SubDefaultController, *record.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	recorder := record.NewFakeRecorder(10)
	return &SubDefaultController{
		K8sclient:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(f.objects...).Build(),
		K8srecorder: recorder,
		ShowFrontends: func(context.Context, *dorisv1.DorisCluster) ([]*mysql.Frontend, error) {
			f.queried++
			if f.queryErr != nil {
				return nil, f.queryErr
			}
			var frontends []*mysql.Frontend
			for _, host := range f.hosts {
				frontends = append(frontends, &mysql.Frontend{Host: host})
			}
			return frontends, nil
		},
	}, recorder
}

func (f *addressModeFixture) feConfig(t *testing.T, d *SubDefaultController) map[string]interface{} {
	t.Helper()
	config, err := d.GetConfig(context.Background(), &f.dcr.Spec.FeSpec.BaseSpec, "test", dorisv1.Component_FE)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

// checkOutcome checks that err blocks with ReasonFQDNModeRequired and a
// message that contains blocked, or that err is nil and the only event is a
// Warning with each of warning. An empty blocked and warning expect nothing.
func checkOutcome(t *testing.T, err error, events []string, blocked string, warning ...string) {
	t.Helper()
	if blocked != "" {
		held, ok := condition.From(err)
		if !ok || held.Waiting || held.Reason != condition.ReasonFQDNModeRequired {
			t.Fatalf("expected a FQDNModeRequired block, got %v", err)
		}
		if !strings.Contains(err.Error(), blocked) {
			t.Fatalf("block message %q does not contain %q", err.Error(), blocked)
		}
		if len(events) != 0 {
			t.Fatalf("a block recorded events %v", events)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if len(warning) == 0 {
		if len(events) != 0 {
			t.Fatalf("unexpected events %v", events)
		}
		return
	}
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning IPModeDeprecated ") {
		t.Fatalf("expected one IPModeDeprecated Warning, got %v", events)
	}
	for _, w := range warning {
		if !strings.Contains(events[0], w) {
			t.Fatalf("event %q does not contain %q", events[0], w)
		}
	}
}

func TestCheckFEAddressMode(t *testing.T) {
	const (
		noKey     = "http_port = 8030\n"
		fqdnConf  = "http_port = 8030\nenable_fqdn_mode = true\n"
		ipConf    = "http_port = 8030\nenable_fqdn_mode = false\n"
		upperConf = "http_port = 8030\nenable_fqdn_mode = TRUE\n"
		hostname  = "registered by hostname (FQDN mode), such as " + fqdnFE
		cannot    = "cannot check how the frontends of this cluster are registered"
		implicit  = "set enable_fqdn_mode = false in that fe.conf"
	)
	loginFailed := condition.Block(condition.ReasonManagementLoginFailed, errors.New("FE rejected the management login"))
	for _, tc := range []struct {
		name     string
		fixture  *addressModeFixture
		hosts    []string
		queryErr error
		blocked  string
		warning  []string
		noSQL    bool
	}{
		// New clusters.
		{name: "no ConfigMap", fixture: newAddressModeFixture(""), noSQL: true},
		{name: "new cluster in FQDN mode", fixture: newAddressModeFixture(fqdnConf), noSQL: true},
		{name: "new cluster without the key", fixture: newAddressModeFixture(noKey), noSQL: true,
			blocked: "the fe.conf in ConfigMap fe-conf does not set enable_fqdn_mode, so FE would identify itself by its Pod IP (IP mode), which changes whenever the Pod is recreated. A new cluster on Kubernetes must run in FQDN mode: set enable_fqdn_mode = true in that fe.conf"},
		{name: "new cluster with false", fixture: newAddressModeFixture(ipConf), noSQL: true,
			blocked: "the fe.conf in ConfigMap fe-conf sets enable_fqdn_mode = false, so FE would identify itself by its Pod IP"},
		{name: "new cluster with another value", fixture: newAddressModeFixture(upperConf), noSQL: true,
			blocked: "sets enable_fqdn_mode = TRUE instead of true"},
		{name: "an FE that joins external frontends", noSQL: true, fixture: func() *addressModeFixture {
			f := newAddressModeFixture(noKey)
			f.dcr.Spec.FeSpec.FeAddress = &dorisv1.FeAddress{Endpoints: dorisv1.Endpoints{Address: []string{"10.1.0.1"}, Port: 9030}}
			return f
		}()},
		{name: "new cluster with a copy that FE does not read", noSQL: true, blocked: "the fe.conf in ConfigMap fe-conf does not set enable_fqdn_mode", fixture: func() *addressModeFixture {
			f := newAddressModeFixture(noKey)
			f.dcr.Spec.FeSpec.ConfigMapInfo = dorisv1.ConfigMapInfo{ConfigMaps: []dorisv1.MountConfigMapInfo{{ConfigMapName: "copy", MountPath: "/opt/copy"}, {ConfigMapName: "fe-conf"}}}
			f.objects = append(f.objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "copy", Namespace: "test"}, Data: map[string]string{"fe.conf": fqdnConf}})
			return f
		}()},
		// Running clusters.
		{name: "running cluster in FQDN mode", fixture: newAddressModeFixture(fqdnConf).withFE(), noSQL: true},
		{name: "FQDN cluster loses the key", fixture: newAddressModeFixture(noKey).withFE(), hosts: []string{fqdnFE, "10.0.0.2"},
			blocked: "does not set enable_fqdn_mode, so FE would identify itself by its Pod IP (IP mode), but the frontends of this cluster are " + hostname},
		{name: "FQDN cluster gets false", fixture: newAddressModeFixture(ipConf).withFE(), hosts: []string{fqdnFE}, blocked: hostname},
		{name: "IP cluster without the key", fixture: newAddressModeFixture(noKey).withFE(), hosts: []string{"10.0.0.1", "10.0.0.2"},
			warning: []string{"spec.feSpec: the fe.conf in ConfigMap fe-conf does not set enable_fqdn_mode, so FE runs in IP mode, as the frontends of this cluster are registered by Pod IP. IP mode is deprecated", implicit}},
		{name: "IP cluster with false", fixture: newAddressModeFixture(ipConf).withFE(), hosts: []string{"10.0.0.1", "fd00::1"},
			warning: []string{"sets enable_fqdn_mode = false, so FE runs in IP mode, as the frontends"}},
		{name: "unreachable FE without the key", fixture: newAddressModeFixture(noKey).withFE(), queryErr: errors.New("connection refused"),
			blocked: cannot + " (see the Operator log). " + setUsedMode},
		// The FE Pods stay in the mode in which they already run.
		{name: "unreachable FE in IP mode without the key", fixture: newAddressModeFixture(noKey).withIPModeFE(), queryErr: errors.New("connection refused"),
			warning: []string{"does not set enable_fqdn_mode, so FE runs in IP mode; the Operator " + cannot, setUsedMode}},
		{name: "FE in IP mode without the key rejects the login", fixture: newAddressModeFixture(noKey).withIPModeFE(), queryErr: loginFailed,
			warning: []string{"FE rejected the management login (MySQL 1045)", setUsedMode}},
		{name: "FE in IP mode without the key is registered by hostname", fixture: newAddressModeFixture(noKey).withIPModeFE(), hosts: []string{fqdnFE}, blocked: hostname},
		{name: "no frontend without the key", fixture: newAddressModeFixture(noKey).withFE(), blocked: cannot},
		{name: "unreachable FE with false", fixture: newAddressModeFixture(ipConf).withFE(), queryErr: errors.New("connection refused"),
			warning: []string{"sets enable_fqdn_mode = false, so FE runs in IP mode; the Operator " + cannot}},
		// A cluster created again over the PVCs of an earlier one is not new.
		{name: "left PVC without the key", fixture: newAddressModeFixture(noKey).withFEClaim(), queryErr: errors.New("no such host"), blocked: cannot},
		{name: "left PVC with false", fixture: newAddressModeFixture(ipConf).withFEClaim(), queryErr: errors.New("no such host"),
			warning: []string{cannot}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fixture
			f.hosts, f.queryErr = tc.hosts, tc.queryErr
			d, recorder := f.controller(t)
			err := d.CheckFEAddressMode(context.Background(), f.dcr, f.feConfig(t, d))
			checkOutcome(t, err, drainEvents(recorder), tc.blocked, tc.warning...)
			if tc.noSQL && f.queried != 0 {
				t.Fatal(sqlUnused)
			}
		})
	}
}

func TestCheckFQDNMigration(t *testing.T) {
	const (
		starts = "the fe.conf in ConfigMap fe-conf starts FE in FQDN mode, but "
		cannot = starts + "the FE Pods run in IP mode, and the Operator cannot check how the frontends of this cluster are registered (see the Operator log). If Host in SHOW FRONTENDS is an IP, set enable_fqdn_mode = false"
	)
	fe := func(host string, alive bool) *mysql.Frontend { return &mysql.Frontend{Host: host, Alive: alive} }
	pod := func(mode string, ready bool, waiting string) corev1.Pod {
		status := corev1.ContainerStatus{Name: "fe", Ready: ready}
		if waiting != "" {
			status.State.Waiting = &corev1.ContainerStateWaiting{Reason: waiting}
		}
		return corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{feContainer(mode)}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{status}}}
	}
	const ip, fqdn = resource.START_MODEL_IP, resource.START_MODEL_FQDN
	exited := func(restarts int32) corev1.Pod {
		p := pod(ip, false, "")
		p.Status.ContainerStatuses[0].RestartCount = restarts
		p.Status.ContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
		return p
	}
	unreachable := errors.New("connection refused")
	loginFailed := condition.Block(condition.ReasonManagementLoginFailed, errors.New("FE rejected the management login"))
	for _, tc := range []struct {
		name            string
		frontends       []*mysql.Frontend
		err             error
		pods            []corev1.Pod
		reason, message string
	}{
		{name: "every FE is migrated", frontends: []*mysql.Frontend{fe(fqdnFE, true), fe("doris-fe-1", false)}},
		{name: "an IP of an FE that is gone", frontends: []*mysql.Frontend{fe(fqdnFE, true), fe("10.0.0.9", false)}},
		{name: "no FE is migrated", frontends: []*mysql.Frontend{fe("10.0.0.1", true), fe("10.0.0.2", false)}, reason: condition.ReasonAddressModeMismatch,
			message: starts + "SHOW FRONTENDS lists 10.0.0.1, 10.0.0.2 by IP, and an FE in FQDN mode could not find itself there: set enable_fqdn_mode = false in that fe.conf again, or"},
		{name: "one FE is not migrated", frontends: []*mysql.Frontend{fe(fqdnFE, true), fe("10.0.0.2", true), fe("10.0.0.9", false)}, reason: condition.ReasonAddressModeMismatch,
			message: starts + "SHOW FRONTENDS lists 10.0.0.2 by IP, and an FE in FQDN mode could not find itself there: register it by hostname first"},

		{name: "FE works in IP mode and does not answer", err: unreachable, pods: []corev1.Pod{pod(ip, false, "CrashLoopBackOff"), pod(ip, true, "")},
			reason: condition.ReasonAddressModeMismatch, message: cannot},
		{name: "FE works in IP mode and rejects the login", err: loginFailed, pods: []corev1.Pod{pod(ip, true, "")},
			reason: condition.ReasonManagementLoginFailed, message: "FE rejected the management login"},
		{name: "FE works in a mode that the Pod does not tell", err: unreachable, pods: []corev1.Pod{pod(fqdn, true, ""), {Status: pod("", true, "").Status}},
			reason: condition.ReasonAddressModeMismatch, message: cannot},
		{name: "FE is starting in IP mode", err: unreachable, pods: []corev1.Pod{pod(ip, false, "")}, reason: condition.ReasonAddressModeMismatch, message: cannot},
		{name: "FE has no Pod and lists no frontend", reason: condition.ReasonAddressModeMismatch, message: cannot},
		{name: "FE works in FQDN mode and rejects the login", err: loginFailed, pods: []corev1.Pod{pod(fqdn, true, ""), pod(ip, false, "")}},
		{name: "FE keeps failing in IP mode", err: unreachable, pods: []corev1.Pod{pod(ip, false, ""), pod(ip, false, "CrashLoopBackOff")}},
		{name: "FE keeps failing in IP mode, Kubernetes 1.35", err: unreachable, pods: []corev1.Pod{pod(ip, false, ""), exited(1)}},
		{name: "FE failed once in IP mode", err: unreachable, pods: []corev1.Pod{exited(0)}, reason: condition.ReasonAddressModeMismatch, message: cannot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAddressModeFixture("enable_fqdn_mode = true\n")
			for i, pod := range tc.pods {
				pod.ObjectMeta = metav1.ObjectMeta{Name: fmt.Sprintf("doris-fe-%d", i), Namespace: "test", Labels: dorisv1.GenerateStatefulSetSelector(f.dcr, dorisv1.Component_FE)}
				f.objects = append(f.objects, &pod)
			}
			d, _ := f.controller(t)
			d.ShowFrontends = func(context.Context, *dorisv1.DorisCluster) ([]*mysql.Frontend, error) { return tc.frontends, tc.err }
			err := d.checkFQDNMigration(context.Background(), f.dcr, nil)
			held, _ := condition.From(err)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
			} else if held == nil || held.Waiting || held.Reason != tc.reason || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v, want a %s block with %q", err, tc.reason, tc.message)
			}
		})
	}
}

func TestCheckHostType(t *testing.T) {
	const ipConf = "http_port = 8030\nenable_fqdn_mode = false\n"
	hostTypeIP := []corev1.EnvVar{{Name: "TZ", Value: "UTC"}, {Name: "HOST_TYPE", Value: "IP"}}
	blocked := "envVars set HOST_TYPE=IP, so its Pods would register by Pod IP (IP mode), which changes whenever a Pod is recreated. Only a cluster that already runs in IP mode may keep it"
	for _, tc := range []struct {
		name      string
		fixture   *addressModeFixture
		component dorisv1.ComponentType
		envs      []corev1.EnvVar
		hosts     []string
		blocked   string
		warning   []string
	}{
		{name: "no HOST_TYPE", fixture: newAddressModeFixture(""), component: dorisv1.Component_BE,
			envs: []corev1.EnvVar{{Name: "HOST_TYPE", Value: "FQDN"}}},
		{name: "BE in an FQDN cluster", fixture: newAddressModeFixture("").withFE(), component: dorisv1.Component_BE, envs: hostTypeIP, blocked: blocked},
		{name: "CN in an FQDN cluster", fixture: newAddressModeFixture("").withFE(), component: dorisv1.Component_CN, envs: hostTypeIP, blocked: blocked},
		{name: "Broker in an FQDN cluster", fixture: newAddressModeFixture("").withFE(), component: dorisv1.Component_Broker, envs: hostTypeIP, blocked: blocked},
		{name: "BE whose FE may not run in IP mode", fixture: newAddressModeFixture(ipConf).withFE(), component: dorisv1.Component_BE,
			envs: hostTypeIP, hosts: []string{fqdnFE}, blocked: blocked},
		{name: "BE in an IP cluster", fixture: newAddressModeFixture(ipConf).withFE(), component: dorisv1.Component_BE,
			envs: hostTypeIP, hosts: []string{"10.0.0.1"},
			warning: []string{"spec.beSpec: envVars set HOST_TYPE=IP, so its Pods register by Pod IP (IP mode), as FE does. IP mode is deprecated"}},
		{name: "CN in an IP cluster", fixture: newAddressModeFixture(ipConf).withFE(), component: dorisv1.Component_CN,
			envs: hostTypeIP, hosts: []string{"10.0.0.1"}, warning: []string{"spec.cnSpec: envVars set HOST_TYPE=IP"}},
		{name: "BE with external frontends", component: dorisv1.Component_BE, envs: hostTypeIP, fixture: func() *addressModeFixture {
			f := newAddressModeFixture("").withFE()
			f.dcr.Spec.BeSpec.FeAddress = &dorisv1.FeAddress{Endpoints: dorisv1.Endpoints{Address: []string{"10.1.0.1"}, Port: 9030}}
			return f
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fixture
			f.hosts = tc.hosts
			switch tc.component {
			case dorisv1.Component_BE:
				f.dcr.Spec.BeSpec.EnvVars = tc.envs
			case dorisv1.Component_CN:
				f.dcr.Spec.CnSpec = &dorisv1.CnSpec{BaseSpec: dorisv1.BaseSpec{EnvVars: tc.envs}}
			case dorisv1.Component_Broker:
				f.dcr.Spec.BrokerSpec = &dorisv1.BrokerSpec{BaseSpec: dorisv1.BaseSpec{EnvVars: tc.envs}}
			}
			d, recorder := f.controller(t)
			err := d.CheckHostType(context.Background(), f.dcr, tc.component)
			checkOutcome(t, err, drainEvents(recorder), tc.blocked, tc.warning...)
		})
	}
}

func TestCheckDisaggregatedFEAddressMode(t *testing.T) {
	st := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "ddc-fe", Namespace: "test"},
		Spec: appv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ddc-fe"}}}}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "meta-ddc-fe-0", Namespace: "test", Labels: map[string]string{"app": "ddc-fe"}}}
	ddc := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ddc", Namespace: "test"}}
	ipConf := map[string]interface{}{"enable_fqdn_mode": "false"}
	leftOut := map[string]interface{}{"http_port": "8030"}
	const ipMode = ", so FE would identify itself by its Pod IP (IP mode), which changes whenever the Pod is recreated. A new cluster on Kubernetes must run in FQDN mode: set enable_fqdn_mode = true in that fe.conf"
	for _, tc := range []struct {
		name     string
		config   map[string]interface{}
		noFile   bool
		objects  []client.Object
		hosts    []string
		queryErr error
		blocked  string
		warning  []string
	}{
		// The start scripts of the images add the setting only to their own fe.conf.
		{name: "new cluster without a file", noFile: true},
		{name: "new cluster with true", config: map[string]interface{}{"enable_fqdn_mode": "true"}},
		{name: "new cluster, key left out", config: leftOut,
			blocked: "the fe.conf in ConfigMap fe-conf does not set enable_fqdn_mode" + ipMode},
		{name: "existing cluster, key left out", config: leftOut, objects: []client.Object{st.DeepCopy()}},
		{name: "storage of an earlier cluster, key left out", config: leftOut, objects: []client.Object{claim.DeepCopy()}},
		{name: "new cluster with false", config: ipConf,
			blocked: "the fe.conf in ConfigMap fe-conf sets enable_fqdn_mode = false" + ipMode},
		{name: "FQDN cluster gets false", config: ipConf, objects: []client.Object{st.DeepCopy()}, hosts: []string{fqdnFE},
			blocked: "registered by hostname (FQDN mode)"},
		{name: "IP cluster", config: ipConf, objects: []client.Object{st.DeepCopy()}, hosts: []string{"10.0.0.1"},
			warning: []string{"spec.feSpec: the fe.conf in ConfigMap fe-conf sets enable_fqdn_mode = false, so FE runs in IP mode, as the frontends"}},
		{name: "unreachable FE", config: ipConf, objects: []client.Object{claim.DeepCopy()}, queryErr: errors.New("timeout"),
			warning: []string{"the Operator cannot check"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = appv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			recorder := record.NewFakeRecorder(10)
			d := &DisaggregatedSubDefaultController{K8sclient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...).Build(), K8srecorder: recorder}
			queried, configMap := 0, "fe-conf"
			if tc.noFile {
				configMap = ""
			}
			err := d.CheckDisaggregatedFEAddressMode(context.Background(), ddc, configMap, tc.config, st, func() ([]*mysql.Frontend, error) {
				queried++
				var frontends []*mysql.Frontend
				for _, host := range tc.hosts {
					frontends = append(frontends, &mysql.Frontend{Host: host})
				}
				return frontends, tc.queryErr
			})
			checkOutcome(t, err, drainEvents(recorder), tc.blocked, tc.warning...)
			if tc.objects == nil && queried != 0 {
				t.Fatal(sqlUnused)
			}
		})
	}
}

func TestIPModeWithRejectedManagementLogin(t *testing.T) {
	denied := condition.Block(condition.ReasonManagementLoginFailed, errors.New("login rejected (1045)"))
	c := ipModeCluster{created: true, frontends: func() ([]*mysql.Frontend, error) { return nil, denied }}
	if _, err := checkFrontendIPMode(ipModeSetting{}, c); !errors.Is(err, denied) {
		t.Fatalf("lost login failure: %v", err)
	}
	if warning, err := checkFrontendIPMode(ipModeSetting{explicit: true}, c); err != nil || !strings.Contains(warning, "1045") {
		t.Fatalf("explicit IP mode lost its advisory behavior: %q %v", warning, err)
	}
}
