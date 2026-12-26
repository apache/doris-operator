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

/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	scaling "github.com/apache/doris-operator/pkg/controller/autoscaling"
	"maps"
	"slices"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	"github.com/apache/doris-operator/pkg/controller/sub_controller"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/be"
	bk "github.com/apache/doris-operator/pkg/controller/sub_controller/broker"
	cn "github.com/apache/doris-operator/pkg/controller/sub_controller/cn"
	"github.com/apache/doris-operator/pkg/controller/sub_controller/fe"
	appv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"os"
	controller_builder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	name                 = "doris-cluster-controller"
	feControllerName     = "fe-controller"
	cnControllerName     = "cn-controller"
	beControllerName     = "be-controller"
	brokerControllerName = "broker-controller"
)

// DorisClusterReconciler reconciles a DorisCluster object
type DorisClusterReconciler struct {
	client.Client
	Recorder   record.EventRecorder
	Scheme     *runtime.Scheme
	Scs        map[string]sub_controller.SubController
	held       heldStates
	elasticity *scaling.Engine
}

var (
	_ reconcile.Reconciler = &DorisClusterReconciler{}

	_ Controller = &DorisClusterReconciler{}
)

//+kubebuilder:rbac:groups=doris.selectdb.com,resources=dorisclusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=doris.selectdb.com,resources=dorisclusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=doris.selectdb.com,resources=dorisclusters/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=statefulsets/status,verbs=get
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="core",resources=endpoints,verbs=get;watch;list
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;get;list;patch
//+kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;update;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the DorisCluster object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.4/pkg/reconcile
func (r *DorisClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	klog.FromContext(ctx)
	klog.Info("DorisClusterReconciler reconcile the update crd name ", req.Name, " namespace ", req.Namespace)
	var edcr dorisv1.DorisCluster
	err := r.Client.Get(ctx, req.NamespacedName, &edcr)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}

	if err != nil && !apierrors.IsNotFound(err) {
		klog.Error(err, " the req kind is not exists ", req.NamespacedName, " name ", req.Name)
		return requeueIfError(err)
	}

	dcr := edcr.DeepCopy()

	if keepsWorkloads(dcr) {
		return ctrl.Result{}, nil
	}

	if !dcr.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.resourceClean(ctx, dcr)
	}

	if reconcilePaused(r.Recorder, dcr) {
		klog.Infof("DorisClusterReconciler skip paused DorisCluster namespace=%s name=%s", dcr.Namespace, dcr.Name)
		return ctrl.Result{}, nil
	}

	if again, err := adoptOwnerless(ctx, r.Client, r.Recorder, dcr); err != nil {
		return r.stop(ctx, dcr, []componentResult{{err: err}})
	} else if again {
		return ctrl.Result{RequeueAfter: heldWaitRequeue}, nil
	}

	if err := sub_controller.CheckManagementSource(ctx, r.Client, r.Recorder, dcr); err != nil {
		return r.stop(ctx, dcr, []componentResult{{err: err}})
	}

	if err := feheap.EnsurePolicy(ctx, r.Client, dcr); err != nil {
		return r.stop(ctx, dcr, []componentResult{{err: err}})
	}

	if err := runtimeconfig.EnsurePolicy(ctx, r.Client, dcr); err != nil {
		return r.stop(ctx, dcr, []componentResult{{err: runtimeConfigError(err)}})
	}

	active, err := r.elasticity.Sync(ctx, dcr)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cn := dcr.Spec.CnSpec; cn != nil {
		cn.Replicas = scaling.Effective(dcr.Status.Elasticity, "cn", cn.Replicas)
	}
	//subControllers reconcile for create or update sub resource.
	// The sub-controllers run in a fixed order. A component that waits, is
	// blocked or fails does not stop the others: the Reconciled condition
	// reports it, and a failure is returned after the status update.
	var volumes sub_controller.ExpansionReport
	subControllers := r.subControllers()
	upgradePending := false
	var failed error
	// The cluster steps above passed.
	results := []componentResult{{}}
	for _, rc := range subControllers {
		err := rc.Sync(ctx, dcr, &volumes)
		results = append(results, componentResults(rc.GetControllerName(), err)...)
		if err == nil {
			continue
		}
		if sub_controller.IsBackendUpgradePending(err) {
			upgradePending = true
			continue
		}
		if _, held := heldError(err); held {
			continue
		}
		klog.Error("DorisClusterReconciler reconcile ", " sub resource reconcile failed ", "namespace: ", dcr.Namespace, " name: ", dcr.Name, " controller: ", rc.GetControllerName(), " error: ", err)
		if failed == nil {
			failed = err
		}
	}
	// A probe's name includes the cluster generation, so the Operator never
	// reads the probes of earlier generations again.
	if err := runtimeuser.DeleteSupersededProbes(ctx, r.Client, dcr); err != nil {
		klog.Infof("DorisClusterReconciler namespace=%s name=%s: %s", dcr.Namespace, dcr.Name, err.Error())
	}
	reconciled, heldRequeue := r.held.report(dcr, r.Recorder, results)
	migration := r.held.migrationCondition(ctx, r.Client, r.Recorder, dcr, dcr.Status.Conditions, dorisClusterMigrationTargets(dcr))

	//generate the dcr status.
	// An unfinished component skips the cleanup and keeps its stored status,
	// as every component did when an error stopped the reconcile: its replicas
	// and PVCs may still differ from the spec, and its stored configuration
	// hash restarts it for a configuration change once it reconciles. The
	// other components clean up and record their status, so that a restart
	// that they applied is not applied again.
	unfinished := unfinishedComponents(results)
	if err := r.clearNoEffectResources(ctx, dcr, unfinished); err != nil {
		err = errors.Join(failed, err)
		return r.fail(ctx, dcr, err, failedCondition(reconciled, err, dcr.Generation), migration)
	}
	for _, rc := range subControllers {
		//update component status.

		if err := rc.UpdateComponentStatus(dcr); err != nil {
			klog.Errorf("DorisClusterReconciler reconcile update component %s status failed.err=%s\n", rc.GetControllerName(), err.Error())
			err = errors.Join(failed, err)
			return r.fail(ctx, dcr, err, failedCondition(reconciled, err, dcr.Generation), migration)
		}
	}
	keepStoredStatus(dcr, &edcr, unfinished)
	setConditions(&dcr.Status.Conditions, reconciled, migration)
	expansionPoll := volumes.Update(&dcr.Status.Conditions, dcr.Generation, reconciled)
	if failed != nil {
		// Record the other components; the failed one is retried.
		if err := r.updateDorisClusterStatus(ctx, dcr); err != nil {
			klog.Errorf("DorisClusterReconciler update the status of dorisCluster namespace=%s, name=%s failed, err=%s", dcr.Namespace, dcr.Name, err.Error())
		}
		return requeueIfError(failed)
	}

	//if dcr has updated by doris operator, should update it in apiserver. if not ignore it.
	if err = r.revertDorisClusterSomeFields(ctx, &edcr, dcr); err != nil {
		klog.Errorf("DorisClusterReconciler updateDorisClusterToOld update dorisCluster namespace=%s, name=%s failed, err=%s", dcr.Namespace, dcr.Name, err.Error())
		return r.fail(ctx, dcr, err, failedCondition(reconciled, err, dcr.Generation), migration)
	}

	if err := r.updateDorisClusterStatus(ctx, dcr); err != nil {
		return ctrl.Result{}, err
	}

	// A status write and the next check are independent. Held components
	// already have a retry delay, which can grow for configuration errors.
	result := ctrl.Result{RequeueAfter: heldRequeue}
	result = requeueSoonest(result, expansionPoll)
	if active {
		result = requeueSoonest(result, scaling.Poll)
	}
	if upgradePending {
		result = requeueSoonest(result, sub_controller.UpgradeRequeueAfter)
	}
	if waitingForPods(dcr, unfinished) {
		result = requeueSoonest(result, heldWaitRequeue)
	}
	return result, nil
}

