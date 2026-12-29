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

package computegroups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/set"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ sc.DisaggregatedSubController = &DisaggregatedComputeGroupsController{}

var (
	disaggregatedComputeGroupsController = "disaggregatedComputeGroupsController"
)

type DisaggregatedComputeGroupsController struct {
	sc.DisaggregatedSubDefaultController
	// dropped remembers backends dropped by SQL during the last minute, so a
	// reconcile does not send DROPP again while FE still lists them. A pointer,
	// because live() copies the controller.
	dropped *sync.Map
	// nextLook has the time, by the UID of a StatefulSet, before which the Operator
	// does not look for backends that Doris has retired. A pointer like dropped.
	nextLook *sync.Map
}

// The tests of removed compute groups have no Doris and replace these.
var connectDoris, connectDorisMaster = mysql.NewDorisSqlDB, mysql.NewDorisMasterSqlDB

// queryTimeout bounds each connection, read and write of a query to FE.
const queryTimeout = 10 * time.Second

func New(mgr ctrl.Manager) *DisaggregatedComputeGroupsController {
	return &DisaggregatedComputeGroupsController{
		dropped: &sync.Map{}, nextLook: &sync.Map{},
		DisaggregatedSubDefaultController: sc.DisaggregatedSubDefaultController{
			K8sclient:      mgr.GetClient(),
			APIReader:      mgr.GetAPIReader(),
			K8srecorder:    k8s.NewDedupRecorder(mgr.GetEventRecorderFor(disaggregatedComputeGroupsController)),
			ControllerName: disaggregatedComputeGroupsController,
			RestConfig:     mgr.GetConfig(),
		},
	}
}

func (dcgs *DisaggregatedComputeGroupsController) Sync(ctx context.Context, obj client.Object, volumes *sc.ExpansionReport) error {
	ddc := obj.(*dv1.DorisDisaggregatedCluster)
	if err := dcgs.releaseServiceNames(ctx, ddc); err != nil {
		return err
	}
	if len(ddc.Spec.ComputeGroups) == 0 {
		klog.Errorf("disaggregatedComputeGroupsController sync disaggregatedDorisCluster namespace=%s,name=%s have not compute group spec.", ddc.Namespace, ddc.Name)
		dcgs.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.ComputeGroupsEmpty), "compute group empty, the cluster will not work normal.")
		return nil
	}

	// Inspect the entire spec before the first group can migrate a Service.
	// The webhook is optional, and old clusters can already contain conflicts.
	conflicts := ddc.ServiceNameConflicts(nil)
	if !dcgs.feAvailable(ddc) {
		if len(conflicts) != 0 {
			return condition.Block(condition.ReasonInvalidConfiguration, conflicts.First())
		}
		return sc.WaitForFrontend(ctx, dcgs.K8sclient, client.ObjectKey{Namespace: ddc.Namespace, Name: ddc.GetFEStatefulsetName()},
			fmt.Errorf("waiting for a ready FE endpoint before checking compute groups"))
	}

	// validating compute group information.
	if event, res := dcgs.validateComputeGroup(ddc.Spec.ComputeGroups); !res {
		klog.Errorf("disaggregatedComputeGroupsController namespace=%s name=%s validateComputeGroup have not match specifications %s.", ddc.Namespace, ddc.Name, sc.EventString(event))
		dcgs.K8srecorder.Eventf(ddc, string(event.Type), string(event.Reason), event.Message)
		return errors.New("validating compute group failed")
	}

	var errs []error
	cgs := ddc.Spec.ComputeGroups
	for i := range cgs {
		group := &cgs[i]
		if err := errors.Join(conflicts[ddc.GetCGServiceName(group)], conflicts[ddc.GetCGExternalServiceName(group)]); err != nil {
			if id, _ := dcgs.liveUniqueId(ctx, ddc, group); id != "" {
				err = fmt.Errorf("%w. The running StatefulSet %s belongs to compute group %q", err, ddc.GetCGStatefulsetName(group), id)
			}
			errs = append(errs, &sc.ComponentError{Label: fmt.Sprintf("spec.computeGroups[%s]", group.UniqueId),
				Err: condition.Block(condition.ReasonInvalidConfiguration, err)})
			continue
		}
		if event, err := dcgs.computeGroupSync(ctx, ddc, group, volumes); err != nil {
			if event != nil {
				dcgs.K8srecorder.Event(ddc, string(event.Type), string(event.Reason), event.Message)
			}
			// The cluster reconciler reports each compute group, and logs a
			// waiting or blocked group only when its state changes.
			errs = append(errs, &sc.ComponentError{Label: fmt.Sprintf("spec.computeGroups[%s]", cgs[i].UniqueId), Err: err})
			if _, held := condition.From(err); !held {
				klog.Errorf("disaggregatedComputeGroupsController computeGroups sync failed, compute group Uniqueid %s  sync failed, err=%s", cgs[i].UniqueId, err.Error())
			}
		}
	}

	return errors.Join(errs...)
}

// validate compute group config information.
func (dcgs *DisaggregatedComputeGroupsController) validateComputeGroup(cgs []dv1.ComputeGroup) (*sc.Event, bool) {
	dupl := dcgs.validateDuplicated(cgs)
	if dupl != "" {
		klog.Errorf("disaggregatedComputeGroupsController validateComputeGroup validate Duplicated have duplicate unique identifier %s.", dupl)
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGUniqueIdentifierDuplicate, Message: "unique identifier " + dupl + " duplicate in compute groups."}, false
	}

	if reg, res := dcgs.validateRegex(cgs); !res {
		klog.Errorf("disaggregatedComputeGroupsController validateComputeGroup validateRegex %s have not match regular expression", reg)
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGUniqueIdentifierNotMatchRegex, Message: reg}, false
	}

	return nil, true
}

func (dcgs *DisaggregatedComputeGroupsController) feAvailable(ddc *dv1.DorisDisaggregatedCluster) bool {
	//if fe deploy in k8s, should wait fe available
	//1. wait for fe ok.
	endpoints := corev1.Endpoints{}
	if err := dcgs.K8sclient.Get(context.Background(), types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetFEServiceName()}, &endpoints); err != nil {
		klog.Infof("disaggregatedComputeGroupsController Sync wait fe service name %s available occur failed %s\n", ddc.GetFEServiceName(), err.Error())
		return false
	}

	for _, sub := range endpoints.Subsets {
		if len(sub.Addresses) > 0 {
			return true
		}
	}
	return false
}

