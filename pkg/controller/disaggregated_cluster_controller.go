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

package controller

import (
	"context"
	"errors"
	"fmt"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	"os"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/hash"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	dcgs "github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/computegroups"
	dfe "github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/disaggregated_fe"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/disaggregated_cluster/metaservice"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	controller_builder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	_ reconcile.Reconciler = &DisaggregatedClusterReconciler{}
	_ Controller           = &DisaggregatedClusterReconciler{}
)

var (
	disaggregatedClusterController = "disaggregatedClusterController"
)

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;update;delete
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=create;get;list;watch;patch;update;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;get;list;patch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get
type DisaggregatedClusterReconciler struct {
	client.Client
	Recorder   record.EventRecorder
	Scheme     *runtime.Scheme
	Scs        map[string]sc.DisaggregatedSubController
	held       heldStates
	elasticity *scaling.Engine
}

func (dc *DisaggregatedClusterReconciler) Init(mgr ctrl.Manager, options *Options) {
	scs := make(map[string]sc.DisaggregatedSubController)
	msc := metaservice.New(mgr)
	scs[msc.GetControllerName()] = msc

	dfec := dfe.New(mgr)
	scs[dfec.GetControllerName()] = dfec
	dccsc := dcgs.New(mgr)
	scs[dccsc.GetControllerName()] = dccsc

	if err := (&DisaggregatedClusterReconciler{
		Client:   mgr.GetClient(),
		Recorder: k8s.NewDedupRecorder(mgr.GetEventRecorderFor(disaggregatedClusterController)),
		Scs:      scs,
	}).SetupWithManager(mgr); err != nil {
		klog.Error(err, "unable to create controller ", "disaggregatedClusterReconciler")
		os.Exit(1)
	}

	if options.EnableWebHook {
		if err := (&dv1.DorisDisaggregatedCluster{}).SetupWebhookWithManager(mgr); err != nil {
			klog.Error(err, " unable to create unnamedwatches ", " controller ", " DorisDisaggregatedCluster ")
			os.Exit(1)
		}
	}
}

func (dc *DisaggregatedClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	for _, sub := range dc.Scs {
		if executor, ok := sub.(scaling.Executor); ok {
			var err error
			dc.elasticity, err = scaling.New(mgr, executor, disaggregatedClusterController)
			if err != nil {
				return err
			}
		}
	}
	builder := dc.resourceBuilder(ctrl.NewControllerManagedBy(mgr))
	builder = dc.elasticity.Watch(builder, true)
	builder = dc.watchPodBuilder(builder)
	builder = dc.watchFDBConfigMapBuilder(builder)
	builder = watchClaimDeletion(builder, disaggregatedClusterOfClaim)
	return builder.Complete(dc)
}

func (dc *DisaggregatedClusterReconciler) watchPodBuilder(builder *ctrl.Builder) *ctrl.Builder {
	mapFn := handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, a client.Object) []reconcile.Request {
			labels := a.GetLabels()
			dorisName := labels[dv1.DorisDisaggregatedClusterName]
			if dorisName != "" {
				return []reconcile.Request{
					{NamespacedName: types.NamespacedName{
						Name:      dorisName,
						Namespace: a.GetNamespace(),
					}},
				}
			}

			return nil
		})

	p := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			if _, ok := e.Object.GetLabels()[dv1.DorisDisaggregatedClusterName]; !ok {
				return false
			}

			return true
		},
		UpdateFunc: func(u event.UpdateEvent) bool {
			if _, ok := u.ObjectOld.GetLabels()[dv1.DorisDisaggregatedClusterName]; !ok {
				return false
			}

			return u.ObjectOld != u.ObjectNew
		},
		DeleteFunc: func(d event.DeleteEvent) bool {
			if _, ok := d.Object.GetLabels()[dv1.DorisDisaggregatedClusterName]; !ok {
				return false
			}

			return true
		},
	}

	return builder.Watches(&corev1.Pod{},
		mapFn, controller_builder.WithPredicates(p))
}

func (dc *DisaggregatedClusterReconciler) watchFDBConfigMapBuilder(builder *ctrl.Builder) *ctrl.Builder {
	mapFn := handler.EnqueueRequestsFromMapFunc(dc.mapFDBConfigMapToDDCs)
	return builder.Watches(&corev1.ConfigMap{}, mapFn, controller_builder.WithPredicates(fdbConfigMapPredicate()))
}

func fdbConfigMapPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := fdbClusterFile(e.Object)
			return ok
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldValue, oldOK := fdbClusterFile(e.ObjectOld)
			newValue, newOK := fdbClusterFile(e.ObjectNew)
			return oldOK != newOK || oldValue != newValue
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			_, ok := fdbClusterFile(e.Object)
			return ok
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func (dc *DisaggregatedClusterReconciler) mapFDBConfigMapToDDCs(ctx context.Context, obj client.Object) []reconcile.Request {
	var ddcList dv1.DorisDisaggregatedClusterList
	if err := dc.List(ctx, &ddcList); err != nil {
		klog.Errorf("list DorisDisaggregatedClusters for FDB ConfigMap %s/%s failed: %s", obj.GetNamespace(), obj.GetName(), err.Error())
		return nil
	}

	requests := make([]reconcile.Request, 0)
	for i := range ddcList.Items {
		ddc := &ddcList.Items[i]
		if ddc.Spec.MetaService.FDB.Address != "" {
			continue
		}
		ref := ddc.Spec.MetaService.FDB.ConfigMapNamespaceName
		if ref.Namespace == obj.GetNamespace() && ref.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: ddc.Namespace,
				Name:      ddc.Name,
			}})
		}
	}

	return requests
}

func fdbClusterFile(obj client.Object) (string, bool) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return "", false
	}
	value, ok := cm.Data[metaservice.FDBClusterFileKey]
	return value, ok
}

func (dc *DisaggregatedClusterReconciler) resourceBuilder(builder *ctrl.Builder) *ctrl.Builder {
	return builder.For(&dv1.DorisDisaggregatedCluster{}).
		Owns(&appv1.StatefulSet{}, controller_builder.MatchEveryOwner).
		Owns(&corev1.Pod{}, controller_builder.MatchEveryOwner).
		Owns(&corev1.Service{}, controller_builder.MatchEveryOwner)
}

