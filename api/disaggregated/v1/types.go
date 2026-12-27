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
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DorisDisaggregatedClusterSpec struct {
	// RuntimeConfigPersistence preserves mutable configuration on an existing PVC.
	// When omitted, new clusters enable it where safe storage exists; existing
	// clusters keep their previous behavior until explicitly migrated.
	RuntimeConfigPersistence *RuntimeConfigPersistenceSpec `json:"runtimeConfigPersistence,omitempty"`

	//VaultConfigmap specify the configmap that have configuration of file object information. example S3.
	//configmap have to config, please reference the doc.
	//InstanceConfigMap string `json:"instanceConfigMap,omitempty"`

	//MetaService describe the metaservice that cluster want to storage metadata.
	MetaService MetaService `json:"metaService,omitempty"`

	//FeSpec describe the fe specification of doris disaggregated cluster.
	FeSpec FeSpec `json:"feSpec,omitempty"`

	//ComputeGroups describe a list of ComputeGroup, ComputeGroup is a group of compute node to do same thing.
	ComputeGroups []ComputeGroup `json:"computeGroups,omitempty"`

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

	//administrator for register or drop component from fe cluster. adminUser for all component register and operator drop component.
	//+Deprecated, from 1.4.1 please use secret config username and password.
	AdminUser *AdminUser `json:"adminUser,omitempty"`

	// decommission be or not. default value is false.
	// if true, will decommission be node when scale down compute group.
	// if false, will drop be node when scale down compute group.
	EnableDecommission bool `json:"enableDecommission,omitempty"`

	// KerberosInfo contains a series of access key files, Provides access to kerberos.
	KerberosInfo *KerberosInfo `json:"kerberosInfo,omitempty"`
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

type MetaService struct {
	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *dorisv1.VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	CommonSpec `json:",inline"`
	//specify the address of fdb that used by doris Compute-storage decoupled cluster.
	FDB FDB `json:"fdb,omitempty"`
}

type FDB struct {
	//if fdb directly deployed in machine, please add fdb access address which generated in 'etc/foundationdb/fdb.cluster' default.
	Address string `json:"address,omitempty"`
	//if fdb deployed in kubernetes by fdb-kubernetes-operator, please specify the namespace and configmap's name generated by `fdb-kubernetes-operator` in deployed fdbcluster namespace.
	ConfigMapNamespaceName NamespaceName `json:"configMapNamespaceName,omitempty"`
}

type NamespaceName struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

type FeSpec struct {
	// HeapMemory sets the initial and maximum FE heap for JDK 8 and 17.
	// Use a positive whole number of MiB below limits.memory, e.g. 4Gi.
	// Omit to follow the FE heap policy. Conflicts with explicit JVM options.
	// +optional
	HeapMemory *resource.Quantity `json:"heapMemory,omitempty"`

	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *dorisv1.VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	//the number of fe in election. electionNumber <= replicas, left as observers. default value=1
	ElectionNumber *int32 `json:"electionNumber,omitempty"`

	CommonSpec `json:",inline"`
}

// ComputeGroup describe the specification that a group of compute node.
type ComputeGroup struct {
	Elasticity *scaling.Policy `json:"elasticity,omitempty"`

	// VolumePermissionMigration controls the handling of previous PVC permissions.
	// +optional
	VolumePermissionMigration *dorisv1.VolumePermissionMigration `json:"volumePermissionMigration,omitempty"`

	//the unique identifier of compute group, first register in fe will use UniqueId as compute group name.
	UniqueId string `json:"uniqueId"`

	// EnableWorkloadGroup enables Workload Group CPU control for this compute group.
	// Default value is 'false'. A root compute container runs in privileged mode. A non-root
	// compute container stays unprivileged, and the Operator adds the privileged
	// doris-cgroup-helper sidecar. The helper requires Kubernetes 1.29 or later, and Linux
	// cgroup v2, the CPU controller and a containerd systemd scope on the node.
	// Please confirm whether the host machine and k8s cluster allow the privileged container.
	// Doris workloadgroup reference document: https://doris.apache.org/docs/admin-manual/resource-admin/workload-group
	EnableWorkloadGroup bool `json:"enableWorkloadGroup,omitempty"`

	CommonSpec `json:",inline"`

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

	// AutoResolveLimitCPU indicates whether to automatically set the CPU limit to doris BE config.
	// Default value is 'false'. This means that the Doris BE is unaware of the CPU configuration of resources.
	// Enabling this configuration means injecting an ENV named BE_CPU_LIMIT with the value requests.cpu into the pod. This configuration will also appear in the 'be.conf' file inside the BE container.
	// Changing this configuration will cause a BE rolling restart.
	AutoResolveLimitCPU bool `json:"autoResolveLimitCPU,omitempty"`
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

type CommonSpec struct {
	dorisv1.PodExtensions `json:",inline"`

	//Replicas represent the number of desired Pod.
	// fe default is 2. fe is master-slave architecture only one is master.
	Replicas *int32 `json:"replicas,omitempty"`

	//Image is the Disaggregated docker image to deploy. please reference the selectdb repository to find.
	Image string `json:"image,omitempty"`
	// ImagePullSecrets is an optional list of references to secrets in the same namespace to use for pulling any of the images used by this PodSpec.
	// If specified, these secrets will be passed to individual puller implementations for them to use.
	// More info: https://kubernetes.io/docs/concepts/containers/images#specifying-imagepullsecrets-on-a-pod
	// +optional
	// +patchMergeKey=name
	// +patchStrategy=merge
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// pod start timeout, unit is second
	StartTimeout int32 `json:"startTimeout,omitempty"`

	//Number of seconds after which the probe times out. Defaults to 180 second.
	LiveTimeout int32 `json:"liveTimeout,omitempty"`

	// ReadinessProbePolicy defines the timing policy for readiness probe.
	// +optional
	ReadinessProbePolicy *ReadinessProbePolicy `json:"readinessProbePolicy,omitempty"`

	//defines the specification of resource cpu and mem. ep: {"requests":{"cpu": 4, "memory": "8Gi"},"limits":{"cpu":4,"memory":"8Gi"}}
	corev1.ResourceRequirements `json:",inline"`

	//Labels for organize and categorize objects
	Labels map[string]string `json:"labels,omitempty"`

	//Annotations is an unstructured key value map stored with a resource that may be
	// set by external tools to store and retrieve arbitrary metadata.
	Annotations map[string]string `json:"annotations,omitempty"`

	//+optional
	// Affinity is a group of affinity scheduling rules.
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// EnableDefaultAffinity adds the Operator's weight-20 host anti-affinity
	// preference. Set false to use only the component's own affinity rules.
	// +optional
	// +kubebuilder:default=true
	EnableDefaultAffinity *bool `json:"enableDefaultAffinity,omitempty"`

	// VolumeClaimTemplate allows customizing the persistent volume claim for the pod.
	//+deprecated please use persistentVolumes
	PersistentVolume *PersistentVolume `json:"persistentVolume,omitempty"`

	// LogNotStore, when true, skips the claim that the log directory would
	// get from persistentVolume or from a persistentVolumes entry without
	// mountPaths. Logs are then lost when the container restarts. An entry
	// that lists the log directory in mountPaths still applies. A log claim
	// requests the storage in its persistentVolumeClaimSpec; there is no
	// fixed size. Without persistentVolume and persistentVolumes, logs use
	// an emptyDir volume.
	LogNotStore bool `json:"logNotStore,omitempty"`

	//volume template for mountPath
	PersistentVolumes []PersistentVolume `json:"persistentVolumes,omitempty"`
	// (Optional) Tolerations for scheduling pods onto some dedicated nodes
	//+optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// export service for accessing from outside k8s.
	Service *ExportService `json:"service,omitempty"`

	// ConfigMaps describe all configmap that need to be mounted.
	ConfigMaps []ConfigMap `json:"configMaps,omitempty"`

	//secrets describe all secret that need to be mounted.
	//Secrets []Secret `json:"secrets,omitempty"`

	// specify what's node to deploy compute group pod.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// PriorityClassName references an existing Kubernetes PriorityClass for this component's Pods.
	// If omitted, Kubernetes assigns the default priority.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	//serviceAccount for compute node access cloud service.
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// HostAliases is an optional list of hosts and IPs that will be injected into the pod's hosts
	// file if specified. This is only valid for non-hostNetwork pods.
	// +optional
	HostAliases []corev1.HostAlias `json:"hostAliases,omitempty"`

	//Security context for pod.
	//+optional
	SecurityContext *corev1.PodSecurityContext `json:"securityContext,omitempty"`

	//Security context for all containers running in the pod (unless they override it).
	//+optional
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"` //+optional

	//EnvVars is a slice of environment variables that are added to the pods, the default is empty.
	EnvVars []corev1.EnvVar `json:"envVars,omitempty"`

	//SystemInitialization for fe, be setting system parameters.
	SystemInitialization *SystemInitialization `json:"systemInitialization,omitempty"`

	// Multi Secret for pod.
	// +optional
	Secrets []Secret `json:"secrets,omitempty"`
}

type SystemInitialization struct {
	// Image for system initialization. Defaults to the component image. A component created
	// by an earlier Operator release switches to that default with its next image change.
	// "selectdb/alpine:latest" means the default too, because earlier releases wrote it here.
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

	// specify mountPaths, if not config, operator will refer from be.conf `cache_file_path`.
	// when mountPaths=[]{"/opt/path1", "/opt/path2"}, will create two pvc mount the two paths. also, operator will mount the cache_file_path config in be.conf .
	// if mountPaths have duplicated path in cache_file_path, operator will only create one pvc.
	MountPaths []string `json:"mountPaths,omitempty"`

	// LogNotStore has the same effect as logNotStore in the component spec.
	// Set it there instead.
	//+deprecated
	LogNotStore bool `json:"logNotStore,omitempty"`

	//Annotation for PVC pods. Users can adapt the storage authentication and pv binding of the cloud platform through configuration.
	//It only takes effect in the first configuration and cannot be added or modified later.
	Annotations map[string]string `json:"annotations,omitempty"`

	// PVCProvisioner selects who creates the PVCs: the StatefulSet by default, or
	// the Operator with the value operator. Deleting the cluster keeps the PVCs in
	// both cases. The Operator deletes the PVCs of an FE that it removed from Doris,
	// and those that it created for a compute group after a scale-in of the group or
	// its removal. PVCs that the StatefulSet of a compute group created stay.
	PVCProvisioner PVCProvisioner `json:"provisioner,omitempty"`
}

type PVCProvisioner string

// Possible values of PVC provisioner
const (
	PVCProvisionerOperator PVCProvisioner = "operator"
)

type Secret struct {
	//specify the secret need to be mounted in deployed namespace.
	SecretName string `json:"secretName,omitempty"`
	//display the path of secret be mounted in pod.
	MountPath string `json:"mountPath,omitempty"`
}

type ConfigMap struct {
	//Name specify the configmap need to be mounted in pod in deployed namespace.
	Name string `json:"name,omitempty"`

	//display the path of configMap be mounted in pod. the component start conf please mount to /etc/doris, ep: fe-configmap contains 'fe.conf', mountPath must be '/etc/doris'.
	// key in configMap's data is file name.
	MountPath string `json:"mountPath,omitempty"`
}

type ExportService struct {
	//type of service,the possible value for the service type are : ClusterIP, NodePort, LoadBalancer,ExternalName.
	//More info: https://kubernetes.io/docs/concepts/services-networking/service/#publishing-services-service-types
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`

	//Annotations for using function on different cloud platform.
	Annotations map[string]string `json:"annotations,omitempty"`

	//PortMaps specify node port for target port in pod, when the service type=NodePort.
	PortMaps []PortMap `json:"portMaps,omitempty"`
}

// PortMap for ServiceType=NodePort situation.
type PortMap struct {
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

type DorisDisaggregatedClusterStatus struct {
	Elasticity *scaling.Status `json:"elasticity,omitempty"`

	//describe the metaservice status now.
	MetaServiceStatus MetaServiceStatus `json:"metaServiceStatus,omitempty"`

	//FEStatus describe the fe status.
	FEStatus FEStatus `json:"feStatus,omitempty"`

	ClusterHealth ClusterHealth `json:"clusterHealth,omitempty"`

	//ComputeGroupStatuses reflect a list of computeGroup status.
	ComputeGroupStatuses []ComputeGroupStatus `json:"computeGroupStatuses,omitempty"`

	//is the most recent generation observed for DorisDisaggregatedCluster
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions report the state of reconciliation that the component
	// statuses do not show. Reconciled is False, with a reason and a message
	// naming the component, when a configuration, an admission policy or a
	// pending step stops the Operator from applying the desired state.
	// RolloutComplete is True once all required components have reached their
	// desired revisions and finished any graceful replacement.
	// VolumePermissionMigration is True while a PVC permission migration is in
	// progress, and names a Pod that cannot start or cannot use its PVCs.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

type MetaServiceStatus struct {
	//Phase represent the stage of reconciling.
	Phase Phase `json:"phase,omitempty"`

	//AvailableStatus represents the metaservice available or not.
	AvailableStatus AvailableStatus `json:"availableStatus,omitempty"`

	// the meta service address for store meta of disaggregated cluster.
	MetaServiceEndpoint string `json:"metaServiceEndpoint,omitempty"`

	//the token for access ms service.
	MsToken string `json:"msToken,omitempty"`
}

type Health string

var (
	Green  Health = "green"
	Yellow Health = "yellow"
	Red    Health = "red"
)

type ClusterHealth struct {
	//represents the cluster overall status.
	Health Health `json:"health,omitempty"`
	//represents the fe available or not.
	FeAvailable bool `json:"feAvailable,omitempty"`
	//the number of compute group.
	CGCount int32 `json:"cgCount,omitempty"`
	//the available numbers of compute group.
	CGAvailableCount int32 `json:"cgAvailableCount,omitempty"`
	//the full available numbers of compute group, represents all pod in compute group are ready.
	CGFullAvailableCount int32 `json:"cgFullAvailableCount,omitempty"`
}

type Phase string

const (
	Ready Phase = "Ready"
	//Creating represents service in creating stage.
	Reconciling Phase = "Reconciling"

	//Scaling represents service in Scaling.
	Scaling         Phase = "Scaling"
	Decommissioning Phase = "Decommissioning"
	ScaleDownFailed Phase = "ScaleDownFailed"
	ResumeFailed    Phase = "ResumeFailed"
	SuspendFailed   Phase = "SuspendFailed"
	Suspended       Phase = "Suspended"

	// Graceful two-phase restart/shutdown phases
	GracefulRolling  Phase = "GracefulRolling"
	GracefulScaling  Phase = "GracefulScaling"
	GracefulDeleting Phase = "GracefulDeleting"
)

// GracefulActionType describes the type of graceful action being performed.
type GracefulActionType string

const (
	GracefulActionRollingUpdate GracefulActionType = "RollingUpdate"
	GracefulActionScaleDown     GracefulActionType = "ScaleDown"
	GracefulActionDelete        GracefulActionType = "Delete"
)

// GracefulActionPhase describes the current phase of a graceful action on a single pod.
type GracefulActionPhase string

const (
	GracefulPhaseTriggerDrain GracefulActionPhase = "TriggerDrain"
	GracefulPhaseWaitDrain    GracefulActionPhase = "WaitDrain"
	GracefulPhaseDeletePod    GracefulActionPhase = "DeletePod"
	GracefulPhaseWaitPodReady GracefulActionPhase = "WaitPodReady"
	GracefulPhaseWaitBEAlive  GracefulActionPhase = "WaitBEAlive"
	GracefulPhaseDone         GracefulActionPhase = "Done"
	GracefulPhaseFailed       GracefulActionPhase = "Failed"
)

// GracefulAction tracks the state of an in-progress graceful two-phase restart/shutdown operation.
type GracefulAction struct {
	// Type is the kind of graceful action: RollingUpdate, ScaleDown, or Delete.
	Type GracefulActionType `json:"type,omitempty"`

	// Phase is the current step in the graceful action state machine.
	Phase GracefulActionPhase `json:"phase,omitempty"`

	// CurrentPod is the name of the pod currently being processed.
	CurrentPod string `json:"currentPod,omitempty"`

	// CurrentOrdinal is the ordinal index of the pod currently being processed.
	CurrentOrdinal int32 `json:"currentOrdinal,omitempty"`

	// TargetRevision is the StatefulSet updateRevision being rolled out to (for RollingUpdate).
	TargetRevision string `json:"targetRevision,omitempty"`

	// DesiredReplicas is the target replica count (for ScaleDown).
	DesiredReplicas *int32 `json:"desiredReplicas,omitempty"`

	// StartedAt is when the current pod's graceful action began.
	StartedAt metav1.Time `json:"startedAt,omitempty"`

	// DeadlineAt is when the current pod's drain timeout expires.
	DeadlineAt metav1.Time `json:"deadlineAt,omitempty"`

	// LastMessage is a human-readable message about the current action state.
	LastMessage string `json:"lastMessage,omitempty"`

	// DrainTriggered indicates whether the drain exec has been triggered for the current pod.
	DrainTriggered bool `json:"drainTriggered,omitempty"`

	// InitialRestartCount records the BE container's restart count before drain, to detect kubelet restarts.
	InitialRestartCount int32 `json:"initialRestartCount,omitempty"`

	// SentinelWritten indicates whether the operator has written the terminating sentinel
	// into the current pod before triggering graceful drain.
	SentinelWritten bool `json:"sentinelWritten,omitempty"`

	// RestartAnomalyDetected indicates that kubelet restarted the main container
	// after the graceful drain was triggered.
	RestartAnomalyDetected bool `json:"restartAnomalyDetected,omitempty"`

	// InitialPodUID is the UID of the pod generation being drained.
	InitialPodUID string `json:"initialPodUID,omitempty"`

	// InitialContainerID is the main container ID of the pod generation being drained.
	InitialContainerID string `json:"initialContainerID,omitempty"`

	// InitialBackendStartTime is the FE-observed LastStartTime for the backend generation
	// being drained. It is used to reject stale alive=true views during replacement.
	InitialBackendStartTime string `json:"initialBackendStartTime,omitempty"`

	// InitialBackendEpoch is reserved for FE-observed backend process epoch when available.
	InitialBackendEpoch string `json:"initialBackendEpoch,omitempty"`

	// ReplacementPodUID tracks the replacement pod generation once it is observed ready.
	ReplacementPodUID string `json:"replacementPodUID,omitempty"`

	// ReplacementContainerID tracks the replacement pod's main container ID.
	ReplacementContainerID string `json:"replacementContainerID,omitempty"`

	// ReplacementBackendStartTime records the FE-observed LastStartTime accepted for the replacement generation.
	ReplacementBackendStartTime string `json:"replacementBackendStartTime,omitempty"`

	// ReplacementBackendEpoch records the FE-observed backend process epoch accepted for the replacement generation.
	ReplacementBackendEpoch string `json:"replacementBackendEpoch,omitempty"`

	// StableBackendObservations counts consecutive WaitBEAlive polls that observed the same accepted replacement generation.
	StableBackendObservations int32 `json:"stableBackendObservations,omitempty"`
}

type AvailableStatus string

const (
	//Available represents the service is available.
	Available AvailableStatus = "Available"

	//UnAvailable represents the service not available for using.
	UnAvailable AvailableStatus = "UnAvailable"
)

// AvailableStatus  StatefulsetName  ServiceName

type ComputeGroupStatus struct {
	//Phase represent the stage of reconciling.
	Phase Phase `json:"phase,omitempty"`
	// the statefulset of control this compute group pods.
	StatefulsetName string `json:"statefulsetName,omitempty"`
	// the service that can access the compute group pods.
	ServiceName string `json:"serviceName,omitempty"`

	//the unique id of compute group in kubernetes, this field is part of compute group statefulset.
	UniqueId string `json:"uniqueId,omitempty"`

	//the compute group id in doris meta, this response to the backend's tag "compute_group_id";
	ComputeGroupId string `json:"computeGroupId,omitempty"`

	//AvailableStatus represents the compute group available or not.
	AvailableStatus AvailableStatus `json:"availableStatus,omitempty"`

	//suspend replicas display the replicas of compute group before resume.
	SuspendReplicas int32 `json:"suspendReplicas,omitempty"`

	// replicas is the number of Pods created by the StatefulSet controller.
	Replicas int32 `json:"replicas,omitempty"`

	// UpdatedReplicas counts non-terminating Pods on the desired image and revision.
	// +optional
	UpdatedReplicas int32 `json:"updatedReplicas,omitempty"`

	// AvailableReplicas counts running, ready Pods, including older revisions.
	// +optional
	AvailableReplicas int32 `json:"availableReplicas,omitempty"`

	// GracefulAction tracks the state of an in-progress graceful two-phase restart/shutdown action.
	// +optional
	GracefulAction *GracefulAction `json:"gracefulAction,omitempty"`
}

type FEStatus struct {
	//Phase represent the stage of reconciling.
	Phase Phase `json:"phase,omitempty"`
	//AvailableStatus represents the fe available or not.
	AvailableStatus AvailableStatus `json:"availableStatus,omitempty"`
	//ClusterId display  the clusterId of fe in fe.conf,
	//It is the hash value of the concatenated string of namespace and ddcName
	ClusterId string `json:"clusterId,omitempty"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ddc
// +kubebuilder:printcolumn:name="ClusterHealth",type=string,JSONPath=`.status.clusterHealth.health`
// +kubebuilder:printcolumn:name="MSPhase",type=string,JSONPath=`.status.metaServiceStatus.phase`
// +kubebuilder:printcolumn:name="FEPhase",type=string,JSONPath=`.status.feStatus.phase`
// +kubebuilder:printcolumn:name="CGCount",type=integer,JSONPath=`.status.clusterHealth.cgCount`
// +kubebuilder:printcolumn:name="CGAvailableCount",type=integer,JSONPath=`.status.clusterHealth.cgAvailableCount`
// +kubebuilder:printcolumn:name="CGFullAvailableCount",type=integer,JSONPath=`.status.clusterHealth.cgFullAvailableCount`
// +kubebuilder:storageversion
// DorisDisaggregatedCluster defined as CRD format, have type, metadata, spec, status, fields.
type DorisDisaggregatedCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DorisDisaggregatedClusterSpec   `json:"spec,omitempty"`
	Status            DorisDisaggregatedClusterStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// DorisDisaggregatedClusterList contains a list of DorisDisaggregatedCluster
type DorisDisaggregatedClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DorisDisaggregatedCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DorisDisaggregatedCluster{}, &DorisDisaggregatedClusterList{})
}

// RuntimeConfigPersistenceSpec controls persistence of FE, BE and MS mutable configuration.
type RuntimeConfigPersistenceSpec struct {
	// Enabled overrides the operator's recorded default. Enabling an existing
	// cluster requires the runtime configuration migration tool. Disabling an
	// already enabled cluster is not supported because it would lose overrides.
	Enabled bool `json:"enabled"`
}