func (dcgs *DisaggregatedComputeGroupsController) computeGroupSync(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup, volumes *sc.ExpansionReport) (*sc.Event, error) {
	if cg.Replicas == nil {
		cg.Replicas = resource.GetInt32Pointer(1)
	}
	cvs, err := dcgs.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.BE_RESOLVEKEY, cg.CommonSpec.ConfigMaps)
	if err != nil {
		return nil, err
	}
	if id, err := dcgs.liveUniqueId(ctx, ddc, cg); err != nil {
		return nil, err
	} else if id != "" && id != cg.UniqueId {
		// The labels of the running pods are immutable, so a Service for the other
		// spelling would find none of them.
		return nil, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("uniqueId %q is another spelling of %q, which the running StatefulSet %s belongs to. "+
			"Both are the same compute group in Doris. Set uniqueId to %q", cg.UniqueId, id, ddc.GetCGStatefulsetName(cg), id))
	}
	st, err := dcgs.RenderStatefulSet(ctx, ddc, cg, cvs)
	if err != nil {
		return nil, err
	}
	sc.CheckSystemInitialization(dcgs.K8srecorder, ddc, st, true)
	if err := runtimeuser.AdmitHelper(ctx, dcgs.K8sclient, dcgs.K8srecorder, ddc, st); err != nil {
		return nil, err
	}
	internalSvc := dcgs.newInternalService(ddc, cg, cvs)
	externalSvc := dcgs.newExternalService(ddc, cg, cvs)
	dcgs.initialCGStatus(ddc, cg)

	dcgs.CheckSecretMountPath(ddc, cg.Secrets)
	dcgs.CheckSecretExist(ctx, ddc, cg.Secrets)

	if err := dcgs.reconcileServices(ctx, ddc, internalSvc, externalSvc); err != nil {
		return &sc.Event{Type: sc.EventWarning, Reason: sc.ServiceApplyedFailed, Message: err.Error()}, err
	}

	if err := volumes.Collect(dcgs.PrepareClaims(ctx, ddc, st)); err != nil {
		return nil, err
	}
	return dcgs.reconcileStatefulset(ctx, st, ddc, cg)
}

// liveUniqueId returns the unique id that the StatefulSet of a compute group was
// created with, or "" if there is none.
func (dcgs *DisaggregatedComputeGroupsController) liveUniqueId(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) (string, error) {
	var sts appv1.StatefulSet
	err := dcgs.K8sclient.Get(ctx, types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetCGStatefulsetName(cg)}, &sts)
	if err != nil || sts.Spec.Selector == nil || !ownerReference2ddc(&sts, ddc) {
		return "", client.IgnoreNotFound(err)
	}
	return sts.Spec.Selector.MatchLabels[dv1.DorisDisaggregatedComputeGroupUniqueId], nil
}

// A pre-split compute group has a single non-headless Service. Its ClusterIP
// is immutable. Only replace a positively identified legacy Service.
func (dcgs *DisaggregatedComputeGroupsController) reconcileServices(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, internal, external *corev1.Service) error {
	var old corev1.Service
	err := dcgs.K8sclient.Get(ctx, client.ObjectKeyFromObject(internal), &old)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if apierrors.IsNotFound(err) || old.Spec.ClusterIP == corev1.ClusterIPNone {
		if _, err := dcgs.DefaultReconcileService(ctx, ddc, internal); err != nil {
			return err
		}
		_, err = dcgs.DefaultReconcileService(ctx, ddc, external)
		return err
	}

	if err := k8s.ValidateServiceOwnership(internal, &old); err != nil {
		return err
	}
	// The check above allows another spelling of the id.
	selector := maps.Clone(internal.Spec.Selector)
	selector[dv1.DorisDisaggregatedComputeGroupUniqueId] = old.Spec.Selector[dv1.DorisDisaggregatedComputeGroupUniqueId]
	if getUniqueIdFromClientObject(&old) == "" || old.Labels[dv1.ServiceRoleForCluster] != "" || !equality.Semantic.DeepEqual(old.Spec.Selector, selector) {
		return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("cannot identify Service %s/%s as the legacy Service for compute group %q, refusing to delete it", old.Namespace, old.Name, getUniqueIdFromClientObject(internal)))
	}

	// Preserve the old entry point if the access name is occupied. A fixed
	// NodePort must be released before it can be assigned to the new Service.
	transfer := sharesNodePort(&old, external)
	if !transfer {
		if _, err := dcgs.DefaultReconcileService(ctx, ddc, external); err != nil {
			return err
		}
	}
	reader := dcgs.APIReader
	if reader == nil {
		reader = dcgs.K8sclient
	}
	var access corev1.Service
	if err := reader.Get(ctx, client.ObjectKeyFromObject(external), &access); err == nil {
		if err := k8s.ValidateServiceOwnership(external, &access); err != nil {
			return err
		}
		if !access.DeletionTimestamp.IsZero() || access.Spec.ClusterIP == corev1.ClusterIPNone {
			return fmt.Errorf("access Service %s/%s is terminating or headless", access.Namespace, access.Name)
		}
	} else if !transfer || !apierrors.IsNotFound(err) {
		return err
	}

	// Never delete a replacement or a Service that changed after validation.
	if err := dcgs.K8sclient.Delete(ctx, &old, client.Preconditions{UID: &old.UID, ResourceVersion: &old.ResourceVersion}); err != nil {
		return err
	}
	if err := k8s.CreateClientObject(ctx, dcgs.K8sclient, internal); err != nil {
		return err
	}
	if transfer {
		_, err = dcgs.DefaultReconcileService(ctx, ddc, external)
	}
	return err
}

func sharesNodePort(old, external *corev1.Service) bool {
	for _, p := range external.Spec.Ports {
		if p.NodePort == 0 {
			continue
		}
		for _, q := range old.Spec.Ports {
			if q.NodePort == p.NodePort {
				return true
			}
		}
	}
	return false
}

