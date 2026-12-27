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

package v1

import (
	scaling "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	AnnotationDebugKey      = "selectdb.com.doris/runmode"
	AnnotationDebugDorisKey = "apache.org.doris/runmode"
	AnnotationDebugValue    = "debug"
)

const (
	// AnnotationReconcilePaused pauses the reconciliation of a DorisCluster or DorisDisaggregatedCluster.
	AnnotationReconcilePaused = "apache.org.doris/reconcile-paused"
	// AnnotationReconcilePausedLegacy preserves compatibility with older SelectDB releases.
	AnnotationReconcilePausedLegacy = "selectdb.com.doris/reconcile-paused"
)

// DorisClusterSpec defines the desired state of DorisCluster
type DorisClusterSpec struct {
	// RuntimeConfigPersistence preserves mutable configuration on an existing PVC.
	// When omitted, new clusters enable it where safe storage exists; existing
	// clusters keep their previous behavior until explicitly migrated.
	RuntimeConfigPersistence *RuntimeConfigPersistenceSpec `json:"runtimeConfigPersistence,omitempty"`

	//defines the fe cluster state that will be created by operator.
	FeSpec *FeSpec `json:"feSpec,omitempty"`

	//defines the be cluster state pod that will be created by operator.
	BeSpec *BeSpec `json:"beSpec,omitempty"`

	//defines the cn cluster state that will be created by operator.
	CnSpec *CnSpec `json:"cnSpec,omitempty"`

	//defines the broker state that will be created by operator.
	BrokerSpec *BrokerSpec `json:"brokerSpec,omitempty"`

	//administrator for register or drop component from fe cluster. adminUser for all component register and operator drop component.
	//+Deprecated, from 1.4.1 please use secret config username and password.
	AdminUser *AdminUser `json:"adminUser,omitempty"`

	// the name of secret that type is `kubernetes.io/basic-auth` and contains keys username, password for management doris node in cluster as fe, be register.
	// the password key is `password`. the username defaults to `root` and is omitempty.
	AuthSecret string `json:"authSecret,omitempty"`

	// AuthSecretProviderClass names a Secrets Store CSI SecretProviderClass in
	// the cluster namespace for node registration. Provide username and plaintext
	// password files for root or a user with NODE_PRIV. Requires a separate
	// Operator mount binding. Mutually exclusive with authSecret and adminUser.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	AuthSecretProviderClass string `json:"authSecretProviderClass,omitempty"`

	// EnableRestartWhenConfigChange configmap monitoring, default is false.
	// When EnableRestartWhenConfigChange is true, changing the doris core configmap will cause a rolling restart of the corresponding node
	EnableRestartWhenConfigChange bool `json:"enableRestartWhenConfigChange,omitempty"`

	// KerberosInfo contains a series of access key files, Provides access to kerberos.
	KerberosInfo *KerberosInfo `json:"kerberosInfo,omitempty"`

	// SharedPersistentVolumeClaims used to configure the shared pvc that needs to be mounted on the pod
	SharedPersistentVolumeClaims []SharedPersistentVolumeClaim `json:"sharedPersistentVolumeClaims,omitempty"`
}

type SharedPersistentVolumeClaim struct {
	// MountPath is absolute or starts with ${DORIS_HOME} or $DORIS_HOME, expanded for each component.
	// Use a separate directory outside component data, configuration and other volume mounts. Conflicts block the affected workload.
	MountPath string `json:"mountPath,omitempty"`

	// the shared PersistentVolumeClaim's name
	// PersistentVolumeClaim AccessModes must include ReadWriteMany, Please create the ReadWriteMany pvc before deploying doris cluster.
	// Doris Operator will check the pvc exists or not, the AccessMode is ReadWriteMany or not.
	PersistentVolumeClaimName string `json:"persistentVolumeClaimName,omitempty"`

	// ReadOnly mounts the claim read-only for every selected component. Defaults to false.
	ReadOnly bool `json:"readOnly,omitempty"`

	// SupportComponents selects the components that mount the claim. Empty selects all components.
	SupportComponents []ComponentType `json:"supportComponents,omitempty"`
}