// Reconcile steps:
// 1. check and register instance info. info register in memory. periodical sync.
// 2. sync resource.
// 3. clear need delete resource.
// 4. display new status(eorganize status, update cr or status)
func (dc *DisaggregatedClusterReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var ddc dv1.DorisDisaggregatedCluster
	err := dc.Get(ctx, req.NamespacedName, &ddc)
	if apierrors.IsNotFound(err) {
		klog.Warningf("disaggreatedClusterReconciler not find resource DorisDisaggregatedCluster namespaceName %s", req.NamespacedName)
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if keepsWorkloads(&ddc) {
		return ctrl.Result{}, nil
	}
	if ddc.DeletionTimestamp.IsZero() {
		if reconcilePaused(dc.Recorder, &ddc) {
			klog.Infof("disaggregatedClusterReconciler skip paused DorisDisaggregatedCluster namespace=%s name=%s", ddc.Namespace, ddc.Name)
			return ctrl.Result{}, nil
		}
		if again, err := adoptOwnerless(ctx, dc.Client, dc.Recorder, &ddc); err != nil {
			return dc.stop(ctx, &ddc, []componentResult{{err: err}})
		} else if again {
			return ctrl.Result{RequeueAfter: heldWaitRequeue}, nil
		}
	}
	if err := sc.CheckManagementSource(ctx, dc.Client, dc.Recorder, &ddc); err != nil {
		return dc.stop(ctx, &ddc, []componentResult{{err: err}})
	}

	if err := feheap.EnsurePolicy(ctx, dc.Client, &ddc); err != nil {
		return dc.stop(ctx, &ddc, []componentResult{{err: err}})
	}

	if err := runtimeconfig.EnsurePolicy(ctx, dc.Client, &ddc); err != nil {
		return dc.stop(ctx, &ddc, []componentResult{{err: runtimeConfigError(err)}})
	}

	active, err := dc.elasticity.Sync(ctx, &ddc)
	if err != nil {
		return ctrl.Result{}, err
	}
	hv := hash.HashObject(ddc.Spec)
	// Use effective counts for reconciliation, upgrade gates, PVCs and status.
	// Restore the user values before any ordinary parent update.
	declared := map[string]*int32{}
	if active {
		for i := range ddc.Spec.ComputeGroups {
			g := &ddc.Spec.ComputeGroups[i]
			if s := scaling.Find(ddc.Status.Elasticity, "cg/"+g.UniqueId); s != nil && s.CommittedReplicas > 0 {
				declared[g.UniqueId] = g.Replicas
				g.Replicas = scaling.Effective(ddc.Status.Elasticity, s.Key, g.Replicas)
			}
		}
	}

	var res ctrl.Result
	var msg string
	var volumes sc.ExpansionReport
	results, reconRes, reconErr := dc.reconcileSub(ctx, &ddc, &volumes)
	// A probe's name includes the cluster generation, so the Operator never
	// reads the probes of earlier generations again.
	if err := runtimeuser.DeleteSupersededProbes(ctx, dc.Client, &ddc); err != nil {
		klog.Infof("disaggregatedClusterReconciler namespace=%s name=%s: %s", ddc.Namespace, ddc.Name, err.Error())
	}
	if reconErr != nil {
		msg = msg + reconErr.Error()
	}
	if !reconRes.IsZero() {
		res = reconRes
	}
	reconciled, heldRequeue := dc.held.report(&ddc, dc.Recorder, results)
	migration := dc.held.migrationCondition(ctx, dc.Client, dc.Recorder, &ddc, ddc.Status.Conditions, disaggregatedMigrationTargets(&ddc))

	// clear unused resources.
	var clearRes ctrl.Result
	var clearErr error
	// While a component waits or is blocked, the cleanup waits, as after a failure.
	if reconErr == nil && len(unfinishedComponents(results)) == 0 {
		clearRes, clearErr = dc.clearUnusedResources(ctx, &ddc)
	}
	if clearErr != nil {
		msg = msg + clearErr.Error()
		reconciled = failedCondition(reconciled, clearErr, ddc.Generation)
	}
	setConditions(&ddc.Status.Conditions, reconciled, migration)
	expansionPoll := volumes.Update(&ddc.Status.Conditions, ddc.Generation, reconciled)

	if !clearRes.IsZero() {
		res = clearRes
	}

	dc.reorganizeStatus(&ddc, reconciled)
	for i := range ddc.Spec.ComputeGroups {
		g := &ddc.Spec.ComputeGroups[i]
		if replicas, ok := declared[g.UniqueId]; ok {
			g.Replicas = replicas
		}
	}
	disRes, disErr := dc.updateObjectORStatus(ctx, &ddc, hv)
	if disErr != nil {
		msg = msg + disErr.Error()
	}
	if !disRes.IsZero() {
		res = disRes
	}
	if reconRes.RequeueAfter > 0 {
		res = reconRes
	}

	if msg != "" {
		return res, errors.New(msg)
	}
	res = requeueSoonest(res, heldRequeue)
	res = requeueSoonest(res, expansionPoll)
	if active {
		res = requeueSoonest(res, scaling.Poll)
	}
	// A namespace-scoped cache cannot watch external ConfigMaps. Revisit
	// cross-namespace FDB references even while healthy so connection changes
	// propagate without requiring list/watch permissions outside our scope.
	ref := ddc.Spec.MetaService.FDB.ConfigMapNamespaceName
	if res.IsZero() && ddc.Spec.MetaService.FDB.Address == "" &&
		ref.Name != "" && ref.Namespace != "" && ref.Namespace != ddc.Namespace {
		res.RequeueAfter = time.Minute
	}
	return res, nil
}

func (dc *DisaggregatedClusterReconciler) clearUnusedResources(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster) (ctrl.Result, error) {
	var errs []error
	for _, subC := range dc.Scs {
		if _, err := subC.ClearResources(ctx, ddc); err != nil {
			errs = append(errs, fmt.Errorf("%s cleanup: %w", subC.GetControllerName(), err))
		}
	}

	return ctrl.Result{}, errors.Join(errs...)
}

func (dc *DisaggregatedClusterReconciler) reorganizeStatus(ddc *dv1.DorisDisaggregatedCluster, reconciled *metav1.Condition) {
	observed := true
	for _, sub := range dc.Scs {
		if err := sub.UpdateComponentStatus(ddc); err != nil {
			observed = false
			klog.Errorf("DDC %s/%s: read %s status: %v", ddc.Namespace, ddc.Name, sub.GetControllerName(), err)
		}
	}

	status := &ddc.Status
	status.ObservedGeneration = ddc.Generation
	health := &status.ClusterHealth
	rollout := rolloutCondition(ddc, reconciled, observed)
	setConditions(&status.Conditions, rollout)
	switch {
	case status.MetaServiceStatus.AvailableStatus != dv1.Available || status.FEStatus.AvailableStatus != dv1.Available ||
		health.CGAvailableCount <= health.CGCount/2:
		health.Health = dv1.Red
	case health.CGAvailableCount < health.CGCount || rollout.Status != metav1.ConditionTrue:
		health.Health = dv1.Yellow
	default:
		health.Health = dv1.Green
	}
}

// Use the outcome of this pass, never a retained Reconciled=True from an
// earlier pass. A failed read must also revoke completion at the same generation.
func rolloutCondition(ddc *dv1.DorisDisaggregatedCluster, reconciled *metav1.Condition, observed bool) *metav1.Condition {
	c := &metav1.Condition{Type: condition.RolloutComplete, ObservedGeneration: ddc.Generation,
		Status: metav1.ConditionFalse, Reason: "Progressing", LastTransitionTime: conditionTime()}
	status := &ddc.Status
	switch {
	case reconciled != nil && reconciled.Status == metav1.ConditionFalse:
		c.Message = reconciled.Message
		switch reconciled.Reason {
		case condition.ReasonWaitBackendUpgrade, condition.ReasonWaitFERollout, condition.ReasonWaitFEAvailable, condition.ReasonImageIdentityPending, condition.ReasonWaitReplicas:
		default:
			c.Reason = "Blocked"
		}
	case !observed:
		c.Status, c.Reason = metav1.ConditionUnknown, "ObservationFailed"
		c.Message = "Could not confirm the current rollout. Retrying."
	case !ddc.DeletionTimestamp.IsZero():
		c.Message = "Cluster deletion is in progress"
	case status.MetaServiceStatus.Phase != dv1.Ready:
		c.Message = "Waiting for the meta service"
	case status.FEStatus.Phase != dv1.Ready:
		c.Message = "Waiting for the frontends"
	case status.ClusterHealth.CGCount == 0 || status.ClusterHealth.CGFullAvailableCount != status.ClusterHealth.CGCount:
		c.Message = "Waiting for the compute groups"
		for _, group := range status.ComputeGroupStatuses {
			if group.Phase != dv1.Ready {
				c.Message = fmt.Sprintf("Compute group %s: %d/%d updated, %d/%d ready (%s)", group.UniqueId,
					group.UpdatedReplicas, group.Replicas, group.AvailableReplicas, group.Replicas, group.Phase)
				break
			}
		}
	case reconciled == nil || reconciled.Status != metav1.ConditionTrue:
		// A transient write conflict is inconclusive. Keep known progress
		// above, but do not declare success until a subsequent pass.
		c.Status, c.Reason = metav1.ConditionUnknown, "ObservationFailed"
		c.Message = "Waiting for a successful reconciliation"
	default:
		c.Status, c.Reason = metav1.ConditionTrue, "Completed"
		c.Message = "All components are ready at the desired revisions"
	}
	return c
}

// reconcileSub syncs every sub-controller. A waiting or blocked component is
// reported in the results without failing the reconcile.
func (dc *DisaggregatedClusterReconciler) reconcileSub(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, volumes *sc.ExpansionReport) ([]componentResult, ctrl.Result, error) {
	// recall all sub for check error.
	errs := []error{}
	var result ctrl.Result
	// The cluster steps before the sub-controllers passed.
	results := []componentResult{{}}
	for _, subC := range dc.Scs {
		subResults := componentResults(subC.GetControllerName(), subC.Sync(ctx, ddc, volumes))
		results = append(results, subResults...)
		for _, r := range subResults {
			if r.err == nil {
				continue
			}
			if sc.IsBackendUpgradePending(r.err) {
				result.RequeueAfter = sc.UpgradeRequeueAfter
				continue
			}
			if _, held := heldError(r.err); held {
				continue
			}
			klog.Errorf("disaggreatedClusterReconciler sub reconciler %s sync err=%s.", subC.GetControllerName(), r.err.Error())
			errs = append(errs, r.err)
		}
	}

	if len(errs) != 0 {
		msg := ""
		for _, err := range errs {
			msg += err.Error()
		}
		return results, ctrl.Result{}, errors.New(msg)
	}
	return results, result, nil
}

// stop ends a reconcile that a cluster step stopped. It writes the Reconciled
// condition, and returns the error that failed the reconcile, or requeues a
// cluster that waits or is blocked.
func (dc *DisaggregatedClusterReconciler) stop(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, results []componentResult) (ctrl.Result, error) {
	reconciled, requeue := dc.held.report(ddc, dc.Recorder, results)
	migration := dc.held.migrationCondition(ctx, dc.Client, dc.Recorder, ddc, ddc.Status.Conditions, disaggregatedMigrationTargets(ddc))
	setConditions(&ddc.Status.Conditions, reconciled, migration, rolloutCondition(ddc, reconciled, false))
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest dv1.DorisDisaggregatedCluster
		if err := dc.Get(ctx, client.ObjectKeyFromObject(ddc), &latest); err != nil {
			return err
		}
		if latest.UID != ddc.UID || latest.Generation != ddc.Generation {
			return nil
		}
		changed := false
		if latest.Status.ClusterHealth.Health == dv1.Green {
			latest.Status.ClusterHealth.Health = dv1.Yellow
			changed = true
		}
		for _, c := range ddc.Status.Conditions {
			changed = meta.SetStatusCondition(&latest.Status.Conditions, c) || changed
		}
		if !changed {
			return nil
		}
		return dc.Status().Update(ctx, &latest)
	}); err != nil {
		klog.Errorf("disaggreatedClusterReconciler update the conditions of DorisDisaggregatedCluster namespace %s name %s failed, err=%s", ddc.Namespace, ddc.Name, err.Error())
	}
	if err := failedResult(results); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// when spec revert by operator should update cr or directly update status.