// reconcileStatefulset return bool means reconcile print error message.
func (dcgs *DisaggregatedComputeGroupsController) reconcileStatefulset(ctx context.Context, st *appv1.StatefulSet, cluster *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) (*sc.Event, error) {
	var est appv1.StatefulSet
	reader := client.Reader(dcgs.K8sclient)
	pool := scaling.Find(cluster.Status.Elasticity, "cg/"+cg.UniqueId)
	if pool != nil && pool.CommittedReplicas > 0 {
		reader = dcgs.PVCReader()
	}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: st.Name}, &est); apierrors.IsNotFound(err) {
		if pool != nil && pool.Action != nil {
			return nil, errors.New("cannot recreate compute group with an active scaling action")
		}
		//if err = k8s.CreateClientObject(ctx, dcgs.K8sclient, st); err != nil {
		//	klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset create statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		//	return &sc.Event{Type: sc.EventWarning, Reason: sc.CGCreateResourceFailed, Message: err.Error()}, err
		//}

		if held := dcgs.waitForRemoval(ctx, cluster, st.Name, 0, *st.Spec.Replicas); held != nil {
			return nil, held
		}
		resource.AdoptAffinityPolicy(st)
		// Apply also records the hash used for later comparisons.
		if err = k8s.ApplyStatefulSetWithReader(ctx, dcgs.K8sclient, dcgs.APIReader, st, func(new, est *appv1.StatefulSet) bool {
			dcgs.RestrictConditionsEqual(new, est)
			//creating use the function to assign equal annotation.
			return resource.StatefulsetDeepEqualWithKey(new, est, dv1.DisaggregatedSpecHashValueAnnotation, false)
		}); err != nil {
			klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset create statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
			return &sc.Event{Type: sc.EventWarning, Reason: sc.CGCreateResourceFailed, Message: err.Error()}, err
		}

		return nil, nil
	} else if err != nil {
		klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset get statefulset failed, namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return nil, err
	}

	if err := k8s.ValidateResourceOwner(cluster, &est); err != nil {
		return nil, err
	}
	if handled, err := scaling.ReconcileCount(ctx, dcgs.K8sclient, dcgs.PVCReader(), cluster, st, &est, "cg/"+cg.UniqueId, cluster.Status.Elasticity); handled {
		return nil, err
	}
	if err := sc.PreserveLegacyPodSelector(st, &est); err != nil {
		return nil, err
	}

	resource.PreserveLegacySpread(st, &est, dv1.DorisDisaggregatedComputeGroupUniqueId)

	if !volumeClaimTemplatesEqual(st.Spec.VolumeClaimTemplates, est.Spec.VolumeClaimTemplates) {
		msg := fmt.Sprintf("compute group %s storage template is immutable after creation; only capacity increases handled by the PVC reconciler are supported; other persistent volume changes require recreating the compute group. Restore the previous storage settings to continue", cg.UniqueId)
		klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset immutable storage template changed, namespace=%s name=%s, err=%s", st.Namespace, st.Name, msg)
		// The Operator's own text names the problem; it holds this group
		// until the spec changes instead of failing the reconcile.
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGStorageTemplateImmutable, Message: msg}, condition.Block(condition.ReasonInvalidConfiguration, errors.New(msg))
	}

	// held says why the replica count stays. The other changes are applied.
	var held error
	handOver := handsOver(cluster, cg)
	if handOver && hasGracefulAction(&est) {
		// Finish an existing graceful action before starting SQL decommission.
		held = dcgs.holdForGracefulAction(ctx, st, &est)
	} else if pending, err := dcgs.reconcileDecommissionScaleDown(ctx, st, &est, cluster, cg); sc.IsScaleInHeld(err) {
		held = err
	} else if condition.Transient(err) {
		return nil, err // It is only tried again.
	} else if err != nil {
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGSqlExecFailed, Message: err.Error()}, err
	} else if pending {
		return nil, nil
	} else if held, err = dcgs.holdReplicas(ctx, st, &est, cluster, cg); err != nil {
		return nil, err
	}

	// Direct-drop scale-down is owned by the graceful state machine when the image
	// supports it. SQL decommission is handled above before applying resources.
	gracefulInProgress := false
	if !handOver {
		gracefulInProgress = dcgs.reconcileGracefulStatefulSet(ctx, st, &est, cluster, cg)
	}

	if !gracefulInProgress {
		if err := dcgs.preApplyStatefulSet(ctx, st, &est, cluster, cg); err != nil {
			klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset preApplyStatefulSet namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
			held = sc.HoldScaleIn(&est, st, "Doris has not removed a backend", err)
		}
	}

	if handOver {
		dcgs.reconcileGracefulStatefulSet(ctx, st, &est, cluster, cg)
	}

	if st.Spec.UpdateStrategy.Type == appv1.OnDeleteStatefulSetStrategyType {
		dcgs.clearStatefulSetRollingUpdate(ctx, st.Namespace, st.Name)
	}
	if err := sc.SaveOnlineConfig(ctx, dcgs.K8sclient, dcgs.APIReader, dcgs.RestConfig, st); err != nil {
		return nil, err
	}
	if err := k8s.ApplyStatefulSetWithReader(ctx, dcgs.K8sclient, dcgs.APIReader, st, func(new, est *appv1.StatefulSet) bool {
		dcgs.RestrictConditionsEqual(new, est)
		//store annotations "doris.disaggregated.cluster/generation={generation}" on statefulset
		//store annotations "doris.disaggregated.cluster/update-{uniqueid}=true/false" on DorisDisaggregatedCluster
		businessEqual := dcgs.businessStatefulSetEqual(new, est)
		if !businessEqual {
			if len(new.Annotations) == 0 {
				new.Annotations = map[string]string{}
			}
			st_annos := (resource.Annotations)(new.Annotations)
			st_annos.Add(dv1.UpdateStatefulsetGeneration, strconv.FormatInt(cluster.Generation, 10))
			if len(cluster.Annotations) == 0 {
				cluster.Annotations = map[string]string{}
			}
			ddc_annos := (resource.Annotations)(cluster.Annotations)
			msUniqueIdKey := strings.ToLower(fmt.Sprintf(dv1.UpdateStatefulsetName, cluster.GetCGStatefulsetName(cg)))
			ddc_annos.Add(msUniqueIdKey, "true")
		}
		return businessEqual && gracefulStatefulSetControlEqual(new, est)

	}); err != nil {
		klog.Errorf("disaggregatedComputeGroupsController reconcileStatefulset apply statefulset namespace=%s name=%s failed, err=%s", st.Namespace, st.Name, err.Error())
		return &sc.Event{Type: sc.EventWarning, Reason: sc.CGApplyResourceFailed, Message: err.Error()}, err
	}
	if held == nil {
		held = dcgs.stoppedRollout(ctx, st)
	}
	return nil, held
}

func (dcgs *DisaggregatedComputeGroupsController) reconcileGracefulStatefulSet(
	ctx context.Context,
	st, est *appv1.StatefulSet,
	cluster *dv1.DorisDisaggregatedCluster,
	cg *dv1.ComputeGroup,
) bool {
	if dcgs.RestConfig == nil {
		return false
	}
	var cgStatus *dv1.ComputeGroupStatus
	for i := range cluster.Status.ComputeGroupStatuses {
		if cluster.Status.ComputeGroupStatuses[i].UniqueId == cg.UniqueId {
			cgStatus = &cluster.Status.ComputeGroupStatuses[i]
			break
		}
	}
	if cgStatus == nil {
		return false
	}

	skipApply, err := dcgs.gracefulRolloutReconcile(ctx, dcgs.RestConfig, st, est, cluster, cg, cgStatus)
	if err != nil {
		klog.Errorf("reconcileStatefulset gracefulRolloutReconcile failed: %v", err)
	}
	if skipApply {
		// Do not fall through to the legacy DropBE workflow while the graceful
		// state machine owns this StatefulSet.
		ensureOnDeleteStrategy(st)
	}
	return skipApply
}