type KerberosInfo struct {
	// Krb5ConfigMap is the name of configmap within 'krb5.conf'
	Krb5ConfigMap string `json:"krb5ConfigMap,omitempty"`

	// SecretName is the name of sercet within '*.keytab' files,
	// refer to the following command to create a Secret :
	// 	'kubectl create secret generic {secret-name} --from-file=. '
	KeytabSecretName string `json:"keytabSecretName,omitempty"`

	// KeytabPath is the path where the Secret is finally stored inside the pod. default '/etc/keytab/'.
	// It is not recommended to modify it unless necessary.
	// This path is the path filled in when configuring "hadoop.kerberos.keytab".
	KeytabPath string `json:"keytabPath,omitempty"`
}

// AdminUser describe administrator for manage components in specified cluster.
type AdminUser struct {
	//the user name for admin service's node.
	Name string `json:"name,omitempty"`

	//password, login to doris db.
	Password string `json:"password,omitempty"`
}

// VolumePermissionMigration specifies how a workload adopts existing PVCs.
type VolumePermissionMigration struct {
	// Mode defaults to Auto. VerifyOnly checks prepared volumes as the target identity.
	// +kubebuilder:validation:Enum=Auto;VerifyOnly
	// +optional
	Mode *string `json:"mode,omitempty"`

	// Source and Target specify the direction of an externally prepared migration.
	// +optional
	Source *VolumePermissionIdentity `json:"source,omitempty"`
	// +optional
	Target *VolumePermissionIdentity `json:"target,omitempty"`
}

// VolumePermissionIdentity is the numeric owner of a workload's data.
type VolumePermissionIdentity struct {
	// +kubebuilder:validation:Minimum=0
	UID int64 `json:"uid"`
	// +kubebuilder:validation:Minimum=0
	GID int64 `json:"gid"`
}

// FeSpec describes a template for creating copies of a fe software service.
type FeSpec struct {
	// HeapMemory sets the initial and maximum FE heap for JDK 8 and 17.
	// Use a positive whole number of MiB below limits.memory, e.g. 4Gi.
	// Omit to follow the FE heap policy. Conflicts with explicit JVM options.
	// +optional
	HeapMemory *resource.Quantity `json:"heapMemory,omitempty"`

	// InitialRootPasswordSecretProviderClass names a Secrets Store CSI SecretProviderClass
	// in this namespace for new databases only. Provide username (root) and exactly
	// one of passwordHash (a '*' followed by 40 hex digits, double SHA-1) or password
	// (plaintext). Do not also set initial_root_password in FE configuration.
	// Management credentials are configured separately with authSecret or authSecretProviderClass.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	InitialRootPasswordSecretProviderClass string `json:"initialRootPasswordSecretProviderClass,omitempty"`

	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	//the number of fe in election. electionNumber <= replicas, left as observers. default value=3
	ElectionNumber *int32 `json:"electionNumber,omitempty"`

	//the foundation spec for creating be software services.
	BaseSpec `json:",inline"`
}

