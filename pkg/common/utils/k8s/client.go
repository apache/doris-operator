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

package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/FoundationDB/fdb-kubernetes-operator/api/v1beta2"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/autoscaling/v1"
	v2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// judge two services equal or not in some fields. develoer can custom the function.
type ServiceEqual func(svc1 *corev1.Service, svc2 *corev1.Service) bool

// judge two statefulset equal or not in some fields. develoer can custom the function.
type StatefulSetEqual func(st1 *appv1.StatefulSet, st2 *appv1.StatefulSet) bool

type PreApplyStatefulset func(nst *appv1.StatefulSet, est *appv1.StatefulSet)

// ApplyService creates svc or makes the existing Service equal to it. An event
// of owner names the manual changes that this reverts.
func ApplyService(ctx context.Context, k8sclient client.Client, recorder record.EventRecorder, owner client.Object, svc *corev1.Service, equal ServiceEqual) error {
	// As stated in the RetryOnConflict's documentation, the returned error shouldn't be wrapped.
	var esvc corev1.Service
	//avoid clusterIps Invalid value failed.
	svc.Spec.ClusterIPs = nil
	if err := followPodPorts(ctx, k8sclient, svc); err != nil {
		return err
	}
	err := k8sclient.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, &esvc)
	if err != nil && apierrors.IsNotFound(err) {
		//avoid client version not match k8s version will result resourceVersion is not "" and response "resourceVersion should not set"  failed.
		svc.ResourceVersion = ""
		// The comparison also records the hash by which a later one tells a manual
		// change from a change of the cluster.
		equal(svc, &esvc)
		if err = CreateClientObject(ctx, k8sclient, svc); err == nil || apierrors.IsAlreadyExists(err) {
			return nil
		}

		return err
	} else if err != nil {
		return err
	}
	if err := ValidateServiceOwnership(svc, &esvc); err != nil {
		return err
	}
	if equal(svc, &esvc) {
		klog.Info("CreateOrUpdateService service Name, Ports, Selector, ServiceType, Labels have not change ", "namespace ", svc.Namespace, " name ", svc.Name)
		return nil
	}

	// Patch a copy of the current object so API allocated fields and external
	// metadata survive, while false/empty managed values are explicitly cleared.
	updated := esvc.DeepCopy()
	spec := resource.NormalizedServiceSpec(svc, &esvc)
	updated.Spec.Ports = spec.Ports
	updated.Spec.Selector = spec.Selector
	updated.Spec.Type = spec.Type
	updated.Spec.SessionAffinity = spec.SessionAffinity
	updated.Spec.PublishNotReadyAddresses = spec.PublishNotReadyAddresses
	updated.Spec.LoadBalancerIP = spec.LoadBalancerIP
	if spec.SessionAffinity == corev1.ServiceAffinityNone {
		updated.Spec.SessionAffinityConfig = nil
	}
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	for key, value := range svc.Labels {
		updated.Labels[key] = value
	}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	for key, value := range svc.Annotations {
		updated.Annotations[key] = value
	}
	// In the same write as the type: Kubernetes accepts some annotations for load balancers only.
	for _, key := range resource.RetiredServiceAnnotations(svc, &esvc) {
		delete(updated.Annotations, key)
	}
	if len(svc.OwnerReferences) != 0 {
		updated.OwnerReferences = svc.OwnerReferences
	}
	if err := k8sclient.Patch(ctx, updated, client.MergeFromWithOptions(&esvc, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if edited := resource.EditedServiceSettings(svc, &esvc); len(edited) != 0 {
		recorder.Eventf(owner, corev1.EventTypeWarning, "ServiceReverted", "Reverted manual changes of Service %s: %s. Change the cluster definition or create a Service of your own instead.", svc.Name, strings.Join(edited, ", "))
	}
	return nil
}

// followPodPorts sends the connections of svc to the port that each Pod has. A changed
// port reaches the Pods one after another, and until then the new number does not fit
// all of them. Kubernetes looks up a target that is a name in each Pod, but it leaves out
// a Pod that does not declare the name. So the targets are numbers as long as no Pod
// declares another one.
func followPodPorts(ctx context.Context, k8sclient client.Client, svc *corev1.Service) error {
	if svc.Spec.ClusterIP == corev1.ClusterIPNone || len(svc.Spec.Selector) == 0 {
		return nil
	}
	var pods corev1.PodList
	if err := k8sclient.List(ctx, &pods, client.InNamespace(svc.Namespace), client.MatchingLabels(svc.Spec.Selector)); err != nil {
		return err
	}
	var st appv1.StatefulSet
	for i := range pods.Items {
		owner := metav1.GetControllerOf(&pods.Items[i])
		if owner == nil {
			continue
		}
		if owner.UID != st.UID {
			st = appv1.StatefulSet{}
			err := k8sclient.Get(ctx, types.NamespacedName{Namespace: svc.Namespace, Name: owner.Name}, &st)
			if apierrors.IsNotFound(err) || err == nil && owner.UID != st.UID {
				continue
			} else if err != nil {
				return err
			}
		}
		declared := resource.DeclaredPorts(&st, &pods.Items[i])
		for j := range svc.Spec.Ports {
			port := &svc.Spec.Ports[j]
			if number, ok := declared[port.Name]; ok && number != port.Port {
				port.TargetPort = intstr.FromString(port.Name)
			}
		}
	}
	return nil
}

func ListServicesInNamespace(ctx context.Context, k8sclient client.Client, namespace string, selector map[string]string) ([]corev1.Service, error) {
	var svcList corev1.ServiceList
	if err := k8sclient.List(ctx, &svcList, client.InNamespace(namespace), client.MatchingLabels(selector)); err != nil {
		return nil, err
	}

	return svcList.Items, nil
}

func ListStatefulsetInNamespace(ctx context.Context, k8sclient client.Client, namespace string, selector map[string]string) ([]appv1.StatefulSet, error) {
	var stsList appv1.StatefulSetList
	if err := k8sclient.List(ctx, &stsList, client.InNamespace(namespace), client.MatchingLabels(selector)); err != nil {
		return nil, err
	}
	return stsList.Items, nil
}

// ApplyStatefulSet when the object is not exist, create object. if exist and statefulset have been updated, patch the statefulset.
func ApplyStatefulSet(ctx context.Context, k8sclient client.Client, st *appv1.StatefulSet, equal StatefulSetEqual, pasfs ...PreApplyStatefulset) error {
	return ApplyStatefulSetWithReader(ctx, k8sclient, nil, st, equal, pasfs...)
}

// statefulSetConflictAttempts bounds how often one apply patches a
// StatefulSet whose version changed after it was read.
const statefulSetConflictAttempts = 3

// ApplyStatefulSetWithReader applies like ApplyStatefulSet. The patch carries
// the resourceVersion that was read, and k8sclient usually reads from the
// informer cache, which can lag behind the API server: right after the
// previous reconcile wrote the StatefulSet, or after the StatefulSet
// controller updated its status. The patch then fails with a conflict
// although nothing is wrong. With a reader that bypasses the cache, the
// StatefulSet is read again from the API server and applied once more, so
// such a conflict does not fail the reconcile.
func ApplyStatefulSetWithReader(ctx context.Context, k8sclient client.Client, reader client.Reader, st *appv1.StatefulSet, equal StatefulSetEqual, pasfs ...PreApplyStatefulset) error {
	var source client.Reader = k8sclient
	for attempt := 1; ; attempt++ {
		err := applyStatefulSet(ctx, k8sclient, source, st, equal, pasfs...)
		if reader == nil || !apierrors.IsConflict(err) || attempt == statefulSetConflictAttempts {
			return err
		}
		klog.Infof("StatefulSet %s/%s changed after it was read; applying again on the current version", st.Namespace, st.Name)
		source = reader
	}
}

func applyStatefulSet(ctx context.Context, k8sclient client.Client, reader client.Reader, st *appv1.StatefulSet, equal StatefulSetEqual, pasfs ...PreApplyStatefulset) error {
	var est appv1.StatefulSet
	create := false
	err := reader.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &est)
	if err != nil && apierrors.IsNotFound(err) {
		create = true
	} else if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	if !create {
		if err := ValidateResourceOwnership(st, &est); err != nil {
			return err
		}
	}

	// Render the final desired template before comparing, including the BE init image.
	for _, pasf := range pasfs {
		pasf(st, nil)
	}
	ev := equal(st, &est)

	if create {
		return CreateStatefulSet(ctx, k8sclient, st)
	}

	if ev {
		return AdoptStatefulSetMetadata(ctx, k8sclient, st, &est)
	}

	updated := est.DeepCopy()
	// Keep API validation of immutable fields instead of silently accepting unsupported changes.
	updated.Spec.ServiceName = st.Spec.ServiceName
	updated.Spec.Selector = st.Spec.Selector
	updated.Spec.VolumeClaimTemplates = st.Spec.VolumeClaimTemplates
	updated.Spec.Replicas = st.Spec.Replicas
	keepTemplate := resource.KeepsPodTemplate(st, &est)
	if !keepTemplate {
		updated.Spec.Template = *st.Spec.Template.DeepCopy()
		// Preserve metadata supplied by other controllers and rollout tools.
		templateMeta := est.Spec.Template.ObjectMeta.DeepCopy()
		if templateMeta.Labels == nil {
			templateMeta.Labels = map[string]string{}
		}
		for _, key := range resource.RemovedPodLabels(st, &est) {
			delete(templateMeta.Labels, key)
		}
		for key, value := range st.Spec.Template.Labels {
			templateMeta.Labels[key] = value
		}
		if templateMeta.Annotations == nil {
			templateMeta.Annotations = map[string]string{}
		}
		for _, key := range resource.RemovedPodAnnotations(st, &est) {
			delete(templateMeta.Annotations, key)
		}
		for key, value := range st.Spec.Template.Annotations {
			templateMeta.Annotations[key] = value
		}
		updated.Spec.Template.ObjectMeta = *templateMeta
	}
	if st.Spec.UpdateStrategy.Type != "" && !(keepTemplate && resource.RolloutPaused(&est)) {
		updated.Spec.UpdateStrategy = st.Spec.UpdateStrategy
	}
	if st.Spec.RevisionHistoryLimit != nil {
		updated.Spec.RevisionHistoryLimit = st.Spec.RevisionHistoryLimit
	}
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	for key, value := range st.Labels {
		updated.Labels[key] = value
	}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	delete(updated.Annotations, resource.ManagedPodLabelKeys)
	delete(updated.Annotations, resource.ManagedPodAnnotationKeys)
	delete(updated.Annotations, resource.AffinityPolicyAnnotation)
	delete(updated.Annotations, resource.DefaultVolumesAnnotation)
	delete(updated.Annotations, resource.RuntimeConfigAnnotation)
	for key, value := range st.Annotations {
		updated.Annotations[key] = value
	}
	resource.RecordTemplate(st, &est, updated)
	return k8sclient.Patch(ctx, updated, client.MergeFromWithOptions(&est, client.MergeFromWithOptimisticLock{}))
}

