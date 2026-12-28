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
	"net"
	"strconv"
	"strings"
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A Doris node identifies itself to FE either by its hostname (FQDN mode) or
// by its IP (IP mode). A Pod IP changes whenever the Pod is recreated, and a
// node in IP mode then no longer finds itself in the cluster metadata. So a
// new cluster on Kubernetes must run in FQDN mode. A cluster that already runs
// in IP mode, for example with static Pod IPs, is managed as before and gets
// Warning events. The Operator never switches a cluster between the modes:
// that needs the migration that the Doris documentation describes. An FE that
// restarts in the wrong mode cannot join, so the Operator asks Doris before it
// changes the mode of FE Pods.

// frontendQueryTimeout bounds each connection, read and write of a query to FE.
const frontendQueryTimeout = 5 * time.Second

const (
	ipModeDeprecation = "IP mode is deprecated on Kubernetes and works only while the Pod IPs never change; migrate the cluster to FQDN mode."
	// implicitIPModeNote warns a cluster whose fe.conf leaves out
	// enable_fqdn_mode, which newer FE images treat as FQDN mode.
	implicitIPModeNote = " Newer FE images start in FQDN mode when fe.conf does not set enable_fqdn_mode; to keep IP mode after upgrading the FE image, set enable_fqdn_mode = false in that fe.conf."
	// setUsedMode helps when the fe.conf does not set enable_fqdn_mode and the
	// Operator cannot see the registration.
	setUsedMode = "Set the mode that the cluster has used so far, because an FE cannot join in the other one: enable_fqdn_mode = false if Host in SHOW FRONTENDS is an IP, or enable_fqdn_mode = true if it is a hostname"
)

// ipModeSetting describes a fe.conf that starts FE in IP mode.
type ipModeSetting struct {
	// text says what the fe.conf sets, as the start of a sentence.
	text string
	// explicit is true when the fe.conf sets enable_fqdn_mode = false, which
	// chooses IP mode. Leaving the key out gave IP mode in released images,
	// and is also how new clusters end up in IP mode by mistake.
	explicit bool
	// fix tells how to choose FQDN mode instead.
	fix string
}

// ipModeCluster holds what decides whether a cluster may run in IP mode.
type ipModeCluster struct {
	// name is namespace/name, for the log.
	name string
	// created is false for a cluster that has never had an FE: it has
	// neither an FE StatefulSet nor a PVC of one.
	created bool
	// running is true when the FE Pods already run in IP mode, so that they
	// stay in the same mode.
	running bool
	// frontends lists the frontends of the cluster.
	frontends func() ([]*mysql.Frontend, error)
}

// checkFrontendIPMode returns a Block error when FE may not start in IP mode
// as the setting asks: the cluster is new, or its frontends are registered by
// hostname. When the cluster already runs in IP mode, it returns the message
// of a Warning event. When the registration cannot be read, it trusts an
// explicit enable_fqdn_mode = false, and FE Pods that already run in IP mode.
func checkFrontendIPMode(s ipModeSetting, c ipModeCluster) (string, error) {
	if !c.created {
		return "", condition.Block(condition.ReasonFQDNModeRequired, fmt.Errorf(
			"%s, so FE would identify itself by its Pod IP (IP mode), which changes whenever the Pod is recreated. A new cluster on Kubernetes must run in FQDN mode: %s",
			s.text, s.fix))
	}
	frontends, err := c.frontends()
	if err == nil && len(frontends) == 0 {
		err = errors.New("SHOW FRONTENDS returned no frontend")
	}
	if err != nil {
		klog.Infof("%s: cannot read how the frontends are registered to check IP mode: %s", c.name, err.Error())
		trusted, note := s.explicit || c.running, ipModeDeprecation
		if !s.explicit {
			note += " " + setUsedMode
		}
		if held, ok := condition.From(err); ok && held.Reason == condition.ReasonManagementLoginFailed {
			if !trusted {
				return "", err
			}
			return fmt.Sprintf("%s. FE rejected the management login (MySQL 1045), so the Operator cannot verify the current registration mode. %s", s.text, note), nil
		}
		if !trusted {
			return "", condition.Block(condition.ReasonFQDNModeRequired, fmt.Errorf(
				"%s, so FE would run in IP mode, and the Operator cannot check how the frontends of this cluster are registered (see the Operator log). %s", s.text, setUsedMode))
		}
		return fmt.Sprintf("%s, so FE runs in IP mode; the Operator cannot check how the frontends of this cluster are registered (see the Operator log). %s",
			s.text, note), nil
	}
	for _, fe := range frontends {
		if net.ParseIP(fe.Host) == nil {
			return "", condition.Block(condition.ReasonFQDNModeRequired, fmt.Errorf(
				"%s, so FE would identify itself by its Pod IP (IP mode), but the frontends of this cluster are registered by hostname (FQDN mode), such as %s, and an FE in IP mode could not find itself among them: %s",
				s.text, fe.Host, s.fix))
		}
	}
	message := fmt.Sprintf("%s, so FE runs in IP mode, as the frontends of this cluster are registered by Pod IP. %s", s.text, ipModeDeprecation)
	if !s.explicit {
		message += implicitIPModeNote
	}
	return message, nil
}