// BeSpec describes a template for creating copies of a be software service.
type BeSpec struct {
	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	//the foundation spec for creating be software services.
	BaseSpec `json:",inline"`

	// EnableWorkloadGroup enables Workload Group CPU control. Default value is 'false'.
	// A root BE runs its container in privileged mode. A non-root BE keeps its unprivileged
	// container, and the Operator adds the privileged doris-cgroup-helper sidecar. The helper
	// requires Kubernetes 1.29 or later, and Linux cgroup v2, the CPU controller and a
	// containerd systemd scope on the node.
	// Please confirm whether the host machine and k8s cluster allow the privileged container.
	// Doris workloadgroup reference document: https://doris.apache.org/docs/admin-manual/resource-admin/workload-group
	EnableWorkloadGroup bool `json:"enableWorkloadGroup,omitempty"`

	// SystemInitMode chooses a privileged Operator init or administrator-prepared nodes.
	// Both explicit modes keep the BE startup checks enabled.
	// When omitted, a new non-root component uses prepared nodes, a root component uses the
	// Operator init, and an existing component keeps the Operator init that it has.
	// +kubebuilder:validation:Enum=Operator;NodePrepared
	// +optional
	SystemInitMode *string `json:"systemInitMode,omitempty"`

	// DefaultSystemInitResources sets resources for the Operator's default-init
	// container only when it runs. Omit to keep the existing initialization policy.
	// +optional
	DefaultSystemInitResources *corev1.ResourceRequirements `json:"defaultSystemInitResources,omitempty"`

	// SkipDefaultSystemInit skips the default init and opts out of the BE startup checks.
	// It must be false or omitted when SystemInitMode is set.
	SkipDefaultSystemInit bool `json:"skipDefaultSystemInit,omitempty"`

	// EnableFeAffinity adds a weight-15 preference for hosts that run an FE Pod of any
	// cluster in the namespace.
	//
	// Deprecated: Use affinity. The next release removes this field.
	EnableFeAffinity bool `json:"enableFeAffinity,omitempty"`

	// AutoResolveLimitCPU indicates whether to automatically set the CPU limit to doris BE config.
	// Default value is 'false'. This means that the Doris BE is unaware of the CPU configuration of resources.
	// Enabling this configuration means injecting an ENV named BE_CPU_LIMIT with the value requests.cpu into the pod. This configuration will also appear in the 'be.conf' file inside the BE container.
	// Changing this configuration will cause a BE rolling restart.
	AutoResolveLimitCPU bool `json:"autoResolveLimitCPU,omitempty"`
}

// FeAddress specify the fe address, please set it when you deploy fe outside k8s or deploy components use crd except fe, if not set .
type FeAddress struct {
	//the service name that proxy fe on k8s. the service must in same namespace with fe.
	ServiceName string `json:"ServiceName,omitempty"`

	//the fe addresses if not deploy by crd, user can use k8s deploy fe observer.
	Endpoints Endpoints `json:"endpoints,omitempty"`
}

// Endpoints describe the address outside k8s.
type Endpoints struct {
	//the ip or domain array.
	Address []string `json:"address,omitempty"`

	// the fe port that for query. the field `query_port` defines in fe config.
	Port int `json:"port,omitempty"`
}

// CnSpec describes a template for creating copies of a cn software service. cn, the service for external table.
type CnSpec struct {
	Elasticity *scaling.Policy `json:"elasticity,omitempty"`

	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	//the foundation spec for creating cn software services.
	BaseSpec `json:",inline"`

	// EnableWorkloadGroup enables Workload Group CPU control on CN, as it does on BE.
	// Default value is 'false'. A root CN runs its container in privileged mode. A non-root
	// CN keeps its unprivileged container, and the Operator adds the privileged
	// doris-cgroup-helper sidecar. The helper requires Kubernetes 1.29 or later, and Linux
	// cgroup v2, the CPU controller and a containerd systemd scope on the node.
	EnableWorkloadGroup bool `json:"enableWorkloadGroup,omitempty"`

	// SystemInitMode chooses a privileged Operator init or administrator-prepared nodes.
	// Both explicit modes keep the BE startup checks enabled.
	// When omitted, a new non-root component uses prepared nodes, a root component uses the
	// Operator init, and an existing component keeps the Operator init that it has.
	// +kubebuilder:validation:Enum=Operator;NodePrepared
	// +optional
	SystemInitMode *string `json:"systemInitMode,omitempty"`

	// DefaultSystemInitResources sets resources for the Operator's default-init
	// container only when it runs. Omit to keep the existing initialization policy.
	// +optional
	DefaultSystemInitResources *corev1.ResourceRequirements `json:"defaultSystemInitResources,omitempty"`

	// SkipDefaultSystemInit skips the default init and opts out of the BE startup checks.
	// It must be false or omitted when SystemInitMode is set.
	SkipDefaultSystemInit bool `json:"skipDefaultSystemInit,omitempty"`

	//AutoScalingPolicy auto scaling strategy
	AutoScalingPolicy *AutoScalingPolicy `json:"autoScalingPolicy,omitempty"`

	// AutoResolveLimitCPU indicates whether to automatically set the CPU limit to doris BE config.
	// Default value is 'false'. This means that the Doris BE is unaware of the CPU configuration of resources.
	// Enabling this configuration means injecting an ENV named BE_CPU_LIMIT with the value requests.cpu into the pod. This configuration will also appear in the 'be.conf' file inside the BE container.
	// Changing this configuration will cause a BE rolling restart.
	AutoResolveLimitCPU bool `json:"autoResolveLimitCPU,omitempty"`
}