// stop ends a reconcile that a cluster step stopped before the
// sub-controllers. It writes the conditions, and returns the error that
// failed the reconcile, or requeues a cluster that waits or is blocked.
func (r *DorisClusterReconciler) stop(ctx context.Context, dcr *dorisv1.DorisCluster, results []componentResult) (ctrl.Result, error) {
	reconciled, requeue := r.held.report(dcr, r.Recorder, results)
	migration := r.held.migrationCondition(ctx, r.Client, r.Recorder, dcr, dcr.Status.Conditions, dorisClusterMigrationTargets(dcr))
	if err := failedResult(results); err != nil {
		return r.fail(ctx, dcr, err, reconciled, migration)
	}
	setConditions(&dcr.Status.Conditions, reconciled, migration)
	r.saveConditions(ctx, dcr)
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// fail ends a failed reconcile. It writes only the conditions, because the
// other status fields would be partial, and returns err.
func (r *DorisClusterReconciler) fail(ctx context.Context, dcr *dorisv1.DorisCluster, err error, conditions ...*metav1.Condition) (ctrl.Result, error) {
	setConditions(&dcr.Status.Conditions, conditions...)
	r.saveConditions(ctx, dcr)
	return requeueIfError(err)
}

// subControllers returns the sub-controllers in a fixed order: FE, BE, CN,
// Broker. The order of a map changes on every reconcile.
func (r *DorisClusterReconciler) subControllers() []sub_controller.SubController {
	keys := slices.Collect(maps.Keys(r.Scs))
	rank := func(key string) int { return componentRank(componentLabel(r.Scs[key].GetControllerName())) }
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(a, b)) })
	controllers := make([]sub_controller.SubController, 0, len(keys))
	for _, key := range keys {
		controllers = append(controllers, r.Scs[key])
	}
	return controllers
}