// CheckFEAddressMode returns a Block error when the fe.conf of a DorisCluster
// would start FE in IP mode, unless the cluster already runs in IP mode. For a
// cluster that does, it records a Warning event.
func (d *SubDefaultController) CheckFEAddressMode(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) error {
	_, message, err := d.frontendIPMode(ctx, dcr, config)
	if err != nil || message == "" {
		return err
	}
	d.K8srecorder.Event(dcr, string(EventWarning), string(IPModeDeprecated), "spec.feSpec: "+message)
	return nil
}

// CheckHostType returns a Block error when the envVars of a BE, CN or Broker
// set HOST_TYPE=IP, which registers its Pods by Pod IP, unless FE may run in
// IP mode too. For a cluster that already runs in IP mode, it records a
// Warning event. A component that uses frontends outside the cluster must use
// their mode, so it is not checked.
func (d *SubDefaultController) CheckHostType(ctx context.Context, dcr *dorisv1.DorisCluster, componentType dorisv1.ComponentType) error {
	var spec *dorisv1.BaseSpec
	var label string
	switch componentType {
	case dorisv1.Component_BE:
		spec, label = &dcr.Spec.BeSpec.BaseSpec, "spec.beSpec"
	case dorisv1.Component_CN:
		spec, label = &dcr.Spec.CnSpec.BaseSpec, "spec.cnSpec"
	case dorisv1.Component_Broker:
		spec, label = &dcr.Spec.BrokerSpec.BaseSpec, "spec.brokerSpec"
	default:
		return nil
	}
	if !resource.HostTypeIP(spec.EnvVars) || dcr.Spec.FeSpec == nil {
		return nil
	}
	if addr, _ := dorisv1.GetConfigFEAddrForAccess(dcr, componentType); addr != "" {
		return nil
	}
	config, err := d.GetConfig(ctx, &dcr.Spec.FeSpec.BaseSpec, dcr.Namespace, dorisv1.Component_FE)
	if err != nil {
		return err
	}
	ipMode, _, err := d.frontendIPMode(ctx, dcr, config)
	if err != nil {
		if _, held := condition.From(err); !held {
			return err
		}
	}
	if !ipMode || err != nil {
		return condition.Block(condition.ReasonFQDNModeRequired, errors.New(
			"envVars set HOST_TYPE=IP, so its Pods would register by Pod IP (IP mode), which changes whenever a Pod is recreated. Only a cluster that already runs in IP mode may keep it, and the FE of this cluster does not (see spec.feSpec). Remove HOST_TYPE=IP; if Pods are already registered by IP, migrate them to FQDN mode first"))
	}
	d.K8srecorder.Event(dcr, string(EventWarning), string(IPModeDeprecated),
		label+": envVars set HOST_TYPE=IP, so its Pods register by Pod IP (IP mode), as FE does. "+ipModeDeprecation)
	return nil
}

// frontendIPMode reports whether the fe.conf of a DorisCluster starts FE in IP
// mode. If so, it returns a Block error when FE may not run in IP mode, or the
// message of a Warning event. An FE that joins frontends outside the cluster
// must use their mode, so it is not checked.
func (d *SubDefaultController) frontendIPMode(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) (bool, string, error) {
	if dcr.Spec.FeSpec == nil {
		return false, "", nil
	}
	if addr, _ := dorisv1.GetConfigFEAddrForAccess(dcr, dorisv1.Component_FE); addr != "" {
		return false, "", nil
	}
	fqdn := resource.GetStartMode(config) == resource.START_MODEL_FQDN
	created, running, err := d.feCreated(ctx, dcr)
	if err != nil {
		return !fqdn, "", err
	}
	if fqdn {
		if !running {
			return false, "", nil
		}
		return false, "", d.checkFQDNMigration(ctx, dcr, config)
	}
	message, err := checkFrontendIPMode(d.feIPModeSetting(ctx, dcr, config), ipModeCluster{
		name:    dcr.Namespace + "/" + dcr.Name,
		created: created,
		running: running,
		frontends: func() ([]*mysql.Frontend, error) {
			return d.readFrontends(ctx, dcr, config)
		},
	})
	return true, message, err
}