// BrokerSpec configures Broker Pods.
type BrokerSpec struct {
	BaseSpec `json:",inline"`

	// KickOffAffinityBe adds a weight-20 preference for hosts that run a BE Pod of any
	// cluster in the namespace.
	//
	// Deprecated: Use affinity. The next release removes this field.
	KickOffAffinityBe bool `json:"kickOffAffinityBe,omitempty"`
}

// ReadinessProbePolicy defines the timing policy for readiness probe.
// This allows users to tune readiness probe behavior to avoid unnecessary endpoint removal
// during transient resource pressure (e.g. large queries causing temporary health check timeouts).
type ReadinessProbePolicy struct {
	// Number of seconds after which the readiness probe times out.
	// Defaults to 1 (Kubernetes default).
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// Minimum consecutive failures for the readiness probe to be considered failed.
	// Defaults to 3.
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// How often (in seconds) to perform the readiness probe.
	// Defaults to 5.
	// +optional
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`
}

// BaseSpec describe the foundation spec of pod about doris components.
type BaseSpec struct {
	PodExtensions `json:",inline"`

	// pod start timeout, unit is second
	StartTimeout int32 `json:"startTimeout,omitempty"`

	//Number of seconds after which the probe times out. Defaults to 180 second.
	LiveTimeout int32 `json:"liveTimeout,omitempty"`

	// ReadinessProbePolicy defines the timing policy for readiness probe.
	// +optional
	ReadinessProbePolicy *ReadinessProbePolicy `json:"readinessProbePolicy,omitempty"`

	//annotation for fe pods. user can config monitor annotation for collect to monitor system.
	Annotations map[string]string `json:"annotations,omitempty"`

	//serviceAccount for cn access cloud service.
	ServiceAccount string `json:"serviceAccount,omitempty"`

	//expose doris components for accessing.
	//example: if you want to use `stream load` to load data into doris out k8s, you can use be service and config different service type for loading data.
	Service *ExportService `json:"service,omitempty"`

	// specify register fe addresses
	FeAddress *FeAddress `json:"feAddress,omitempty"`

	//Replicas is the number of desired cn Pod.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:feSpecMinimum=3
	//+optional
	Replicas *int32 `json:"replicas,omitempty"`

	//Image for a doris cn deployment.
	Image string `json:"image"`

	// ImagePullSecrets is an optional list of references to secrets in the same namespace to use for pulling any of the images used by this PodSpec.
	// If specified, these secrets will be passed to individual puller implementations for them to use.
	// More info: https://kubernetes.io/docs/concepts/containers/images#specifying-imagepullsecrets-on-a-pod
	// +optional
	// +patchMergeKey=name
	// +patchStrategy=merge
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty" patchStrategy:"merge" patchMergeKey:"name" protobuf:"bytes,15,rep,name=imagePullSecrets"`

	// ImagePullPolicy is the pull policy for the component's container. Defaults to IfNotPresent.
	// Set it to Always when the image is referenced by a mutable tag, since a node that has already
	// cached that tag will otherwise keep running the image it pulled first.
	// More info: https://kubernetes.io/docs/concepts/containers/images#updating-images
	// +optional
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	//the reference for cn configMap.
	//+optional
	ConfigMapInfo ConfigMapInfo `json:"configMapInfo,omitempty"`

	//defines the specification of resource cpu and mem. ep: {"requests":{"cpu": 4, "memory": "16Gi"},"limits":{"cpu":4,"memory":"16Gi"}}
	corev1.ResourceRequirements `json:",inline"`
	// (Optional) If specified, the pod's nodeSelector，displayName="Map of nodeSelectors to match when scheduling pods on nodes"
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// PriorityClassName references an existing Kubernetes PriorityClass for this component's Pods.
	// If omitted, Kubernetes assigns the default priority.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	//+optional
	//cnEnvVars is a slice of environment variables that are added to the pods, the default is empty.
	EnvVars []corev1.EnvVar `json:"envVars,omitempty"`

	//+optional
	//If specified, the pod's scheduling constraints.
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// EnableDefaultAffinity adds the Operator's weight-20 host anti-affinity
	// preference. Set false to use only the component's own affinity rules.
	// +optional
	// +kubebuilder:default=true
	EnableDefaultAffinity *bool `json:"enableDefaultAffinity,omitempty"`

	// (Optional) Tolerations for scheduling pods onto some dedicated nodes
	//+optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	//+optional
	// podLabels for user selector or classify pods
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// HostAliases is an optional list of hosts and IPs that will be injected into the pod's hosts
	// file if specified. This is only valid for non-hostNetwork pods.
	// +optional
	HostAliases []corev1.HostAlias `json:"hostAliases,omitempty"`

	PersistentVolumes []PersistentVolume `json:"persistentVolumes,omitempty"`

	//SystemInitialization for fe, be and cn setting system parameters.
	SystemInitialization *SystemInitialization `json:"systemInitialization,omitempty"`

	//Security context for pod.
	//+optional
	SecurityContext *corev1.PodSecurityContext `json:"securityContext,omitempty"`

	//Security context for all containers running in the pod (unless they override it).
	//+optional
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	// Multi Secret for pod.
	// +optional
	Secrets []Secret `json:"secrets,omitempty"`
}