func (dc *DisaggregatedClusterReconciler) updateObjectORStatus(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster, preHv string) (ctrl.Result, error) {
	postHv := hash.HashObject(ddc.Spec)
	//clear reconcile used message
	dc.clearReconcileAnnotations(ddc)
	deepCopyDDC := ddc.DeepCopy()
	if preHv != postHv {
		var eddc dv1.DorisDisaggregatedCluster
		if err := dc.Get(ctx, types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.Name}, &eddc); err == nil || !apierrors.IsNotFound(err) {
			if eddc.UID != ddc.UID || eddc.Generation != ddc.Generation {
				return ctrl.Result{Requeue: true}, nil
			}
			if eddc.ResourceVersion != "" {
				ddc.ResourceVersion = eddc.ResourceVersion
			}
		}
		if err := dc.Update(ctx, ddc); err != nil {
			klog.Errorf("disaggreatedClusterReconciler update DorisDisaggregatedCluster namespace %s name %s  failed, err=%s", ddc.Namespace, ddc.Name, err.Error())
			return ctrl.Result{}, err
		}
	}
	res, err := dc.updateDorisDisaggregatedClusterStatus(ctx, deepCopyDDC)

	if err != nil {
		return res, err
	}

	//if decommissioning, be is migrating data should wait it over, so return reconciling after 10 seconds.
	for _, cgs := range ddc.Status.ComputeGroupStatuses {
		if cgs.Phase == dv1.Decommissioning {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if shouldRequeueComputeGroupPhase(cgs.Phase) {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
	}

	// If the cluster status is abnormal(Health is not Green), reconciling is required.
	if ddc.Status.ClusterHealth.Health != dv1.Green {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	return res, nil

}

func shouldRequeueComputeGroupPhase(phase dv1.Phase) bool {
	switch phase {
	case dv1.Reconciling,
		dv1.Scaling,
		dv1.ScaleDownFailed,
		dv1.ResumeFailed,
		dv1.SuspendFailed,
		dv1.GracefulRolling,
		dv1.GracefulScaling,
		dv1.GracefulDeleting:
		return true
	default:
		return false
	}
}

func (dc *DisaggregatedClusterReconciler) clearReconcileAnnotations(ddc *dv1.DorisDisaggregatedCluster) {
	if len(ddc.Annotations) == 0 {
		return
	}

	var delAnnos []string
	delAnnos = append(delAnnos, fmt.Sprintf(dv1.UpdateStatefulsetName, ddc.GetFEStatefulsetName()))
	delAnnos = append(delAnnos, fmt.Sprintf(dv1.UpdateStatefulsetName, ddc.GetMSStatefulsetName()))
	for _, cg := range ddc.Spec.ComputeGroups {
		delAnnos = append(delAnnos, fmt.Sprintf(dv1.UpdateStatefulsetName, ddc.GetCGStatefulsetName(&cg)))
	}

	for _, delAnno := range delAnnos {
		delete(ddc.Annotations, delAnno)
	}
}

func (dc *DisaggregatedClusterReconciler) updateDorisDisaggregatedClusterStatus(ctx context.Context, ddc *dv1.DorisDisaggregatedCluster) (ctrl.Result, error) {
	var eddc dv1.DorisDisaggregatedCluster
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := dc.Get(ctx, types.NamespacedName{Namespace: ddc.Namespace, Name: ddc.Name}, &eddc); err != nil {
			return err
		}
		// A retry can read a new spec. Let its reconcile publish a fresh
		// observation rather than copying an older rollout over it.
		if eddc.UID != ddc.UID || eddc.Generation != ddc.Generation {
			return nil
		}
		elasticity := eddc.Status.Elasticity
		ddc.Status.DeepCopyInto(&eddc.Status)
		eddc.Status.Elasticity = elasticity
		return dc.Status().Update(ctx, &eddc)
	}); err != nil {
		klog.Errorf("updateDorisDisaggregatedClusterStatus update status failed err: %s", err.Error())
		return ctrl.Result{}, err
	}

	// if the status is not equal before reconcile and now the status is not available we should requeue.
	if !disAggregatedInconsistentStatus(&ddc.Status, &eddc) {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}