// keepStoredStatus restores the stored status of each listed component that
// has one.
func keepStoredStatus(dcr, stored *dorisv1.DorisCluster, components map[string]bool) {
	if components["spec.feSpec"] && stored.Status.FEStatus != nil {
		dcr.Status.FEStatus = stored.Status.FEStatus.DeepCopy()
	}
	if components["spec.beSpec"] && stored.Status.BEStatus != nil {
		dcr.Status.BEStatus = stored.Status.BEStatus.DeepCopy()
	}
	if components["spec.cnSpec"] && stored.Status.CnStatus != nil {
		dcr.Status.CnStatus = stored.Status.CnStatus.DeepCopy()
	}
	if components["spec.brokerSpec"] && stored.Status.BrokerStatus != nil {
		dcr.Status.BrokerStatus = stored.Status.BrokerStatus.DeepCopy()
	}
}

// saveConditions writes only the conditions of dcr, for a reconcile that
// ends before the status update. The other status fields would be partial.
func (r *DorisClusterReconciler) saveConditions(ctx context.Context, dcr *dorisv1.DorisCluster) {
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest dorisv1.DorisCluster
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(dcr), &latest); err != nil {
			return err
		}
		changed := false
		for _, c := range dcr.Status.Conditions {
			changed = meta.SetStatusCondition(&latest.Status.Conditions, c) || changed
		}
		if !changed {
			return nil
		}
		return r.Client.Status().Update(ctx, &latest)
	}); err != nil {
		klog.Errorf("DorisClusterReconciler update the conditions of dorisCluster namespace=%s, name=%s failed, err=%s", dcr.Namespace, dcr.Name, err.Error())
	}
}

// if cluster spec be reverted, doris operator should revert to old.
// this action is not good, but this will be a good shield for scale down of fe.
func (r *DorisClusterReconciler) revertDorisClusterSomeFields(ctx context.Context, getDcr, updatedDcr *dorisv1.DorisCluster) error {
	before, after := getDcr.Spec.FeSpec, updatedDcr.Spec.FeSpec
	if before == nil || after == nil || before.Replicas == nil || after.Replicas == nil {
		return nil
	}
	if *before.Replicas != *after.Replicas {
		reverted := getDcr.DeepCopy()
		reverted.Spec.FeSpec.Replicas = after.Replicas
		return k8s.ApplyDorisCluster(ctx, r.Client, reverted)
	}

	return nil
}