type SystemInitialization struct {
	// Image for system initialization. Defaults to the component image. A component created
	// by an earlier Operator release switches to that default with its next image change.
	InitImage string `json:"initImage,omitempty"`

	// Entrypoint array. Not executed within a shell.
	Command []string `json:"command,omitempty"`

	// Arguments to the entrypoint.
	Args []string `json:"args,omitempty"`

	// defines the specification of resource cpu and mem for Custom initContainer.
	// the default behavior of the operator `initContainer` does not require resource constraints.
	// ep: {"requests":{"cpu": 4, "memory": "16Gi"},"limits":{"cpu":4,"memory":"16Gi"}}
	corev1.ResourceRequirements `json:",inline"`
}

// PersistentVolume defines volume information and container mount information.
type PersistentVolume struct {
	// PersistentVolumeClaimSpec is a list of claim spec about storage that pods are required.
	// +kubebuilder:validation:Optional
	corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaimSpec,omitempty"`

	//the mount path for component service.
	MountPath string `json:"mountPath,omitempty"`

	//the volume name associate with
	Name string `json:"name,omitempty"`

	//Annotation for PVC pods. Users can adapt the storage authentication and pv binding of the cloud platform through configuration.
	//It only takes effect in the first configuration and cannot be added or modified later.
	Annotations map[string]string `json:"annotations,omitempty"`

	// PVCProvisioner selects who creates the PVCs: the StatefulSet by default, or
	// the Operator with the value Operator. Deleting the cluster keeps the PVCs in
	// both cases. The Operator deletes the PVCs of an FE that it removed from Doris.
	// Those of other components stay after a scale-in.
	PVCProvisioner PVCProvisioner `json:"provisioner,omitempty"`
}

// PVCProvisioner defines PVC provisioner
type PVCProvisioner string

// Possible values of PVC provisioner
const (
	PVCProvisionerUnspecified PVCProvisioner = ""
	PVCProvisionerStatefulSet PVCProvisioner = "StatefulSet"
	PVCProvisionerOperator    PVCProvisioner = "Operator"
)