// CreateStatefulSet creates st with a record of its Pod template.
func CreateStatefulSet(ctx context.Context, c client.Client, st *appv1.StatefulSet) error {
	resource.RecordTemplate(st, st, st)
	return CreateClientObject(ctx, c, st)
}

// AdoptStatefulSetMetadata records ownership without rewriting an unchanged
// Pod template, including when user preferences equal the previous defaults.
func AdoptStatefulSetMetadata(ctx context.Context, c client.Client, desired, live *appv1.StatefulSet) error {
	updated := live.DeepCopy()
	for _, key := range []string{resource.ManagedPodLabelKeys, resource.ManagedPodAnnotationKeys, resource.AffinityPolicyAnnotation, resource.DefaultVolumesAnnotation, resource.RuntimeConfigAnnotation} {
		if value := desired.Annotations[key]; value == "" {
			delete(updated.Annotations, key)
		} else {
			metav1.SetMetaDataAnnotation(&updated.ObjectMeta, key, value)
		}
	}
	resource.RecordTemplate(desired, live, updated)
	if maps.Equal(updated.Annotations, live.Annotations) {
		return nil
	}
	return c.Patch(ctx, updated, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}))
}

func ApplyDorisCluster(ctx context.Context, k8sclient client.Client, dcr *dorisv1.DorisCluster) error {
	return PatchClientObject(ctx, k8sclient, dcr)
}

