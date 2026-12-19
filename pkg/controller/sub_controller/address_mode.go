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
	"time"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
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
// that needs the migration that the Doris documentation describes.

// frontendQueryTimeout bounds the query that reads how the frontends of a
// cluster are registered.
const frontendQueryTimeout = 5 * time.Second

const (
	ipModeDeprecation = "IP mode is deprecated on Kubernetes and works only while the Pod IPs never change; migrate the cluster to FQDN mode."
	// implicitIPModeNote warns a cluster whose fe.conf leaves out
	// enable_fqdn_mode, which newer FE images treat as FQDN mode.
	implicitIPModeNote = " Newer FE images start in FQDN mode when fe.conf does not set enable_fqdn_mode; to keep IP mode after upgrading the FE image, set enable_fqdn_mode = false in that fe.conf."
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
	// frontends lists the frontends of the cluster.
	frontends func() ([]*mysql.Frontend, error)
}

// checkFrontendIPMode returns a Block error when FE may not start in IP mode
// as the setting asks: the cluster is new, or its frontends are registered by
// hostname. When the cluster already runs in IP mode, it returns the message
// of a Warning event. When the registration cannot be read, it trusts only an
// explicit enable_fqdn_mode = false.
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
		if !s.explicit {
			return "", condition.Block(condition.ReasonFQDNModeRequired, fmt.Errorf(
				"%s, so FE would run in IP mode, and the Operator cannot check how the frontends of this cluster are registered (see the Operator log). Set enable_fqdn_mode = true in that fe.conf, or, if the cluster runs in IP mode on purpose, for example with static Pod IPs, set enable_fqdn_mode = false",
				s.text))
		}
		return fmt.Sprintf("%s, so FE runs in IP mode; the Operator cannot check how the frontends of this cluster are registered (see the Operator log). %s",
			s.text, ipModeDeprecation), nil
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
	config, err := d.GetConfig(ctx, &dcr.Spec.FeSpec.ConfigMapInfo, dcr.Namespace, dorisv1.Component_FE)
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
	if dcr.Spec.FeSpec == nil || resource.GetStartMode(config) == resource.START_MODEL_FQDN {
		return false, "", nil
	}
	if addr, _ := dorisv1.GetConfigFEAddrForAccess(dcr, dorisv1.Component_FE); addr != "" {
		return false, "", nil
	}
	created, err := d.feCreated(ctx, dcr)
	if err != nil {
		return true, "", err
	}
	message, err := checkFrontendIPMode(d.feIPModeSetting(ctx, dcr, config), ipModeCluster{
		name:    dcr.Namespace + "/" + dcr.Name,
		created: created,
		frontends: func() ([]*mysql.Frontend, error) {
			return d.readFrontends(ctx, dcr, config)
		},
	})
	return true, message, err
}

// feCreated reports whether a DorisCluster has had an FE: its FE StatefulSet
// exists, or a PVC of it remains, for example after the cluster was deleted
// and created again.
func (d *SubDefaultController) feCreated(ctx context.Context, dcr *dorisv1.DorisCluster) (bool, error) {
	var st appv1.StatefulSet
	key := client.ObjectKey{Namespace: dcr.Namespace, Name: dorisv1.GenerateComponentStatefulSetName(dcr, dorisv1.Component_FE)}
	err := d.K8sclient.Get(ctx, key, &st)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := d.K8sclient.List(ctx, &pvcs, client.InNamespace(dcr.Namespace),
		client.MatchingLabels(dorisv1.GenerateStatefulSetSelector(dcr, dorisv1.Component_FE))); err != nil {
		return false, err
	}
	return len(pvcs.Items) != 0, nil
}

// feIPModeSetting describes the fe.conf of a DorisCluster that starts FE in IP
// mode.
func (d *SubDefaultController) feIPModeSetting(ctx context.Context, dcr *dorisv1.DorisCluster, config map[string]interface{}) ipModeSetting {
	file := "the fe.conf"
	for _, info := range resource.GetMountConfigMapInfo(dcr.Spec.FeSpec.ConfigMapInfo) {
		cm, err := k8s.GetConfigMap(ctx, d.K8sclient, dcr.Namespace, info.ConfigMapName)
		if err != nil {
			continue
		}
		if _, ok := cm.Data[resource.FE_RESOLVEKEY]; ok {
			file = "the fe.conf in ConfigMap " + info.ConfigMapName
			break
		}
	}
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
	db, err := mysql.NewDorisSqlDB(mysql.DBConfig{
		User:     user,
		Password: password,
		// The Operator may run in another namespace.
		Host:     dorisv1.GenerateExternalServiceName(dcr, dorisv1.Component_FE) + "." + dcr.Namespace,
		Port:     strconv.Itoa(int(resource.GetPort(config, resource.QUERY_PORT))),
		Database: "mysql",
		Timeout:  frontendQueryTimeout,
	}, tlsConfig, secret)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.ShowFrontends()
}

// ManagementCredentials returns the user and password that the Operator uses
// to manage the nodes of a DorisCluster.
func ManagementCredentials(ctx context.Context, c client.Client, dcr *dorisv1.DorisCluster) (string, string, error) {
	if dcr.Spec.AuthSecretProviderClass != "" {
		return resource.ReadManagementCSI(dcr)
	}
	secret, err := k8s.GetManagementSecret(ctx, c, dcr.Namespace, dcr.Spec.AuthSecret)
	if err != nil {
		return "", "", err
	}
	user, password := dorisv1.GetClusterSecret(dcr, secret)
	return user, password, nil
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