// ConfigMapInfo specify configmap to mount for component.
type ConfigMapInfo struct {

	// ConfigMapName mapped the configuration files in the doris 'conf/' directory.
	// such as 'fe.conf', 'be.conf'. If HDFS access is involved, there may also be 'core-site.xml' and other files.
	// doris-operator mounts these configuration files in the '/etc/doris' directory by default.
	// links them to the 'conf/' directory of the doris component through soft links.
	ConfigMapName string `json:"configMapName,omitempty"`

	// Deprecated: This configuration has been abandoned and will be cleared in version 1.7.0.
	// It is currently forced to be 'fe.conf', 'be.conf', 'apache_hdfs_broker.conf'
	// It is no longer effective. the configuration content will not take effect.
	// +optional
	ResolveKey string `json:"resolveKey,omitempty"`

	// ConfigMaps can mount multiple configmaps to the specified path.
	// The mounting path of configmap cannot be repeated.
	// +optional
	ConfigMaps []MountConfigMapInfo `json:"configMaps,omitempty"`
}

type MountConfigMapInfo struct {
	// name of configmap that needs to mount.
	ConfigMapName string `json:"configMapName,omitempty"`

	// Current ConfigMap Mount Path.
	// If MountConfigMapInfo belongs to the same ConfigMapInfo, their MountPath cannot be repeated.
	MountPath string `json:"mountPath,omitempty"`
}

type Secret struct {
	// name of secret that needs to mount.
	SecretName string `json:"secretName,omitempty"`

	// Current Secret Mount Path, default is "/etc/doris"
	// If Secret belongs to the same Secrets, their mountPath can't be repeated.
	// +optional
	MountPath string `json:"mountPath,omitempty"`
}