func GetStatefulSet(ctx context.Context, k8sclient client.Client, namespace, name string) (*appv1.StatefulSet, error) {
	var est appv1.StatefulSet
	err := k8sclient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &est)
	return &est, err
}

func CreateClientObject(ctx context.Context, k8sclient client.Client, object client.Object) error {
	klog.Info("Creating resource service ", "namespace ", object.GetNamespace(), " name ", object.GetName(), " kind ", object.GetObjectKind().GroupVersionKind().Kind)
	if err := k8sclient.Create(ctx, object); err != nil {
		return err
	}
	return nil
}

func CreateOrUpdateClientObject(ctx context.Context, k8sclient client.Client, object client.Object) error {
	existing := object.DeepCopyObject().(client.Object)
	if err := k8sclient.Get(ctx, client.ObjectKeyFromObject(object), existing); apierrors.IsNotFound(err) {
		return k8sclient.Create(ctx, object)
	} else if err != nil {
		return err
	}
	if err := ValidateResourceOwnership(object, existing); err != nil {
		return err
	}
	object.SetResourceVersion(existing.GetResourceVersion())
	return k8sclient.Update(ctx, object)
}

// PatchClientObject patch object when the object exist. if not return error.
func PatchClientObject(ctx context.Context, k8sclient client.Client, object client.Object) error {
	klog.Infof("patch resource namespace=%s,name=%s,kind=%s.", object.GetNamespace(), object.GetName(), object.GetObjectKind())
	if err := k8sclient.Patch(ctx, object, client.Merge); err != nil {
		return err
	}

	return nil
}