// Native growth must go through PrepareClaims, which preserves the live
// template. Retain the check for callers that compare rendered workloads.
func volumeClaimTemplatesEqual(new, old []corev1.PersistentVolumeClaim) bool {
	if !resource.ClaimTemplatesMatchExceptStorage(new, old) {
		return false
	}
	byName := make(map[string]corev1.PersistentVolumeClaim, len(old))
	for _, t := range old {
		byName[t.Name] = t
	}
	for i := range new {
		target := new[i].Spec.Resources.Requests[corev1.ResourceStorage]
		base := byName[new[i].Name].Spec.Resources.Requests[corev1.ResourceStorage]
		if !target.Equal(base) && (base.Sign() <= 0 || target.Cmp(base) < 0 || new[i].Annotations[resource.PVCManagerAnnotationApache] != string(dv1.PVCProvisionerOperator)) {
			return false
		}
	}
	return true
}

// initial compute group status before sync resources. status changing with sync steps, and generate the last status by classify pods.
func (dcgs *DisaggregatedComputeGroupsController) initialCGStatus(ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup) {
	cgss := ddc.Status.ComputeGroupStatuses
	//clusterId := ddc.GetCGId(cg)
	uniqueId := cg.UniqueId
	defaultStatus := dv1.ComputeGroupStatus{
		Phase:           dv1.Reconciling,
		UniqueId:        cg.UniqueId,
		StatefulsetName: ddc.GetCGStatefulsetName(cg),
		ServiceName:     ddc.GetCGServiceName(cg),
		//set for status updated.
		Replicas: *cg.Replicas,
	}

	for i := range cgss {
		if cgss[i].UniqueId == uniqueId {
			cgss[i].Replicas = *cg.Replicas

			return
		}
	}

	// Need to adjust by pointer
	(&ddc.Status).ComputeGroupStatuses = append((&ddc.Status).ComputeGroupStatuses, defaultStatus)
}

func (dcgs *DisaggregatedComputeGroupsController) businessStatefulSetEqual(new, est *appv1.StatefulSet) bool {
	nst := new.DeepCopy()
	eSt := est.DeepCopy()
	normalizeGracefulStatefulSetForCompare(nst)
	normalizeGracefulStatefulSetForCompare(eSt)
	equal := resource.StatefulsetDeepEqualWithKey(nst, eSt, dv1.DisaggregatedSpecHashValueAnnotation, false)
	if hashValue := nst.Annotations[dv1.DisaggregatedSpecHashValueAnnotation]; hashValue != "" {
		if new.Annotations == nil {
			new.Annotations = map[string]string{}
		}
		new.Annotations[dv1.DisaggregatedSpecHashValueAnnotation] = hashValue
	}
	return equal
}

func (dcgs *DisaggregatedComputeGroupsController) clearStatefulSetRollingUpdate(ctx context.Context, namespace, name string) {
	patch := []byte(`{"spec":{"updateStrategy":{"rollingUpdate":null}}}`)
	st := &appv1.StatefulSet{}
	st.Namespace = namespace
	st.Name = name
	if err := dcgs.K8sclient.Patch(ctx, st, client.RawPatch(types.MergePatchType, patch)); err != nil {
		klog.Errorf("clearStatefulSetRollingUpdate: failed to clear rollingUpdate for StatefulSet %s/%s: %v", namespace, name, err)
	}
}

// check compute groups unique identifier duplicated or not. return duplicated key.
func (dcgs *DisaggregatedComputeGroupsController) validateDuplicated(cgs []dv1.ComputeGroup) string {
	dupl := ""
	uniqueIds := set.NewSetString()
	for _, cg := range cgs {
		if uniqueIds.Find(cg.UniqueId) {
			dupl = dupl + cg.UniqueId + ";"
		}
		uniqueIds.Add(cg.UniqueId)
	}

	return dupl
}

// checking the cg name compliant with regular expression or not.
func (dcgs *DisaggregatedComputeGroupsController) validateRegex(cgs []dv1.ComputeGroup) (string, bool) {
	var regStr = ""
	for _, cg := range cgs {
		res, err := regexp.Match(compute_group_name_regex, []byte(cg.UniqueId))
		if !res {
			regStr = regStr + cg.UniqueId + " not match " + compute_group_name_regex
		}
		//for debugging, output the error in log
		if err != nil {
			klog.Errorf("disaggregatedComputeGroupsController validateRegex compute group name %s failed, err=%s", cg.UniqueId, err.Error())
		}
	}
	if regStr != "" {
		return regStr, false
	}

	return "", true
}

