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
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/magiconair/properties"
	"github.com/spf13/viper"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// the fe ports key
const (
	HTTP_PORT     = "http_port"
	RPC_PORT      = "rpc_port"
	QUERY_PORT    = "query_port"
	EDIT_LOG_PORT = "edit_log_port"
)

// the cn or be ports key
const (
	THRIFT_PORT            = "thrift_port"
	BE_PORT                = "be_port"
	WEBSERVER_PORT         = "webserver_port"
	HEARTBEAT_SERVICE_PORT = "heartbeat_service_port"
	BRPC_PORT              = "brpc_port"
)

// the default ResolveKey
const (
	FE_RESOLVEKEY               = "fe.conf"
	BE_RESOLVEKEY               = "be.conf"
	CN_RESOLVEKEY               = "be.conf"
	BROKER_RESOLVEKEY           = "apache_hdfs_broker.conf"
	MS_RESOLVEKEY               = "doris_cloud.conf"
	DefaultMsToken              = "greedisgood9999"
	DefaultMsTokenKey           = "http_token"
	ENABLE_TLS_KEY              = "enable_tls"
	TLS_CERTIFICATE_PATH_KEY    = "tls_certificate_path"
	TLS_PRIVATE_KEY_PATH_KEY    = "tls_private_key_path"
	TLS_CA_CERTIFICATE_PATH_KEY = "tls_ca_certificate_path"
)

const ARROW_FLIGHT_SQL_PORT = "arrow_flight_sql_port"
const BRPC_LISTEN_PORT = "brpc_listen_port"

const BROKER_IPC_PORT = "broker_ipc_port"

const (
	GRACE_SHUTDOWN_WAIT_SECONDS       = "grace_shutdown_wait_seconds"
	GRACE_SHUTDOWN_POST_DELAY_SECONDS = "grace_shutdown_post_delay_seconds"
)

const ENABLE_FQDN = "enable_fqdn_mode"
const START_MODEL_FQDN = "FQDN"
const START_MODEL_IP = "IP"

// defMap the default port about abilities.
var defMap = map[string]int32{
	HTTP_PORT:              8030,
	RPC_PORT:               9020,
	QUERY_PORT:             9030,
	EDIT_LOG_PORT:          9010,
	THRIFT_PORT:            9060,
	BE_PORT:                9060,
	WEBSERVER_PORT:         8040,
	HEARTBEAT_SERVICE_PORT: 9050,
	BRPC_PORT:              8060,
	BROKER_IPC_PORT:        8000,
	BRPC_LISTEN_PORT:       5000,
	ARROW_FLIGHT_SQL_PORT:  -1,
}

// GetStartMode return fe host type, fqdn(host) or ip, from 'fe.conf' enable_fqdn_mode
//
// A fe.conf from a ConfigMap that does not set enable_fqdn_mode = true means
// IP mode, as in released FE images, which use such a file as is. Keep this
// default: clusters created that way run in IP mode, and the readiness probe
// depends on the result, so a change would restart their FE Pods. The
// Operator now rejects that configuration for new clusters.
func GetStartMode(config map[string]interface{}) string {
	// not use configmap
	if len(config) == 0 {
		return START_MODEL_FQDN
	}

	// use configmap
	v, ok := config[ENABLE_FQDN]
	if ok && v.(string) == "true" {
		return START_MODEL_FQDN
	} else {
		return START_MODEL_IP
	}

}

func GetDefaultPort(key string) int32 {
	return defMap[key]
}

// GetDefaultResolveKey returns the name of the configuration file of a component.
func GetDefaultResolveKey(componentType dorisv1.ComponentType) string {
	switch componentType {
	case dorisv1.Component_FE:
		return FE_RESOLVEKEY
	case dorisv1.Component_BE:
		return BE_RESOLVEKEY
	case dorisv1.Component_CN:
		return CN_RESOLVEKEY
	case dorisv1.Component_Broker:
		return BROKER_RESOLVEKEY
	default:
		klog.Infof("the componentType: %s have not default ResolveKey", componentType)
	}
	return ""
}

func ResolveConfigMaps(configMaps []*corev1.ConfigMap, componentType dorisv1.ComponentType) (map[string]interface{}, error) {
	key := GetDefaultResolveKey(componentType)
	for _, configMap := range configMaps {
		if configMap == nil {
			continue
		}
		if value, ok := configMap.Data[key]; ok {
			return ParseDorisConfig([]byte(value), getDefaultDorisHome(componentType), true)
		}
	}
	err := errors.New("not fund configmap ResolveKey: " + key)
	return nil, err
}