// PatchOrCreate patch object if not exist create object.
func PatchOrCreate(ctx context.Context, k8sclient client.Client, object client.Object) error {
	klog.V(4).Infof("patch or create resource namespace=%s,name=%s,kind=%s.", object.GetNamespace(), object.GetName(), object.GetObjectKind())
	if err := k8sclient.Patch(ctx, object, client.Merge); apierrors.IsNotFound(err) {
		return k8sclient.Create(ctx, object)
	} else if err != nil {
		return err
	}

	return nil
}

func DeleteClientObject(ctx context.Context, k8sclient client.Client, object client.Object) error {
	if err := k8sclient.Delete(ctx, object); err != nil {
		return err
	}
	return nil
}

// DeleteStatefulset delete statefulset.
func DeleteStatefulset(ctx context.Context, k8sclient client.Client, namespace, name string) error {
	var st appv1.StatefulSet
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &st); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	return k8sclient.Delete(ctx, &st)
}

// DeleteService delete service.
func DeleteService(ctx context.Context, k8sclient client.Client, namespace, name string) error {
	var svc corev1.Service
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &svc); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	return k8sclient.Delete(ctx, &svc)
}

// DeleteAutoscaler as version type delete response autoscaler.
func DeleteAutoscaler(ctx context.Context, k8sclient client.Client, namespace, name string, autoscalerVersion dorisv1.AutoScalerVersion) error {
	var autoscaler client.Object
	switch autoscalerVersion {
	case dorisv1.AutoScalerV1:
		autoscaler = &v1.HorizontalPodAutoscaler{}
	case dorisv1.AutoSclaerV2:
		autoscaler = &v2.HorizontalPodAutoscaler{}

	default:
		return errors.New(fmt.Sprintf("the autoscaler type %s is not supported.", autoscalerVersion))
	}

	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, autoscaler); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	return k8sclient.Delete(ctx, autoscaler)
}

func PodIsReady(status *corev1.PodStatus) bool {
	if status.ContainerStatuses == nil {
		return false
	}

	for _, cs := range status.ContainerStatuses {
		if !cs.Ready {
			return false
		}
	}

	return true
}

// get the secret by namespace and name.
func GetSecret(ctx context.Context, k8sclient client.Client, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &secret); err != nil {
		return nil, err
	}
	return &secret, nil
}

// GetManagementSecret returns a nil Secret only when authSecret is unset.
// An explicit reference must resolve before any management SQL is attempted.
func GetManagementSecret(ctx context.Context, c client.Client, namespace, name string) (*corev1.Secret, error) {
	if name == "" {
		return nil, nil
	}
	secret, err := GetSecret(ctx, c, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("read management Secret %s/%s: %w", namespace, name, err)
	}
	if _, ok := secret.Data[corev1.BasicAuthPasswordKey]; !ok {
		return nil, fmt.Errorf("management Secret %s/%s is missing the password key", namespace, name)
	}
	return secret, nil
}

func CreateSecret(ctx context.Context, k8sclient client.Client, secret *corev1.Secret) error {
	return k8sclient.Create(ctx, secret)
}

func UpdateSecret(ctx context.Context, k8sclient client.Client, secret *corev1.Secret) error {
	if err := k8sclient.Update(ctx, secret); err != nil {
		return err
	}
	return nil
}