// checkFQDNMigration returns a Block error if FE Pods that run in IP mode would
// restart in FQDN mode while an FE is registered by IP. Only the registration of
// an FE that is gone may stay an IP.
func (d *SubDefaultController) checkFQDNMigration(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) error {
	const (
		undo    = "set enable_fqdn_mode = false in that fe.conf again"
		migrate = "as the Doris documentation describes for the migration to FQDN mode"
	)
	file := d.feConfFile(ctx, dcr)
	frontends, err := d.readFrontends(ctx, dcr, config)
	if err != nil || len(frontends) == 0 {
		klog.Infof("%s/%s: cannot read how the frontends are registered to check the change to FQDN mode: %v", dcr.Namespace, dcr.Name, err)
		pods, listErr := k8s.GetPods(ctx, d.K8sclient, dcr.Namespace, dorisv1.GenerateStatefulSetSelector(dcr, dorisv1.Component_FE))
		if listErr != nil {
			return listErr
		}
		if !needIPMode(pods.Items) {
			return nil
		}
		if held, ok := condition.From(err); ok && held.Reason == condition.ReasonManagementLoginFailed {
			return err
		}
		return condition.Block(condition.ReasonAddressModeMismatch, fmt.Errorf(
			"%s starts FE in FQDN mode, but the FE Pods run in IP mode, and the Operator cannot check how the frontends of this cluster are registered (see the Operator log). If Host in SHOW FRONTENDS is an IP, %s, or first register each FE by hostname, %s",
			file, undo, migrate))
	}

	var ips, lost []string
	for _, fe := range frontends {
		if net.ParseIP(fe.Host) == nil {
			continue
		}
		ips = append(ips, fe.Host)
		if fe.Alive {
			lost = append(lost, fe.Host)
		}
	}
	const reject = "%s starts FE in FQDN mode, but SHOW FRONTENDS lists %s by IP, and an FE in FQDN mode could not find itself there: "
	switch {
	case len(ips) == len(frontends):
		return condition.Block(condition.ReasonAddressModeMismatch, fmt.Errorf(reject+"%s, or first register each FE by hostname, %s",
			file, strings.Join(ips, ", "), undo, migrate))
	case len(lost) != 0:
		return condition.Block(condition.ReasonAddressModeMismatch, fmt.Errorf(reject+"register it by hostname first, %s, or drop it from Doris if it joined by mistake",
			file, strings.Join(lost, ", "), migrate))
	}
	return nil
}

// needIPMode reports whether FE Pods may be able to start only in IP mode. They
// do not need it if the ready Pods run in FQDN mode, or if none is ready and FE
// keeps failing, for example because the frontends are registered by hostname.
func needIPMode(pods []corev1.Pod) bool {
	works, fails := false, false
	for _, pod := range pods {
		if k8s.PodIsReady(&pod.Status) {
			if resource.FEStartMode(&pod.Spec) != resource.START_MODEL_FQDN {
				return true
			}
			works = true
		}
		for _, c := range pod.Status.ContainerStatuses {
			fails = fails || runtimeuser.InBackOff(c)
		}
	}
	return !works && !fails
}