// ParseDorisConfig keeps both parser state and the default DORIS_HOME local to
// this call. DCR and DDC controllers parse different components concurrently;
// neither a global Viper nor changes to the process environment are safe here.
// automaticEnv preserves native DCR environment overrides; DDC uses file values.
//
// It leaves out settings that it cannot read, which SkippedSettings names, and
// fails if the Operator needs one of them. The error never contains values.
func ParseDorisConfig(content []byte, dorisHome string, automaticEnv bool) (map[string]interface{}, error) {
	content, skipped, _ := readableConfig(content, dorisHome)
	for _, setting := range skipped {
		if operatorSettings[strings.ToLower(setting.key)] {
			return nil, &UnreadableSettingError{Setting: setting.name, Skipped: skippedNames(skipped)}
		}
	}
	// Read keys without expanding values so a file-defined DORIS_HOME can keep
	// its existing properties expansion semantics. The prepended fallback is
	// only used when the file does not define that exact property itself.
	loader := properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
	raw, err := loader.LoadBytes(content)
	if err != nil {
		return nil, errUnreadableConfig
	}
	hasHome := false
	for _, key := range raw.Keys() {
		if strings.EqualFold(key, "DORIS_HOME") {
			hasHome = true
		}
	}
	if dorisHome != "" {
		content = append([]byte("DORIS_HOME="+dorisHome+"\n"), content...)
	}
	parser := viper.New()
	parser.SetConfigType("properties")
	if automaticEnv {
		parser.AutomaticEnv()
	}
	if err := parser.ReadConfig(bytes.NewReader(content)); err != nil {
		return nil, errUnreadableConfig
	}
	settings := parser.AllSettings()
	// The BE entrypoint exports only uppercase environment variable names.
	// Viper normalizes keys and can consult the Operator's environment.
	if value, ok := raw.Get(skipBEStartupCheckEnv); ok {
		settings[skipBEStartupCheckEnv] = value
	}
	if _, scalar := settings["doris_home"].(string); scalar && dorisHome != "" {
		if !hasHome {
			// A synthetic property must not change existing configuration hashes.
			delete(settings, "doris_home")
		} else if automaticEnv {
			// Preserve the native component-home environment override without
			// modifying the process environment.
			settings["doris_home"] = dorisHome
		}
	}
	// Their presence still counts, for example that of JVM options.
	for _, setting := range skipped {
		if setting.key != "" {
			settings[strings.ToLower(setting.key)] = setting.value
		}
	}
	return settings, nil
}

// errUnreadableConfig replaces errors of the parser, which can contain values.
var errUnreadableConfig = errors.New("the file cannot be read")

// ConfigFileError says which configuration file has the problem.
func ConfigFileError(file, configMap string, err error) error {
	if err == nil {
		return nil
	}
	return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("%s in ConfigMap %q: %w", file, configMap, err))
}

func GetMountConfigMapInfo(c dorisv1.ConfigMapInfo) (finalConfigMaps []dorisv1.MountConfigMapInfo) {

	if c.ConfigMapName != "" {
		finalConfigMaps = append(
			finalConfigMaps,
			dorisv1.MountConfigMapInfo{
				ConfigMapName: c.ConfigMapName,
				MountPath:     "",
			},
		)
	}
	finalConfigMaps = append(finalConfigMaps, c.ConfigMaps...)

	return finalConfigMaps
}

// ConfigFile is a mounted ConfigMap with the configuration file of a component.
type ConfigFile struct {
	ConfigMap *corev1.ConfigMap
	// Dir is the directory where the ConfigMap is mounted.
	Dir   string
	order int
}

// ConfigFiles returns the ConfigMaps of a component that contain its
// configuration file, in the order of the cluster definition, which decided in
// earlier releases. UsedConfigFile returns the one that Doris reads.
func ConfigFiles(spec *dorisv1.BaseSpec, configMaps []*corev1.ConfigMap, component dorisv1.ComponentType) []ConfigFile {
	source := config_env_path
	for _, env := range spec.EnvVars {
		if env.Name == config_env_name {
			source = path.Clean(cmp.Or(env.Value, config_env_path))
		}
	}
	var files []ConfigFile
	for _, ref := range GetMountConfigMapInfo(spec.ConfigMapInfo) {
		configMap := findConfigMap(configMaps, ref.ConfigMapName)
		if configMap == nil {
			continue
		}
		if _, ok := configMap.Data[GetDefaultResolveKey(component)]; !ok {
			continue
		}
		file := ConfigFile{ConfigMap: configMap, Dir: path.Clean(cmp.Or(ref.MountPath, config_env_path)), order: 2}
		switch file.Dir {
		case getDefaultDorisHome(component) + "/conf":
			file.order = 0
		case source:
			file.order = 1
		}
		files = append(files, file)
	}
	return files
}