// GetConfigMap get the configmap name=name, namespace=namespace.
func GetConfigMap(ctx context.Context, k8scient client.Client, namespace, name string) (*corev1.ConfigMap, error) {
	var configMap corev1.ConfigMap
	if err := k8scient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &configMap); err != nil {
		return nil, err
	}

	return &configMap, nil
}

// GetConfigMaps get the configmap by the array of MountConfigMapInfo and namespace.
func GetConfigMaps(ctx context.Context, k8scient client.Client, namespace string, cms []dorisv1.MountConfigMapInfo) ([]*corev1.ConfigMap, error) {
	var configMaps []*corev1.ConfigMap
	errMessage := ""
	for _, cm := range cms {
		var configMap corev1.ConfigMap
		if getErr := k8scient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cm.ConfigMapName}, &configMap); getErr != nil {
			errMessage = errMessage + fmt.Sprintf("(name: %s, namespace: %s, err: %s), ", cm.ConfigMapName, namespace, getErr.Error())
		}
		configMaps = append(configMaps, &configMap)
	}
	if errMessage != "" {
		return configMaps, errors.New("Failed to get configmap: " + errMessage)
	}
	return configMaps, nil
}

// get the Service by namespace and name.
func GetService(ctx context.Context, k8sclient client.Client, namespace, name string) (*corev1.Service, error) {
	var svc corev1.Service
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &svc); err != nil {
		return nil, err
	}
	return &svc, nil
}

func GetPods(ctx context.Context, k8sclient client.Client, namespace string, labels map[string]string) (corev1.PodList, error) {
	pods := corev1.PodList{}

	err := k8sclient.List(
		ctx,
		&pods,
		client.InNamespace(namespace),
		client.MatchingLabels(labels),
	)
	if err != nil {
		return pods, err
	}

	return pods, nil
}

// GetConfig get conf from configmap by componentType , if not use configmap get an empty map.
func GetConfig(ctx context.Context, k8sclient client.Client, spec *dorisv1.BaseSpec, namespace string, componentType dorisv1.ComponentType) (map[string]interface{}, error) {
	config, _, err := GetConfigWithSource(ctx, k8sclient, spec, namespace, componentType)
	return config, err
}

// GetConfigWithSource keeps the exact ConfigMap used to validate the mount
// layout. A second read during publish could pick up an unvalidated edit.
func GetConfigWithSource(ctx context.Context, k8sclient client.Client, spec *dorisv1.BaseSpec, namespace string, componentType dorisv1.ComponentType) (map[string]interface{}, *corev1.ConfigMap, error) {
	cms := resource.GetMountConfigMapInfo(spec.ConfigMapInfo)
	if len(cms) == 0 {
		return make(map[string]interface{}), nil, nil
	}
	configMaps, err := GetConfigMaps(ctx, k8sclient, namespace, cms)
	if err != nil {
		return nil, nil, err
	}
	return resource.ResolveMountedConfigMaps(spec, configMaps, componentType)
}

// ApplyFoundationDBCluster apply FoundationDBCluster to apiserver.
func ApplyFoundationDBCluster(ctx context.Context, k8sclient client.Client, fdb *v1beta2.FoundationDBCluster) error {
	var efdb v1beta2.FoundationDBCluster
	if err := k8sclient.Get(ctx, types.NamespacedName{
		Name:      fdb.Name,
		Namespace: fdb.Namespace,
	}, &efdb); apierrors.IsNotFound(err) {
		return k8sclient.Create(ctx, fdb)
	}

	fdb.ResourceVersion = efdb.ResourceVersion
	return k8sclient.Patch(ctx, fdb, client.Merge)
}

func DeleteFoundationDBCluster(ctx context.Context, k8sclient client.Client, namespace, name string) error {
	fdb, err := GetFoundationDBCluster(ctx, k8sclient, namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return k8sclient.Delete(ctx, fdb)
}

func GetFoundationDBCluster(ctx context.Context, k8sclient client.Client, namespace, name string) (*v1beta2.FoundationDBCluster, error) {
	var fdb v1beta2.FoundationDBCluster
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &fdb); err != nil {
		return nil, err
	}
	return &fdb, nil
}

func GetPVC(ctx context.Context, k8sclient client.Client, name, namespace string) (*corev1.PersistentVolumeClaim, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := k8sclient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &pvc); err != nil {
		return nil, err
	}
	return &pvc, nil
}