// clear not configed cg resources, delete not configed cg status from ddc.status .
func (dcgs *DisaggregatedComputeGroupsController) ClearResources(ctx context.Context, obj client.Object) (bool, error) {
	ddc := obj.(*dv1.DorisDisaggregatedCluster)

	var eCGs []dv1.ComputeGroupStatus
	var delComputeGroupIds []string
	idKnown := map[string]bool{}
	for i, cgs := range ddc.Status.ComputeGroupStatuses {
		idKnown[cgs.UniqueId] = cgs.ComputeGroupId != ""
		for _, cg := range ddc.Spec.ComputeGroups {
			if cgs.UniqueId == cg.UniqueId {
				eCGs = append(eCGs, ddc.Status.ComputeGroupStatuses[i])
				break
			}
		}

		if !specHasGroup(ddc, cgs.UniqueId) {
			delComputeGroupIds = append(delComputeGroupIds, cgs.ComputeGroupId)
		}
	}

	//list the svcs and stss owner reference to dorisDisaggregatedCluster.
	cls := dcgs.GetCG2LayerCommonSchedulerLabels(ddc.Name)
	svcs, err := k8s.ListServicesInNamespace(ctx, dcgs.K8sclient, ddc.Namespace, cls)
	if err != nil {
		klog.Errorf("DisaggregatedComputeGroupsController ListServicesInNamespace failed, dorisdisaggregatedcluster name=%s", ddc.Name)
		return false, err
	}
	stss, err := k8s.ListStatefulsetInNamespace(ctx, dcgs.K8sclient, ddc.Namespace, cls)
	if err != nil {
		klog.Errorf("DisaggregatedComputeGroupsController ListStatefulsetInNamespace failed, dorisdisaggregatedcluster name=%s", ddc.Name)
		return false, err
	}

	if ddc.DeletionTimestamp.IsZero() {
		for _, st := range stss {
			if st.Annotations[scaling.Marker] != "" && ownerReference2ddc(&st, ddc) {
				key := "cg/" + getUniqueIdFromClientObject(&st)
				if s := scaling.Find(ddc.Status.Elasticity, key); s == nil || s.CommittedReplicas == 0 {
					return true, nil
				}
			}
		}
		if ddc.Status.Elasticity != nil {
			for _, s := range ddc.Status.Elasticity.Pools {
				if s.CommittedReplicas == 0 {
					continue
				}
				found := false
				for _, cg := range ddc.Spec.ComputeGroups {
					if "cg/"+cg.UniqueId == s.Key {
						found = true
					}
				}
				if !found {
					return true, nil
				}
			}
		}
	}
	//clear unused service and statefulset.
	delSvcNames := dcgs.findUnusedSvcs(svcs, ddc)
	delStsNames, delUniqueIds := dcgs.findUnusedStssAndUniqueIds(stss, ddc)

	// A cluster that was created again has no status of the groups that the
	// former cluster left behind. Doris knows their ids.
	if ddc.DeletionTimestamp.IsZero() && slices.ContainsFunc(delUniqueIds, func(id string) bool { return !idKnown[id] }) {
		ids, err := dcgs.computeGroupIds(ctx, ddc)
		if err != nil {
			err = fmt.Errorf("read the ids of the removed compute groups from Doris: %w", err)
			dcgs.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.CGSqlExecFailed), err.Error())
			return false, err
		}
		for i, name := range delStsNames {
			if id := ids[name]; id != "" && !idKnown[delUniqueIds[i]] {
				delComputeGroupIds = append(delComputeGroupIds, id)
			}
		}
	}

	if err = dcgs.clearCGInDorisMeta(ctx, delComputeGroupIds, ddc); err != nil {
		return false, err
	}
	if len(delUniqueIds) != 0 && ddc.DeletionTimestamp.IsZero() {
		dcgs.K8srecorder.Eventf(ddc, string(sc.EventWarning), string(sc.ComponentRemoved), "Deleting the StatefulSets and Services of these compute groups, because they are not in the cluster definition: %s", strings.Join(slices.Sorted(slices.Values(delUniqueIds)), ", "))
	}
	if err = dcgs.clearSvcs(ctx, delSvcNames, ddc); err != nil {
		return false, err
	}
	if err = dcgs.clearStatefulsets(ctx, delStsNames, ddc); err != nil {
		return false, err
	}

	//clear unused pvc
	for i := range eCGs {
		err = dcgs.ClearStatefulsetUnusedPVCs(ctx, ddc, eCGs[i])
		if err != nil {
			return false, err
		}
	}

	if len(delUniqueIds) != 0 {
		klog.Infof("DisaggregatedComputeGroupsController removed compute groups %v of %s/%s", delUniqueIds, ddc.Namespace, ddc.Name)
	}
	// The StatefulSet of a removed group is gone after the first pass, so the
	// claims are found by their labels on every pass until they are deleted.
	if err = dcgs.clearRemovedGroupClaims(ctx, ddc); err != nil {
		return false, err
	}

	ddc.Status.ComputeGroupStatuses = eCGs
	return true, nil
}

// specHasGroup reports whether the cluster definition has a compute group, maybe
// with another spelling of its id. That is the same group in Kubernetes and Doris.
func specHasGroup(ddc *dv1.DorisDisaggregatedCluster, id string) bool {
	return slices.ContainsFunc(ddc.Spec.ComputeGroups, func(cg dv1.ComputeGroup) bool { return dv1.SameCGName(cg.UniqueId, id) })
}

// releaseServiceNames deletes the Services of removed compute groups whose names
// another component needs now. The cleanup runs only after all components have
// been applied, and they cannot be applied while the name is taken.
func (dcgs *DisaggregatedComputeGroupsController) releaseServiceNames(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster) error {
	needed := []string{ddc.GetFEServiceName(), ddc.GetFEInternalServiceName(), ddc.GetMSServiceName()}
	for i := range ddc.Spec.ComputeGroups {
		cg := &ddc.Spec.ComputeGroups[i]
		needed = append(needed, ddc.GetCGServiceName(cg), ddc.GetCGExternalServiceName(cg))
	}
	svcs, err := k8s.ListServicesInNamespace(ctx, dcgs.K8sclient, ddc.Namespace, dcgs.GetCG2LayerCommonSchedulerLabels(ddc.Name))
	if err != nil {
		return err
	}
	names := slices.DeleteFunc(dcgs.findUnusedSvcs(svcs, ddc), func(name string) bool { return !slices.Contains(needed, name) })
	return dcgs.clearSvcs(ctx, names, ddc)
}

func (dcgs *DisaggregatedComputeGroupsController) clearStatefulsets(ctx context.Context, stsNames []string, ddc *dv1.DorisDisaggregatedCluster) error {
	for _, name := range stsNames {
		if err := k8s.DeleteStatefulset(ctx, dcgs.K8sclient, ddc.Namespace, name); err != nil {
			klog.Errorf("DisaggregatedComputeGroupsController clear statefulset failed, namespace=%s, name =%s, err=%s", ddc.Namespace, name, err.Error())
			return err
		}
	}
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) clearSvcs(ctx context.Context, svcNames []string, ddc *dv1.DorisDisaggregatedCluster) error {
	for _, name := range svcNames {
		if err := k8s.DeleteService(ctx, dcgs.K8sclient, ddc.Namespace, name); err != nil {
			klog.Errorf("DisaggregatedComputeGroupsController clear service failed, namespace=%s, name =%s, err=%s", ddc.Namespace, name, err.Error())
			return err
		}
	}
	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) clearCGInDorisMeta(ctx context.Context, cgids []string, ddc *dv1.DorisDisaggregatedCluster) error {
	if len(cgids) == 0 {
		return nil
	}

	sqlClient, err := dcgs.getMasterSqlClient(ctx, ddc)
	if err != nil {
		klog.Errorf("DisaggregatedComputeGroupsController clearCGInDorisMeta dropCGBySQLClient getMasterSqlClient failed: %s", err.Error())
		dcgs.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.CGSqlExecFailed), "computeGroupSync dropCGBySQLClient failed: "+err.Error())
		return err
	}
	defer sqlClient.Close()

	for _, cgid := range cgids {
		//clear cg, the keepAmount = 0
		err = dcgs.scaledOutBENodesByDrop(sqlClient, cgid, 0)
		if err != nil {
			klog.Errorf("DisaggregatedComputeGroupsController clearCGInDorisMeta dropCGBySQLClient failed: %s", err.Error())
			dcgs.K8srecorder.Event(ddc, string(sc.EventWarning), string(sc.CGSqlExecFailed), "computeGroupSync dropCGBySQLClient failed: "+err.Error())
			return err
		}
	}

	return nil
}