// UsedConfigFile returns the file that Doris reads, or nil if no ConfigMap has
// one. The startup script of the images links the files of
// CONFIGMAP_MOUNT_PATH, which is /etc/doris by default, into the conf
// directory. It cannot replace those of a ConfigMap that is mounted on the conf
// directory itself. An image with another startup script may read a file from
// any other directory, so the first one counts if both have none.
func UsedConfigFile(files []ConfigFile) *ConfigFile {
	if len(files) == 0 {
		return nil
	}
	used := slices.MinFunc(files, func(a, b ConfigFile) int { return cmp.Compare(a.order, b.order) })
	return &used
}

func findConfigMap(configMaps []*corev1.ConfigMap, name string) *corev1.ConfigMap {
	i := slices.IndexFunc(configMaps, func(cm *corev1.ConfigMap) bool { return cm != nil && cm.Name == name })
	if i < 0 {
		return nil
	}
	return configMaps[i]
}

// CoreConfigMapName is shared by the ConfigMap watch and the startup parser.
func CoreConfigMapName(info dorisv1.ConfigMapInfo) string {
	for _, ref := range GetMountConfigMapInfo(info) {
		if ref.MountPath == "" || path.Clean(ref.MountPath) == ConfigEnvPath {
			return ref.ConfigMapName
		}
	}
	return ""
}

// ResolveMountedConfigMaps parses the configuration file that Doris reads.
// Without one, Doris uses the file of its image, and the settings are empty. It
// also returns the watched ConfigMap, unless Doris reads the file from another
// one, which does not opt into restart monitoring.
func ResolveMountedConfigMaps(spec *dorisv1.BaseSpec, configMaps []*corev1.ConfigMap, component dorisv1.ComponentType) (map[string]interface{}, *corev1.ConfigMap, error) {
	name := CoreConfigMapName(spec.ConfigMapInfo)
	watched := findConfigMap(configMaps, name)
	if name != "" && watched == nil {
		return nil, nil, fmt.Errorf("core ConfigMap %q not found", name)
	}
	used := UsedConfigFile(ConfigFiles(spec, configMaps, component))
	if used == nil {
		return map[string]interface{}{}, watched, nil
	}
	if used.ConfigMap != watched {
		watched = nil
	}
	config, err := ResolveConfigMaps([]*corev1.ConfigMap{used.ConfigMap}, component)
	return config, watched, ConfigFileError(GetDefaultResolveKey(component), used.ConfigMap.Name, err)
}

// SkippedMountedSettings is SkippedSettings for the file of a DorisCluster component.
func SkippedMountedSettings(configMap *corev1.ConfigMap, component dorisv1.ComponentType) (names []string, unread bool) {
	return SkippedSettings(configMap.Data[GetDefaultResolveKey(component)], getDefaultDorisHome(component))
}

func GetDorisCoreConfigMapNames(dcr *dorisv1.DorisCluster) map[dorisv1.ComponentType]string {
	dorisCoreConfigMaps := map[dorisv1.ComponentType]string{}
	if dcr.Spec.FeSpec != nil {
		if cm := CoreConfigMapName(dcr.Spec.FeSpec.ConfigMapInfo); cm != "" {
			dorisCoreConfigMaps[dorisv1.Component_FE] = cm
		}
	}

	if dcr.Spec.BeSpec != nil {
		if cm := CoreConfigMapName(dcr.Spec.BeSpec.ConfigMapInfo); cm != "" {
			dorisCoreConfigMaps[dorisv1.Component_BE] = cm
		}
	}

	if dcr.Spec.CnSpec != nil {
		if cm := CoreConfigMapName(dcr.Spec.CnSpec.ConfigMapInfo); cm != "" {
			dorisCoreConfigMaps[dorisv1.Component_CN] = cm
		}
	}

	if dcr.Spec.BrokerSpec != nil {
		if cm := CoreConfigMapName(dcr.Spec.BrokerSpec.ConfigMapInfo); cm != "" {
			dorisCoreConfigMaps[dorisv1.Component_Broker] = cm
		}
	}

	return dorisCoreConfigMaps
}

const (
	// BE_NODE_ROLE is the be.conf key that sets the role a BE registers with.
	BE_NODE_ROLE = "be_node_role"
	// BENodeRoleComputation is the role of a BE that only computes and stores
	// no tablets. The default role, mix, also stores tablets.
	BENodeRoleComputation = "computation"
)

// IsComputationNode reports whether a parsed be.conf makes the BE register as
// a computation node. BE lowercases be_node_role before reporting it to FE.
func IsComputationNode(config map[string]interface{}) bool {
	role, _ := config[BE_NODE_ROLE].(string)
	return strings.EqualFold(strings.TrimSpace(role), BENodeRoleComputation)
}