func (r *DorisClusterReconciler) updateDorisCluster(ctx context.Context, dcr *dorisv1.DorisCluster) error {
	return k8s.ApplyDorisCluster(ctx, r.Client, dcr)
}

func (r *DorisClusterReconciler) clearNoEffectResources(ctx context.Context, cluster *dorisv1.DorisCluster, skip map[string]bool) error {
	//calculate the status of doris cluster by subresource's status.
	//clear resources when sub resource deleted. example: deployed fe,be,cn, when cn spec is deleted we should delete cn resources.
	var errs []error
	for _, rc := range r.subControllers() {
		if skip[componentLabel(rc.GetControllerName())] {
			continue
		}
		if done, err := rc.ClearResources(ctx, cluster); err != nil {
			errs = append(errs, fmt.Errorf("%s cleanup: %w", rc.GetControllerName(), err))
		} else if !done {
			errs = append(errs, fmt.Errorf("%s cleanup pending", rc.GetControllerName()))
		}
	}
	return errors.Join(errs...)
}

func (r *DorisClusterReconciler) updateDorisClusterStatus(ctx context.Context, dcr *dorisv1.DorisCluster) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var latest dorisv1.DorisCluster
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(dcr), &latest); err != nil {
			return err
		}
		if latest.UID != dcr.UID || latest.Generation != dcr.Generation {
			return nil
		}
		desired := dcr.Status.DeepCopy()
		desired.Elasticity = latest.Status.Elasticity
		keepTransitionTimes(desired, &latest.Status)
		if sameDorisClusterStatus(desired, &latest.Status) {
			return nil
		}
		latest.Status = *desired
		return r.Client.Status().Update(ctx, &latest)
	})
}

// Only poll for Pods of components that applied their desired state.
// A blocked component may still have an initializing status from an earlier pass.
func waitingForPods(dcr *dorisv1.DorisCluster, unfinished map[string]bool) bool {
	pending := func(status *dorisv1.ComponentStatus) bool {
		return status == nil || status.ComponentCondition.Phase != dorisv1.Available
	}
	spec, status := &dcr.Spec, &dcr.Status
	return (spec.FeSpec != nil && !unfinished["spec.feSpec"] && pending(status.FEStatus)) ||
		(spec.BeSpec != nil && !unfinished["spec.beSpec"] && pending(status.BEStatus)) ||
		(spec.CnSpec != nil && !unfinished["spec.cnSpec"] && (status.CnStatus == nil || pending(&status.CnStatus.ComponentStatus))) ||
		(spec.BrokerSpec != nil && !unfinished["spec.brokerSpec"] && pending(status.BrokerStatus))
}

// clean all resource deploy by DorisCluster
func (r *DorisClusterReconciler) resourceClean(ctx context.Context, dcr *dorisv1.DorisCluster) error {
	return r.clearNoEffectResources(ctx, dcr, nil)
}

func (r *DorisClusterReconciler) resourceBuilder(builder *ctrl.Builder) *ctrl.Builder {
	return builder.For(&dorisv1.DorisCluster{}).
		Owns(&appv1.StatefulSet{}, controller_builder.MatchEveryOwner).
		Owns(&corev1.Pod{}, controller_builder.MatchEveryOwner).
		Owns(&corev1.Service{}, controller_builder.MatchEveryOwner).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}, controller_builder.MatchEveryOwner)
}

func (r *DorisClusterReconciler) watchPodBuilder(builder *ctrl.Builder) *ctrl.Builder {
	mapFn := handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, a client.Object) []reconcile.Request {
			labels := a.GetLabels()
			dorisName := labels[dorisv1.DorisClusterLabelKey]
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
			if _, ok := e.Object.GetLabels()[dorisv1.DorisClusterLabelKey]; !ok {
				return false
			}

			return true
		},
		UpdateFunc: func(u event.UpdateEvent) bool {
			if _, ok := u.ObjectOld.GetLabels()[dorisv1.DorisClusterLabelKey]; !ok {
				return false
			}

			return u.ObjectOld != u.ObjectNew
		},
		DeleteFunc: func(d event.DeleteEvent) bool {
			if _, ok := d.Object.GetLabels()[dorisv1.DorisClusterLabelKey]; !ok {
				return false
			}

			return true
		},
	}

	return builder.Watches(&corev1.Pod{},
		mapFn, controller_builder.WithPredicates(p))
}