func (dcgs *DisaggregatedComputeGroupsController) findUnusedSvcs(svcs []corev1.Service, ddc *dv1.DorisDisaggregatedCluster) []string {
	var unusedSvcNames []string
	for i, _ := range svcs {
		own := ownerReference2ddc(&svcs[i], ddc)
		if !own {
			//not owner reference to ddc, should skip the service.
			continue
		}

		if !specHasGroup(ddc, getUniqueIdFromClientObject(&svcs[i])) {
			unusedSvcNames = append(unusedSvcNames, svcs[i].Name)
		}
	}

	return unusedSvcNames
}

func (dcgs *DisaggregatedComputeGroupsController) findUnusedStssAndUniqueIds(stss []appv1.StatefulSet, ddc *dv1.DorisDisaggregatedCluster) ([]string /*sts*/, []string /*uniqueIds*/) {
	var unusedStsNames []string
	var unusedUniqueIds []string
	for i, _ := range stss {
		own := ownerReference2ddc(&stss[i], ddc)
		if !own {
			//not owner reference tto ddc should skip the statefulset.
			continue
		}

		stsUniqueId := getUniqueIdFromClientObject(&stss[i])
		if !specHasGroup(ddc, stsUniqueId) {
			unusedStsNames = append(unusedStsNames, stss[i].Name)
			unusedUniqueIds = append(unusedUniqueIds, stsUniqueId)
		}
	}

	return unusedStsNames, unusedUniqueIds
}

// clearRemovedGroupClaims deletes the Operator-provisioned claims of compute
// groups that are no longer in the spec, as ClearStatefulsetUnusedPVCs does for
// removed Pods of a group. They are deleted after the group's StatefulSet is
// gone and no Pod references them. Native StatefulSet claims keep the
// Kubernetes retention behavior.
func (dcgs *DisaggregatedComputeGroupsController) clearRemovedGroupClaims(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster) error {
	if !ddc.DeletionTimestamp.IsZero() || ddc.UID == "" {
		return nil
	}
	reader := dcgs.PVCReader()
	var latest dv1.DorisDisaggregatedCluster
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ddc), &latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	if latest.UID != ddc.UID || !latest.DeletionTimestamp.IsZero() {
		return nil
	}
	inSpec := map[string]bool{}
	for i := range latest.Spec.ComputeGroups {
		inSpec[latest.Spec.ComputeGroups[i].UniqueId] = true
	}
	var claims corev1.PersistentVolumeClaimList
	if err := reader.List(ctx, &claims, client.InNamespace(latest.Namespace), client.MatchingLabels{
		dv1.DorisDisaggregatedClusterName: latest.Name,
		dv1.DorisDisaggregatedPodType:     "compute",
	}); err != nil {
		return err
	}
	var mergeError error
	for i := range claims.Items {
		pvc := &claims.Items[i]
		uniqueId := pvc.Labels[dv1.DorisDisaggregatedComputeGroupUniqueId]
		if uniqueId == "" || inSpec[uniqueId] ||
			pvc.Annotations[resource.PVCManagerAnnotationApache] != string(dv1.PVCProvisionerOperator) {
			continue
		}
		var sts appv1.StatefulSet
		err := reader.Get(ctx, types.NamespacedName{Namespace: latest.Namespace, Name: latest.GetCGStatefulsetName(&dv1.ComputeGroup{UniqueId: uniqueId})}, &sts)
		if err == nil {
			// The StatefulSet of the removed group is still being deleted.
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		if err := dcgs.DeleteUnusedPVC(ctx, pvc); err != nil {
			sc.RecordPVCDeleteError(dcgs.K8srecorder, ddc, err)
			mergeError = utils.MergeError(mergeError, err)
			continue
		}
		klog.Infof("DisaggregatedComputeGroupsController deleted PVC %s/%s of removed compute group %s", pvc.Namespace, pvc.Name, uniqueId)
	}
	return mergeError
}

