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

// +kubebuilder:object:generate=true
// +groupName=autoscaling.doris.apache.org
package v1alpha1

import (
	v2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion       = schema.GroupVersion{Group: "autoscaling.doris.apache.org", Version: "v1alpha1"}
	SchemeGroupVersion = GroupVersion
	SchemeBuilder      = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme        = SchemeBuilder.AddToScheme
)

func Resource(resource string) schema.GroupResource {
	return GroupVersion.WithResource(resource).GroupResource()
}
func init() { SchemeBuilder.Register(&DorisScaleTarget{}, &DorisScaleTargetList{}) }

// +genclient
// +genclient:method=GetScale,verb=get,subresource=scale,result=k8s.io/api/autoscaling/v1.Scale
// +genclient:method=UpdateScale,verb=update,subresource=scale,input=k8s.io/api/autoscaling/v1.Scale,result=k8s.io/api/autoscaling/v1.Scale
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:printcolumn:name="Recommended",type=integer,JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Observed",type=integer,JSONPath=".status.replicas"
// DorisScaleTarget receives HPA recommendations. It cannot select a workload.
type DorisScaleTarget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TargetSpec   `json:"spec"`
	Status            TargetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DorisScaleTargetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DorisScaleTarget `json:"items"`
}

type TargetSpec struct {
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas"`
}
type TargetStatus struct {
	Replicas int32  `json:"replicas"`
	Selector string `json:"selector"`
}

const (
	Observe = "Observe"
	Auto    = "Auto"
	Paused  = "Paused"
)

// Policy belongs only to a classic CN pool or a disaggregated compute group.
// +kubebuilder:validation:XValidation:rule="self.minReplicas <= self.maxReplicas",message="minReplicas must not exceed maxReplicas"
type Policy struct {
	// +kubebuilder:validation:Enum=Observe;Auto;Paused
	// +kubebuilder:default=Observe
	Mode string `json:"mode,omitempty"`
	// +kubebuilder:validation:Minimum=1
	MinReplicas int32 `json:"minReplicas"`
	// +kubebuilder:validation:Minimum=1
	MaxReplicas int32 `json:"maxReplicas"`
	// +kubebuilder:validation:MinItems=1
	Metrics  []v2.MetricSpec                     `json:"metrics"`
	Behavior *v2.HorizontalPodAutoscalerBehavior `json:"behavior,omitempty"`
	ScaleIn  ScaleIn                             `json:"scaleIn,omitempty"`
	Cooldown *metav1.Duration                    `json:"cooldown,omitempty"`
	Warmup   *Warmup                             `json:"warmup,omitempty"`
}
type ScaleIn struct {
	Enabled bool `json:"enabled,omitempty"`
}
type Warmup struct {
	// +kubebuilder:validation:Enum=Disabled;FollowDoris;Explicit
	Mode              string `json:"mode,omitempty"`
	VerifyPerformance bool   `json:"verifyPerformance,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	Tables []Table `json:"tables,omitempty"`
}
type Table struct {
	Database  string `json:"database"`
	Table     string `json:"table"`
	Partition string `json:"partition,omitempty"`
}

type Status struct {
	Pools []PoolStatus `json:"pools,omitempty"`
}
type PoolStatus struct {
	Key                 string       `json:"key"`
	Mode                string       `json:"mode,omitempty"`
	ObservedGeneration  int64        `json:"observedGeneration,omitempty"`
	TargetName          string       `json:"targetName,omitempty"`
	HPAName             string       `json:"hpaName,omitempty"`
	WorkloadUID         types.UID    `json:"workloadUID,omitempty"`
	ComputeGroupID      string       `json:"computeGroupId,omitempty"`
	InstanceID          string       `json:"instanceId,omitempty"`
	PolicyHash          string       `json:"policyHash,omitempty"`
	DeclaredReplicas    int32        `json:"declaredReplicas,omitempty"`
	CommittedReplicas   int32        `json:"committedReplicas,omitempty"`
	ObservedReplicas    int32        `json:"observedReplicas"`
	ReadyReplicas       int32        `json:"readyReplicas"`
	ServingReplicas     int32        `json:"servingReplicas"`
	RecommendedReplicas int32        `json:"recommendedReplicas,omitempty"`
	Phase               string       `json:"phase"`
	Reason              string       `json:"reason,omitempty"`
	Message             string       `json:"message,omitempty"`
	LastSample          *metav1.Time `json:"lastSample,omitempty"`
	SampleAfter         *metav1.Time `json:"sampleAfter,omitempty"`
	NextActionAt        *metav1.Time `json:"nextActionAt,omitempty"`
	WaitingSince        *metav1.Time `json:"waitingSince,omitempty"`
	ReleaseReady        bool         `json:"releaseReady,omitempty"`
	BalanceType         string       `json:"balanceType,omitempty"`
	Action              *Action      `json:"action,omitempty"`
}

// Action is the durable, single-step intent. The DDC decommission journal
// remains on the StatefulSet until its replica patch commits.
type Action struct {
	ID            string          `json:"id"`
	From          int32           `json:"from"`
	To            int32           `json:"to"`
	Ordinal       int32           `json:"ordinal"`
	Stage         string          `json:"stage"`
	StartedAt     metav1.Time     `json:"startedAt"`
	LastProgress  metav1.Time     `json:"lastProgress"`
	Cooldown      metav1.Duration `json:"cooldown"`
	PodUID        types.UID       `json:"podUID,omitempty"`
	ContainerID   string          `json:"containerId,omitempty"`
	BackendID     string          `json:"backendId,omitempty"`
	Endpoint      string          `json:"endpoint,omitempty"`
	CloudUniqueID string          `json:"cloudUniqueId,omitempty"`
	RetainedHash  string          `json:"retainedHash,omitempty"`
	Heartbeat     string          `json:"heartbeat,omitempty"`
	IdleSince     *metav1.Time    `json:"idleSince,omitempty"`
	AbsentSince   *metav1.Time    `json:"absentSince,omitempty"`
	Warmup        *Warmup         `json:"warmup,omitempty"`
	TableIndex    int32           `json:"tableIndex,omitempty"`
	JobID         string          `json:"jobId,omitempty"`
	BalanceHash   string          `json:"balanceHash,omitempty"`
	StableSince   *metav1.Time    `json:"stableSince,omitempty"`
	// TrafficAt records when work reappeared on the retiring backend after
	// it had been idle. The drain then needs a longer quiet window.
	TrafficAt *metav1.Time `json:"trafficAt,omitempty"`
	// LoadRequests is the Stream Load request total of the retiring backend
	// at the last idle check. A change shows a load that started and ended
	// between two checks.
	LoadRequests *int64 `json:"loadRequests,omitempty"`
}