// ExportService consisting of expose ports for user access to software service.
type ExportService struct {
	//type of service,the possible value for the service type are : ClusterIP, NodePort, LoadBalancer,ExternalName.
	//More info: https://kubernetes.io/docs/concepts/services-networking/service/#publishing-services-service-types
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`

	//ServicePort config service for NodePort access mode.
	ServicePorts []DorisServicePort `json:"servicePorts,omitempty"`

	//Annotations for using function on different cloud platform.
	Annotations map[string]string `json:"annotations,omitempty"`

	// Only applies to Service Type: LoadBalancer.
	// This feature depends on whether the underlying cloud-provider supports specifying
	// the loadBalancerIP when a load balancer is created.
	// This field will be ignored if the cloud-provider does not support the feature.
	// This field was under-specified and its meaning varies across implementations,
	// and it cannot support dual-stack.
	// As of Kubernetes v1.24, users are encouraged to use implementation-specific annotations when available.
	// This field may be removed in a future API version.
	// +optional
	LoadBalancerIP string `json:"loadBalancerIP,omitempty"`
}

// DorisServicePort for ServiceType=NodePort situation.
type DorisServicePort struct {
	// The port on each node on which this service is exposed when type is
	// NodePort or LoadBalancer.  Usually assigned by the system. If a value is
	// specified, in-range, and not in use it will be used, otherwise the
	// operation will fail.  If not specified, a port will be allocated if this
	// Service requires one.  If this field is specified when creating a
	// Service which does not need it, creation will fail. This field will be
	// wiped when updating a Service to no longer need it (e.g. changing type
	// from NodePort to ClusterIP).
	// More info: https://kubernetes.io/docs/concepts/services-networking/service/#type-nodeport
	// need in 30000-32767
	// +optional
	NodePort int32 `json:"nodePort,omitempty"`

	// Number or name of the port to access on the pods targeted by the service.
	// Number must be in the range 1 to 65535. Name must be an IANA_SVC_NAME.
	// If this is a string, it will be looked up as a named port in the
	// target Pod's container ports. If this is not specified, the value
	// of the 'port' field is used (an identity map).
	// This field is ignored for services with clusterIP=None, and should be
	// omitted or set equal to the 'port' field.
	// More info: https://kubernetes.io/docs/concepts/services-networking/service/#defining-a-service
	// +optional
	TargetPort int32 `json:"targetPort,omitempty"`
}

// DorisClusterStatus defines the observed state of DorisCluster
type DorisClusterStatus struct {
	Elasticity *scaling.Status `json:"elasticity,omitempty"`

	//describe fe cluster status, record running, creating and failed pods.
	FEStatus *ComponentStatus `json:"feStatus,omitempty"`

	//describe be cluster status, recode running, creating and failed pods.
	BEStatus *ComponentStatus `json:"beStatus,omitempty"`

	//describe cn cluster status, record running, creating and failed pods.
	CnStatus *CnStatus `json:"cnStatus,omitempty"`

	//describe broker cluster status, record running, creating and failed pods.
	BrokerStatus *ComponentStatus `json:"brokerStatus,omitempty"`

	// Conditions report the state of reconciliation that the component
	// statuses do not show. Reconciled is False, with a reason and a message
	// naming the component, when a configuration, an admission policy or a
	// pending step stops the Operator from applying the desired state.
	// VolumePermissionMigration is True while a PVC permission migration is in
	// progress, and names a Pod that cannot start or cannot use its PVCs.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

type CnStatus struct {
	ComponentStatus `json:",inline"`
	//HorizontalAutoscaler have the autoscaler information.
	HorizontalScaler *HorizontalScaler `json:"horizontalScaler,omitempty"`
}

type HorizontalScaler struct {
	//the deploy horizontal scaler name
	Name string `json:"name,omitempty"`

	//the deploy horizontal version.
	Version AutoScalerVersion `json:"version,omitempty"`
}

type ComponentStatus struct {
	// DorisComponentStatus represents the status of a doris component.
	//the name of fe service exposed for user.
	AccessService string `json:"accessService,omitempty"`

	CoreConfigMapHashValue string `json:"coreConfigMapHashValue,omitempty"`

	//FailedInstances failed pod names.
	FailedMembers []string `json:"failedInstances,omitempty"`

	//CreatingInstances in creating pod names.
	CreatingMembers []string `json:"creatingInstances,omitempty"`

	//RunningInstances in running status pod names.
	RunningMembers []string `json:"runningInstances,omitempty"`

	ComponentCondition ComponentCondition `json:"componentCondition"`
}

type ComponentCondition struct {
	SubResourceName string `json:"subResourceName,omitempty"`
	// Phase of statefulset condition.
	Phase ComponentPhase `json:"phase"`
	// The last time this condition was updated.
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
	// The reason for the condition's last transition.
	Reason string `json:"reason"`
	// A human readable message indicating details about the transition.
	Message string `json:"message"`
}

type ComponentPhase string

const (
	Reconciling      ComponentPhase = "reconciling"
	WaitScheduling   ComponentPhase = "waitScheduling"
	HaveMemberFailed ComponentPhase = "haveMemberFailed"
	Available        ComponentPhase = "available"
	Initializing     ComponentPhase = "initializing"
	Upgrading        ComponentPhase = "upgrading"
	Scaling          ComponentPhase = "scaling"
	Restarting       ComponentPhase = "restarting"
)

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=dcr
// +kubebuilder:printcolumn:name="FeStatus",type=string,JSONPath=`.status.feStatus.componentCondition.phase`
// +kubebuilder:printcolumn:name="BeStatus",type=string,JSONPath=`.status.beStatus.componentCondition.phase`
// +kubebuilder:printcolumn:name="CnStatus",type=string,JSONPath=`.status.cnStatus.componentCondition.phase`
// +kubebuilder:printcolumn:name="BrokerStatus",type=string,JSONPath=`.status.brokerStatus.componentCondition.phase`
// +kubebuilder:storageversion
// DorisCluster is the Schema for the dorisclusters API
type DorisCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DorisClusterSpec   `json:"spec,omitempty"`
	Status DorisClusterStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// DorisClusterList contains a list of DorisCluster
type DorisClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DorisCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DorisCluster{}, &DorisClusterList{})
}

// RuntimeConfigPersistenceSpec controls persistence of FE, BE and MS mutable configuration.
type RuntimeConfigPersistenceSpec struct {
	// Enabled overrides the operator's recorded default. Enabling an existing
	// cluster requires the runtime configuration migration tool. Disabling an
	// already enabled cluster is not supported because it would lose overrides.
	Enabled bool `json:"enabled"`
}