// ClearStatefulsetUnusedPVCs
// 1.delete unused pvc skip cluster is Suspend
// 2.delete unused pvc for statefulset
// 3.delete pvc if not used by any statefulset
func (dcgs *DisaggregatedComputeGroupsController) ClearStatefulsetUnusedPVCs(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, cgs dv1.ComputeGroupStatus) error {
	// Destructive cleanup must not use informer snapshots after Sync has just
	// created PVCs and patched the StatefulSet. Protect both desired replicas
	// and replicas still owned by an in-progress graceful scale-down.
	reader := dcgs.PVCReader()
	var latest dv1.DorisDisaggregatedCluster
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ddc), &latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	var cg *dv1.ComputeGroup
	for i := range latest.Spec.ComputeGroups {
		if latest.Spec.ComputeGroups[i].UniqueId == cgs.UniqueId {
			cg = &latest.Spec.ComputeGroups[i]
			break
		}
	}
	if cg == nil {
		return nil
	}
	stsName := latest.GetCGStatefulsetName(cg)
	var sts appv1.StatefulSet
	if err := reader.Get(ctx, types.NamespacedName{Namespace: latest.Namespace, Name: stsName}, &sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !sts.DeletionTimestamp.IsZero() || sts.Spec.Replicas == nil || cg.Replicas == nil {
		return nil
	}
	if latest.UID != "" && !ownerReference2ddc(&sts, &latest) {
		return fmt.Errorf("refusing PVC cleanup for StatefulSet %s/%s with a different owner", sts.Namespace, sts.Name)
	}
	protectedReplicas := max(*cg.Replicas, *sts.Spec.Replicas)
	key := "cg/" + cg.UniqueId
	pool := scaling.Find(latest.Status.Elasticity, key)
	if sts.Annotations[scaling.Marker] != "" || pool != nil && pool.CommittedReplicas != 0 {
		if pool == nil || !scaling.Matches(&sts, &latest, key) || pool.WorkloadUID != sts.UID || pool.CommittedReplicas != *sts.Spec.Replicas || pool.Action != nil || pool.Phase == "Blocked" {
			return nil
		}
		protectedReplicas = pool.CommittedReplicas
	}
	pvcLabels := dcgs.newCGPodsSelector(latest.Name, cgs.UniqueId)
	var currentPVCs corev1.PersistentVolumeClaimList
	if err := reader.List(ctx, &currentPVCs, client.InNamespace(latest.Namespace), client.MatchingLabels(pvcLabels)); err != nil {
		return err
	}
	var mergeError error
	for i := range currentPVCs.Items {
		pvc := &currentPVCs.Items[i]
		// Only clean claims created by this Operator from known templates.
		if pvc.Annotations[resource.PVCManagerAnnotationApache] != string(dv1.PVCProvisionerOperator) {
			continue
		}
		ordinal := int64(-1)
		for _, template := range sts.Spec.VolumeClaimTemplates {
			prefix := template.Name + "-" + sts.Name + "-"
			if strings.HasPrefix(pvc.Name, prefix) {
				value := strings.TrimPrefix(pvc.Name, prefix)
				if parsed, err := strconv.ParseInt(value, 10, 32); err == nil && parsed >= 0 && strconv.FormatInt(parsed, 10) == value {
					ordinal = parsed
				}
				break
			}
		}
		if ordinal < int64(protectedReplicas) {
			continue
		}
		retain, err := runtimeconfig.RetainPVCOnScaleDown(&sts, pvc.Name)
		if err != nil {
			return err
		}
		if retain {
			continue
		}
		// A newer scale request or StatefulSet update invalidates this cleanup
		// snapshot. Retry rather than deleting against an obsolete decision.
		var checkedDDC dv1.DorisDisaggregatedCluster
		var checkedSTS appv1.StatefulSet
		if err := reader.Get(ctx, client.ObjectKeyFromObject(&latest), &checkedDDC); err != nil {
			return err
		}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(&sts), &checkedSTS); err != nil {
			return err
		}
		if checkedDDC.UID != latest.UID || checkedDDC.Generation != latest.Generation ||
			checkedSTS.UID != sts.UID || checkedSTS.Generation != sts.Generation || pool != nil && (checkedDDC.ResourceVersion != latest.ResourceVersion || checkedSTS.ResourceVersion != sts.ResourceVersion) {
			return fmt.Errorf("PVC cleanup snapshot changed for %s/%s; retrying", latest.Namespace, sts.Name)
		}
		if err := dcgs.DeleteUnusedPVC(ctx, pvc); err != nil {
			sc.RecordPVCDeleteError(dcgs.K8srecorder, ddc, err)
			mergeError = utils.MergeError(mergeError, err)
		}
	}
	return mergeError
}

func (dcgs *DisaggregatedComputeGroupsController) GetControllerName() string {
	return dcgs.ControllerName
}

func (dcgs *DisaggregatedComputeGroupsController) UpdateComponentStatus(obj client.Object) error {
	ddc := obj.(*dv1.DorisDisaggregatedCluster)
	cgss := ddc.Status.ComputeGroupStatuses
	// A group may still be waiting to render or an old status may be
	// waiting for cleanup. Count only the groups in the current spec.
	groups := make(map[string]*dv1.ComputeGroup, len(ddc.Spec.ComputeGroups))
	for i := range ddc.Spec.ComputeGroups {
		group := &ddc.Spec.ComputeGroups[i]
		groups[group.UniqueId] = group
	}
	errChan := make(chan error, len(cgss))
	var wg sync.WaitGroup
	for i := range cgss {
		cgs := &cgss[i]
		group := groups[cgs.UniqueId]
		if group == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errChan <- dcgs.updateCGStatus(ddc, group, cgs)
		}()
	}
	wg.Wait()
	close(errChan)
	var errs []error
	for err := range errChan {
		if err != nil {
			errs = append(errs, err)
		}
	}

	for _, cgs := range ddc.Status.ComputeGroupStatuses {
		if cgs.ComputeGroupId == "" {
			if err := dcgs.recordComputeGroupIds(ddc); err != nil {
				errs = append(errs, err)
			}
			break
		}
	}

	health := &ddc.Status.ClusterHealth
	health.CGCount = int32(len(ddc.Spec.ComputeGroups))
	health.CGAvailableCount, health.CGFullAvailableCount = 0, 0
	for _, cgs := range cgss {
		if groups[cgs.UniqueId] == nil {
			continue
		}
		if cgs.Phase == dv1.Ready {
			health.CGFullAvailableCount++
		}
		if cgs.AvailableReplicas > 0 {
			health.CGAvailableCount++
		}
	}
	return errors.Join(errs...)
}

func (dcgs *DisaggregatedComputeGroupsController) recordComputeGroupIds(ddc *dv1.DorisDisaggregatedCluster) error {
	ids, err := dcgs.computeGroupIds(context.Background(), ddc)
	if err != nil {
		return err
	}
	for i, cgs := range ddc.Status.ComputeGroupStatuses {
		ddc.Status.ComputeGroupStatuses[i].ComputeGroupId = ids[cgs.StatefulsetName]
	}
	return nil
}

// computeGroupIds asks Doris for the compute group id of each StatefulSet.
func (dcgs *DisaggregatedComputeGroupsController) computeGroupIds(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster) (map[string]string, error) {
	// get user and password
	adminUserName, password, err := dcgs.GetManagementAdminUserAndPWD(ctx, ddc)
	if err != nil {
		return nil, err
	}

	// get host and port
	// When the operator and dcr are deployed in different namespace, it will be inaccessible, so need to add the dcr svc namespace
	host := ddc.GetFEVIPAddresss()
	confMap, err := dcgs.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps)
	if err != nil {
		return nil, err
	}
	queryPort := resource.GetPort(confMap, resource.QUERY_PORT)
	cfg := mysql.NewDBConfig()
	cfg.User = adminUserName
	cfg.Password = password
	cfg.Host = host
	cfg.Port = strconv.FormatInt(int64(queryPort), 10)
	cfg.Timeout = queryTimeout

	tlsConfig, secretName := dcgs.DisaggregatedSubDefaultController.FindSecretTLSConfig(confMap, ddc)
	secret, _ := k8s.GetSecret(ctx, dcgs.K8sclient, ddc.Namespace, secretName)

	db, err := connectDoris(cfg, tlsConfig, secret)
	if err != nil {
		klog.Errorf("DisaggregatedComputeGroupsController computeGroupIds new doris client failed,err=%s", err.Error())
		return nil, err
	}
	defer db.Close()

	backends, err := db.ShowBackends()
	if err != nil {
		klog.Errorf("DisaggregatedComputeGroupsController computeGroupIds show backends failed, err=%s", err.Error())
		return nil, err
	}

	return groupIdsByStatefulSet(backends)
}