// feCreated reports whether a DorisCluster has had an FE: its FE StatefulSet
// exists, or a PVC of it remains, for example after the cluster was deleted
// and created again. It also reports whether FE Pods run in IP mode.
func (d *SubDefaultController) feCreated(ctx context.Context, dcr *dorisv1.DorisCluster) (created, running bool, err error) {
	var st appv1.StatefulSet
	key := client.ObjectKey{Namespace: dcr.Namespace, Name: dorisv1.GenerateComponentStatefulSetName(dcr, dorisv1.Component_FE)}
	if err := d.K8sclient.Get(ctx, key, &st); err == nil {
		return true, resource.FEStartMode(&st.Spec.Template.Spec) == resource.START_MODEL_IP, nil
	} else if !apierrors.IsNotFound(err) {
		return false, false, err
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := d.K8sclient.List(ctx, &pvcs, client.InNamespace(dcr.Namespace),
		client.MatchingLabels(dorisv1.GenerateStatefulSetSelector(dcr, dorisv1.Component_FE))); err != nil {
		return false, false, err
	}
	return len(pvcs.Items) != 0, false, nil
}

// feConfFile names the fe.conf of a DorisCluster in a message.
func (d *SubDefaultController) feConfFile(ctx context.Context, dcr *dorisv1.DorisCluster) string {
	spec := &dcr.Spec.FeSpec.BaseSpec
	configMaps, err := k8s.GetConfigMaps(ctx, d.K8sclient, dcr.Namespace, resource.GetMountConfigMapInfo(spec.ConfigMapInfo))
	if used := resource.UsedConfigFile(resource.ConfigFiles(spec, configMaps, dorisv1.Component_FE)); err == nil && used != nil {
		return "the fe.conf in ConfigMap " + used.ConfigMap.Name
	}
	return "the fe.conf"
}

// feIPModeSetting describes the fe.conf of a DorisCluster that starts FE in IP
// mode.
func (d *SubDefaultController) feIPModeSetting(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) ipModeSetting {
	file := d.feConfFile(ctx, dcr)
	s := ipModeSetting{fix: "set enable_fqdn_mode = true in that fe.conf"}
	switch value, set := resource.FQDNModeValue(config); {
	case !set:
		s.text = file + " does not set enable_fqdn_mode"
	case value == "false":
		s.text, s.explicit = file+" sets enable_fqdn_mode = false", true
	default:
		s.text = fmt.Sprintf("%s sets enable_fqdn_mode = %s instead of true", file, value)
	}
	return s
}

// readFrontends runs SHOW FRONTENDS on the FE Service of a DorisCluster.
func (d *SubDefaultController) readFrontends(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) ([]*mysql.Frontend, error) {
	if d.ShowFrontends != nil {
		return d.ShowFrontends(ctx, dcr)
	}
	db, err := d.ConnectFE(ctx, dcr, config, mysql.NewDorisSqlDB)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.ShowFrontends()
}

// ConnectFE connects to the FE Service of a DorisCluster with connect, which
// returns the FE that answers there or the master.
func (d *SubDefaultController) ConnectFE(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{},
	connect func(mysql.DBConfig, *mysql.TLSConfig, *corev1.Secret) (*mysql.DB, error)) (*mysql.DB, error) {
	user, password, err := ManagementCredentials(ctx, d.K8sclient, dcr)
	if err != nil {
		return nil, err
	}
	tlsConfig, secretName := d.FindSecretTLSConfig(config, dcr)
	var secret *corev1.Secret
	if tlsConfig != nil && secretName != "" {
		if secret, err = k8s.GetSecret(ctx, d.K8sclient, dcr.Namespace, secretName); err != nil {
			return nil, err
		}
	}
	return connect(mysql.DBConfig{
		User:     user,
		Password: password,
		// The Operator may run in another namespace.
		Host:     dorisv1.GenerateExternalServiceName(dcr, dorisv1.Component_FE) + "." + dcr.Namespace,
		Port:     strconv.Itoa(int(resource.GetPort(config, resource.QUERY_PORT))),
		Database: "mysql",
		Timeout:  frontendQueryTimeout,
	}, tlsConfig, secret)
}

// CheckDisaggregatedFEAddressMode is CheckFEAddressMode for the FE of a
// DorisDisaggregatedCluster, whose image starts in IP mode only when fe.conf
// sets enable_fqdn_mode = false. configMap names the ConfigMap with that
// fe.conf. st is the rendered FE StatefulSet; its PVCs carry its selector
// labels.
func (d *DisaggregatedSubDefaultController) CheckDisaggregatedFEAddressMode(ctx context.Context, ddc client.Object, configMap string, config map[string]interface{},
	st *appv1.StatefulSet, frontends func() ([]*mysql.Frontend, error)) error {
	if !resource.IsDisaggregatedFEIPMode(config) {
		return nil
	}
	created, err := d.statefulSetCreated(ctx, st)
	if err != nil {
		return err
	}
	file := "the fe.conf"
	if configMap != "" {
		file = "the fe.conf in ConfigMap " + configMap
	}
	message, err := checkFrontendIPMode(ipModeSetting{
		text:     file + " sets enable_fqdn_mode = false",
		explicit: true,
		fix:      "remove enable_fqdn_mode = false from that fe.conf",
	}, ipModeCluster{name: ddc.GetNamespace() + "/" + ddc.GetName(), created: created, frontends: frontends})
	if err != nil {
		return err
	}
	d.K8srecorder.Event(ddc, string(EventWarning), string(IPModeDeprecated), "spec.feSpec: "+message)
	return nil
}

// statefulSetCreated reports whether a rendered StatefulSet exists, or a PVC
// of it remains.
func (d *DisaggregatedSubDefaultController) statefulSetCreated(ctx context.Context, st *appv1.StatefulSet) (bool, error) {
	var live appv1.StatefulSet
	err := d.K8sclient.Get(ctx, client.ObjectKeyFromObject(st), &live)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := d.K8sclient.List(ctx, &pvcs, client.InNamespace(st.Namespace), client.MatchingLabels(st.Spec.Selector.MatchLabels)); err != nil {
		return false, err
	}
	return len(pvcs.Items) != 0, nil
}