// SetupWithManager sets up the controller with the Manager.
func (r *DorisClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &dorisv1.DorisCluster{}, coreConfigMapIndex, coreConfigMapIndexKeys); err != nil {
		return err
	}
	if executor, ok := r.Scs[cnControllerName].(scaling.Executor); ok {
		var err error
		r.elasticity, err = scaling.New(mgr, executor, name)
		if err != nil {
			return err
		}
	}
	builder := r.resourceBuilder(ctrl.NewControllerManagedBy(mgr))
	builder = r.elasticity.Watch(builder, false)
	builder = r.watchPodBuilder(builder)
	builder = r.watchFEEndpointsBuilder(builder)
	builder = r.watchConfigMapBuilder(builder)
	return builder.Complete(r)
}

// watchFEEndpointsBuilder enqueues the DorisCluster when the endpoints of its FE access service change.
// The BE, CN and broker are only created once those endpoints list a ready address, and the endpoints
// controller often adds the address after the FE pod has already turned ready.
func (r *DorisClusterReconciler) watchFEEndpointsBuilder(builder *ctrl.Builder) *ctrl.Builder {
	return builder.Watches(&corev1.Endpoints{}, handler.EnqueueRequestsFromMapFunc(feEndpointsToDorisCluster))
}

// feEndpointsToDorisCluster maps the endpoints of an FE access service to the DorisCluster that owns the
// service, using the service labels that the endpoints controller copies onto the endpoints.
func feEndpointsToDorisCluster(ctx context.Context, endpoints client.Object) []reconcile.Request {
	labels := endpoints.GetLabels()
	dorisName := labels[dorisv1.OwnerReference]
	if dorisName == "" || labels[dorisv1.ComponentLabelKey] != string(dorisv1.Component_FE) ||
		labels[dorisv1.ServiceRoleForCluster] != string(dorisv1.Service_Role_Access) {
		return nil
	}

	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: dorisName, Namespace: endpoints.GetNamespace()}}}
}

// Init initial the DorisClusterReconciler for reconcile.
func (r *DorisClusterReconciler) Init(mgr ctrl.Manager, options *Options) {
	subcs := make(map[string]sub_controller.SubController)
	fc := fe.New(mgr.GetClient(), k8s.NewDedupRecorder(mgr.GetEventRecorderFor(feControllerName)))
	fc.APIReader = mgr.GetAPIReader()
	subcs[feControllerName] = fc
	be := be.New(mgr.GetClient(), k8s.NewDedupRecorder(mgr.GetEventRecorderFor(beControllerName)))
	be.APIReader = mgr.GetAPIReader()
	subcs[beControllerName] = be
	cn := cn.New(mgr.GetClient(), k8s.NewDedupRecorder(mgr.GetEventRecorderFor(cnControllerName)))
	cn.Reader = mgr.GetAPIReader()
	subcs[cnControllerName] = cn
	brk := bk.New(mgr.GetClient(), k8s.NewDedupRecorder(mgr.GetEventRecorderFor(brokerControllerName)))
	brk.APIReader = mgr.GetAPIReader()
	subcs[brokerControllerName] = brk

	if err := (&DorisClusterReconciler{
		Client:   mgr.GetClient(),
		Recorder: k8s.NewDedupRecorder(mgr.GetEventRecorderFor(name)),
		Scs:      subcs,
	}).SetupWithManager(mgr); err != nil {
		klog.Error(err, " unable to create controller ", "controller ", "DorisCluster ")
		os.Exit(1)
	}
	klog.Infof("dorisclusterreconcile %t", options.EnableWebHook)
	if options.EnableWebHook {
		if err := (&dorisv1.DorisCluster{}).SetupWebhookWithManager(mgr); err != nil {
			klog.Error(err, " unable to create unnamedwatches ", " controller ", " DorisCluster ")
			os.Exit(1)
		}
	}
}