var podNamePattern = regexp.MustCompile("^(.*)-[0-9]+$")

// groupIdsByStatefulSet returns the compute group ids in the tags of backends by
// the name of the StatefulSet. A backend that is not a Pod has none.
func groupIdsByStatefulSet(backends []*mysql.Backend) (map[string]string, error) {
	ids := map[string]string{}
	for _, backend := range backends {
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(backend.Tag), &tags); err != nil {
			return nil, fmt.Errorf("read the tag %q of backend %s: %w", backend.Tag, backend.Host, err)
		}
		id, ok := tags[mysql.COMPUTE_GROUP_ID]
		if !ok {
			return nil, fmt.Errorf("the tag %q of backend %s has no %s", backend.Tag, backend.Host, mysql.COMPUTE_GROUP_ID)
		}
		podName, _, _ := strings.Cut(backend.Host, ".")
		if match := podNamePattern.FindStringSubmatch(podName); match != nil {
			ids[match[1]] = id
		}
	}
	return ids, nil
}

func (dcgs *DisaggregatedComputeGroupsController) updateCGStatus(ddc *dv1.DorisDisaggregatedCluster, group *dv1.ComputeGroup, cgs *dv1.ComputeGroupStatus) error {
	// An earlier Ready observation cannot establish the current rollout.
	// Preserve the phases owned by the scale-down and graceful workflows.
	wasReady := cgs.Phase == dv1.Ready
	if wasReady {
		cgs.Phase = dv1.Reconciling
	}
	cgs.UpdatedReplicas = 0
	cgs.Replicas = ptr.Deref(group.Replicas, int32(1))
	sts, err := dcgs.RolloutStatefulSet(ddc, cgs.StatefulsetName)
	if err != nil {
		return err
	}
	rollout, err := dcgs.ObserveRollout(ddc, sts, dcgs.newCGPodsSelector(ddc.Name, cgs.UniqueId),
		resource.DISAGGREGATED_BE_MAIN_CONTAINER_NAME, group.Image, cgs.Replicas)
	if err != nil {
		return err
	}
	cgs.AvailableReplicas = int32(len(rollout.Ready))
	cgs.UpdatedReplicas = rollout.Updated
	if hasGracefulAction(sts) {
		if wasReady {
			cgs.Phase = dv1.GracefulRolling
		}
		return nil
	}
	if sts.Annotations[decommissionActionAnnotation] != "" {
		cgs.Phase = dv1.Decommissioning
	} else if rollout.Pending == "" {
		cgs.Phase = dv1.Ready
	} else if cgs.Phase == dv1.Decommissioning {
		cgs.Phase = dv1.Reconciling // That scale-in has ended.
	}
	return nil
}

func hasGracefulAction(sts *appv1.StatefulSet) bool {
	if sts == nil || sts.Annotations == nil {
		return false
	}
	return sts.Annotations[gracefulActionAnnotation] != ""
}

// volumeSettings returns the settings for the volumes. It names a file cache
// that is not on the volumes, because they stay at the default directories.
func (dcgs *DisaggregatedComputeGroupsController) volumeSettings(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup, cvs map[string]interface{}) (map[string]interface{}, bool, error) {
	var live appv1.StatefulSet
	key := types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.GetCGStatefulsetName(cg)}
	if err := dcgs.K8sclient.Get(ctx, key, &live); err != nil {
		return cvs, false, client.IgnoreNotFound(err)
	}
	settings, keep := dcgs.VolumeSettings(&live, cvs, dv1.DisaggregatedBE, &cg.CommonSpec)
	if outside, mounted := dcgs.UnmountedCache(cvs, settings, &cg.CommonSpec); keep && len(outside) != 0 {
		runtimeuser.Remind(dcgs.K8sclient, dcgs.K8srecorder, ddc, live.Name, "VolumesNotMoved", fmt.Sprintf(
			"keeps its volumes at %s, because an earlier Operator release could not read be.conf and Kubernetes cannot change the volumes of a StatefulSet. "+
				"The file cache in %s is not on a volume. To use the volumes, set file_cache_path to a directory on them.",
			strings.Join(mounted, ", "), strings.Join(outside, ", ")))
	}
	return settings, keep, nil
}

// RenderStatefulSet prepares the Pod template used by reconciliation and Preflight.
func (dcgs *DisaggregatedComputeGroupsController) RenderStatefulSet(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, cg *dv1.ComputeGroup, cvs map[string]interface{}) (*appv1.StatefulSet, error) {
	if cg.Replicas == nil {
		cg.Replicas = resource.GetInt32Pointer(1)
	}
	// The template also depends on the configuration of FE.
	if _, err := dcgs.GetConfigValuesFromConfigMaps(ddc.Namespace, resource.FE_RESOLVEKEY, ddc.Spec.FeSpec.ConfigMaps); err != nil {
		return nil, err
	}
	volumes, keep, err := dcgs.volumeSettings(ctx, ddc, cg, cvs)
	if err != nil {
		return nil, err
	}
	st, err := dcgs.newStatefulset(ddc, cg, volumes)
	if err != nil {
		return nil, condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.computeGroups[%s]: %w", cg.UniqueId, err))
	}
	resource.MarkDefaultVolumes(st, keep)
	dcgs.RemindSkippedSettings(ddc, st.Name, resource.BE_RESOLVEKEY, cg.ConfigMaps)
	policy := runtimeuser.BackendPolicy{SystemInitMode: cg.SystemInitMode, SkipDefaultSystemInit: cg.SkipDefaultSystemInit,
		DefaultSystemInitResources: cg.DefaultSystemInitResources,
		SystemInitialization:       resource.DisaggregatedSystemInitialization(&cg.CommonSpec),
		WorkloadGroup:              cg.EnableWorkloadGroup, IgnorePrivileged: true, Config: cvs, Recorder: dcgs.K8srecorder}
	if err := runtimeuser.PrepareBackend(ctx, dcgs.K8sclient, ddc, st, policy, cg.VolumePermissionMigration); err != nil {
		return nil, fmt.Errorf("spec.computeGroups[%s]: %w", cg.UniqueId, err)
	}
	if err := runtimeconfig.Prepare(ctx, dcgs.K8sclient, ddc, st, cvs); err != nil {
		return nil, err
	}
	if err := runtimeuser.AttachHelper(st, policy.WorkloadGroup); err != nil {
		return nil, err
	}
	if err := resource.MountManagementCSI(st, ddc); err != nil {
		return nil, err
	}
	return resource.WithPodExtensions(st, &cg.PodExtensions, fmt.Sprintf("spec.computeGroups[%s]", cg.UniqueId))
}
