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

package autoscaling

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	app "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const Poll = 10 * time.Second

// Executor is implemented by the CN and compute group subcontrollers.
// Inspect validates membership and verifies a committed step. Advance goes on
// with a scale-in. refusal says why it must not begin. Once Doris has begun, a
// scale-in finishes. Registered reports whether Doris has a backend of the
// ordinal, whether or not its Pod runs.
type Executor interface {
	Inspect(ctx context.Context, p *Pool) error
	Advance(ctx context.Context, p *Pool, refusal string) error
	Registered(ctx context.Context, p *Pool, ordinal int32) (bool, error)
}

type Engine struct {
	client.Client
	executor Executor
	metrics  metricReader
	recorder record.EventRecorder
	// memo keeps when the cluster controller last refused a scale-out of a
	// pool. A restart forgets it, which only delays a decision.
	mu   sync.Mutex
	memo map[string]*poolMemo
}

type poolMemo struct {
	used      time.Time
	refusedAt time.Time
	refusal   string
}

// refusalHold keeps a pool from planning the scale-out that the cluster
// controller refused, while VolumeExpansion names another workload.
const refusalHold = 2 * time.Minute

// memoIdle drops the memo of a pool that no pass has needed for an hour, for
// example of a deleted cluster.
const memoIdle = time.Hour

func (e *Engine) memoFor(key string, now time.Time) *poolMemo {
	if e.memo == nil {
		e.memo = map[string]*poolMemo{}
	}
	m := e.memo[key]
	if m == nil {
		for k, old := range e.memo {
			if now.Sub(old.used) > memoIdle {
				delete(e.memo, k)
			}
		}
		m = &poolMemo{}
		e.memo[key] = m
	}
	m.used = now
	return m
}

func (e *Engine) refuse(key, why string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.memoFor(key, now)
	m.refusedAt, m.refusal = now, why
}

func (e *Engine) refused(key string, now time.Time) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.memo[key]; m != nil && !m.refusedAt.IsZero() && now.Sub(m.refusedAt) < refusalHold {
		return m.refusal
	}
	return ""
}

// Event budget of the elasticity recorder, per parent object and event type.
// client-go's default allows 25 events and then one every five minutes. A
// step records about five events, so a few steps would silently drop the
// rest, including Warnings.
const (
	eventBurst = 60
	eventQPS   = 1.0 / 10
)

// New builds the engine. Its events use their own recorder, so that the
// budget of the cluster controller's recorder neither limits nor is used up
// by elasticity events. component is the event source.
func New(mgr ctrl.Manager, executor Executor, component string) (*Engine, error) {
	cfg := mgr.GetConfig()
	direct, err := client.New(cfg, client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return nil, err
	}
	recorder, err := newRecorder(mgr, component)
	if err != nil {
		return nil, err
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	copyClient := *httpClient
	copyClient.Timeout = 10 * time.Second
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Engine{Client: direct, executor: executor, recorder: recorder, metrics: metricReader{strings.TrimRight(cfg.Host, "/"), &copyClient}}, nil
}

func newRecorder(mgr ctrl.Manager, component string) (record.EventRecorder, error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	broadcaster := record.NewBroadcasterWithCorrelatorOptions(record.CorrelatorOptions{BurstSize: eventBurst, QPS: eventQPS})
	watcher := broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events("")})
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		watcher.Stop()
		broadcaster.Shutdown()
		return nil
	})); err != nil {
		return nil, err
	}
	return k8s.NewDedupRecorder(broadcaster.NewRecorder(mgr.GetScheme(), core.EventSource{Component: component})), nil
}

// Avoid making the optional CRD a prerequisite for starting the manager.
// Direct reads and polling also work with namespace-limited permissions.
func (e *Engine) Watch(b *ctrl.Builder, watchHPA bool) *ctrl.Builder {
	if e == nil {
		return b
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if e.List(ctx, &api.DorisScaleTargetList{}, client.Limit(1)) == nil && e.List(ctx, &v2.HorizontalPodAutoscalerList{}, client.Limit(1)) == nil {
		b = b.Owns(&api.DorisScaleTarget{})
		if watchHPA {
			b = b.Owns(&v2.HorizontalPodAutoscaler{})
		}
	}
	return b
}

type Pool struct {
	client.Client
	Owner                 client.Object
	Group                 *dv1.ComputeGroup
	Policy                *api.Policy
	Status                *api.PoolStatus
	STS                   *app.StatefulSet
	Pods                  map[string]*core.Pod
	Selector              labels.Selector
	Last                  *mysql.Backend
	CloudID, RetainedHash string
	CheckShrink           func() error
	Save                  func(context.Context) error
	engine                *Engine
	now                   time.Time
	declared              int32
	legacy                bool
	workload              string
	// removed says that the component is not in the cluster definition any more.
	removed bool
	// parent is the reason and message of the parent's Reconciled=False
	// condition, if it concerns this pool. The pool quotes it while it waits
	// for the cluster controller. parentWaiting marks a normal wait of the
	// cluster controller.
	parent        string
	parentWaiting bool
	// parentReason and parentMessage are the reason and message of the
	// parent's Reconciled=False condition.
	parentReason, parentMessage string
	// storageBlocked is the VolumeExpansion=ExpansionBlocked message of the
	// parent when it names this pool's StatefulSet: the cluster controller
	// refuses to create members of it until the storage change is resolved.
	storageBlocked string
	// memoKey identifies the pool in the engine's short-lived memo.
	memoKey string
	// unready says why the cluster is not ready for a step of this pool, for
	// example an older generation, a running PVC permission migration or an
	// FE rollout. What other pools wait for does not concern it.
	unready string
	// hpaWait says why the HPA recommendation cannot be used yet, quoting the
	// HPA's own conditions where it reports them.
	hpaWait string
}

func (p *Pool) timestamp() *metav1.Time {
	t := metav1.NewTime(p.now.UTC().Truncate(time.Second))
	return &t
}
func (p *Pool) Block(reason string, err error) {
	p.Status.Phase = "Blocked"
	p.Status.Reason = reason
	p.Status.Message = err.Error()
}
func (p *Pool) Stage(stage string) {
	a := p.Status.Action
	if a.Stage != stage {
		a.LastProgress = *p.timestamp()
		a.Stage = stage
	}
	p.Status.Phase = stage
}

func Find(s *api.Status, key string) *api.PoolStatus {
	if s != nil {
		for i := range s.Pools {
			if s.Pools[i].Key == key {
				return &s.Pools[i]
			}
		}
	}
	return nil
}

// Effective is applied to the working copy only. A scale-in never passes its
// lower target to normal rendering until the executor has committed the patch.
func Effective(s *api.Status, key string, declared *int32) *int32 {
	p := Find(s, key)
	if p == nil || p.CommittedReplicas == 0 {
		return declared
	}
	if a := p.Action; a != nil && a.To > a.From && a.Stage == "Adding" {
		return ptr.To(a.To)
	}
	return ptr.To(p.CommittedReplicas)
}

func pools(owner client.Object) (**api.Status, map[string]*Pool) {
	all := map[string]*Pool{}
	var status **api.Status
	var conditions []metav1.Condition
	switch c := owner.(type) {
	case *v1.DorisCluster:
		status = &c.Status.Elasticity
		conditions = c.Status.Conditions
		if cn := c.Spec.CnSpec; cn != nil {
			all["cn"] = &Pool{Policy: cn.Elasticity, declared: ptr.Deref(cn.Replicas, 0), legacy: cn.AutoScalingPolicy != nil, workload: v1.GenerateComponentStatefulSetName(c, v1.Component_CN)}
		}
	case *dv1.DorisDisaggregatedCluster:
		status = &c.Status.Elasticity
		conditions = c.Status.Conditions
		for i := range c.Spec.ComputeGroups {
			g := &c.Spec.ComputeGroups[i]
			all["cg/"+g.UniqueId] = &Pool{Group: g, Policy: g.Elasticity, declared: ptr.Deref(g.Replicas, 0), workload: c.GetCGStatefulsetName(g)}
		}
	}
	reconciled := meta.FindStatusCondition(conditions, condition.Reconciled)
	storage := ""
	if v := meta.FindStatusCondition(conditions, condition.VolumeExpansion); v != nil && v.Status == metav1.ConditionFalse &&
		v.Reason == condition.ReasonExpansionBlocked && v.ObservedGeneration == owner.GetGeneration() {
		storage = v.Message
	}
	for key, p := range all {
		p.unready = clusterUnready(owner, conditions, key)
		if reconciled != nil && reconciled.Status == metav1.ConditionFalse && condition.Concerns(reconciled.Message, label(key)) {
			p.parent, p.parentWaiting = reconciled.Reason+": "+reconciled.Message, parentWaits[reconciled.Reason]
			p.parentReason, p.parentMessage = reconciled.Reason, reconciled.Message
		}
		if storage != "" && condition.NamesStatefulSet(storage, p.workload) {
			p.storageBlocked = storage
		}
		if p.Policy == nil && Find(*status, key) == nil {
			delete(all, key)
		}
	}
	if *status != nil {
		for _, s := range (*status).Pools {
			if all[s.Key] == nil {
				all[s.Key] = &Pool{removed: true, workload: workloadOf(owner, s.Key)}
			}
		}
	}
	return status, all
}

// workloadOf names the StatefulSet of a pool whose component is not in the
// cluster definition any more.
func workloadOf(owner client.Object, key string) string {
	switch c := owner.(type) {
	case *v1.DorisCluster:
		return v1.GenerateComponentStatefulSetName(c, v1.Component_CN)
	case *dv1.DorisDisaggregatedCluster:
		return c.GetCGStatefulsetName(&dv1.ComputeGroup{UniqueId: strings.TrimPrefix(key, "cg/")})
	}
	return ""
}

// label names the component of a pool as the conditions of the cluster do.
func label(key string) string {
	if id, ok := strings.CutPrefix(key, "cg/"); ok {
		return "spec.computeGroups[" + id + "]"
	}
	return "spec.cnSpec"
}

// clusterUnready says why the cluster is not ready for an elastic step of a pool,
// or returns "" when it is: the cluster controller reconciled the current
// generation without an error, no PVC permission migration is in progress, and
// the MS and FE of a DDC are ready. What only other components wait for does not
// count: their Pods and backends have no part in the step.
func clusterUnready(owner client.Object, conditions []metav1.Condition, key string) string {
	reconciled := meta.FindStatusCondition(conditions, condition.Reconciled)
	switch {
	case reconciled == nil:
		return "the cluster controller has not reported the Reconciled condition yet"
	case reconciled.ObservedGeneration != owner.GetGeneration():
		return fmt.Sprintf("the cluster controller has not reconciled generation %d yet", owner.GetGeneration())
	case reconciled.Status != metav1.ConditionTrue && condition.Concerns(reconciled.Message, label(key)):
		return fmt.Sprintf("the cluster controller reports %s: %s", reconciled.Reason, reconciled.Message)
	}
	if m := meta.FindStatusCondition(conditions, condition.VolumePermissionMigration); m != nil && m.Status == metav1.ConditionTrue && condition.Concerns(m.Message, label(key)) {
		return "a PVC permission migration is in progress: " + m.Message
	}
	if ddc, ok := owner.(*dv1.DorisDisaggregatedCluster); ok {
		switch {
		case ddc.Status.MetaServiceStatus.Phase != dv1.Ready:
			return "the meta service is not ready"
		case ddc.Status.FEStatus.Phase != dv1.Ready:
			return "the frontends are not ready"
		}
	}
	return ""
}

// Sync writes the elasticity sub-tree with a resourceVersion precondition.
// Component status retries preserve the latest persisted copy independently.
func (e *Engine) Sync(ctx context.Context, owner client.Object) (bool, error) {
	if e == nil || !owner.GetDeletionTimestamp().IsZero() {
		return false, nil
	}
	status, all := pools(owner)
	if len(all) == 0 {
		return false, nil
	}
	base := owner.DeepCopyObject().(client.Object)
	if err := e.Get(ctx, client.ObjectKeyFromObject(owner), base); err != nil {
		return true, err
	}
	if base.GetUID() != owner.GetUID() || base.GetResourceVersion() != owner.GetResourceVersion() {
		return true, errors.New("parent changed before elasticity reconciliation")
	}
	save := func(ctx context.Context) error {
		old, _ := pools(base)
		if reflect.DeepEqual(*old, *status) {
			return nil
		}
		next := owner.DeepCopyObject().(client.Object)
		if err := e.Status().Patch(ctx, next, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		owner.SetResourceVersion(next.GetResourceVersion())
		base = next
		return nil
	}
	previous := *status
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	updated := &api.Status{Pools: make([]api.PoolStatus, len(keys))}
	*status = updated
	now := time.Now()
	for i, key := range keys {
		s := &updated.Pools[i]
		if old := Find(previous, key); old != nil {
			old.DeepCopyInto(s)
		} else {
			s.Key = key
		}
		p := all[key]
		p.Status, p.Owner, p.Client, p.engine, p.now, p.Save = s, owner, e.Client, e, now, save
		p.memoKey = string(owner.GetUID()) + "/" + key
	}
	ordered := make([]*Pool, 0, len(keys))
	plans := map[*Pool]*api.Action{}
	for _, key := range keys {
		p := all[key]
		ordered = append(ordered, p)
		a, err := p.reconcile(ctx)
		if err != nil {
			p.fail(err)
		}
		if a == nil {
			if a := p.Status.Action; a != nil && p.Status.Phase != "Blocked" && p.now.Sub(a.LastProgress.Time) > 15*time.Minute {
				p.overdue()
			}
			p.Status.WaitingSince = nil
			continue
		}
		if p.Status.WaitingSince == nil {
			p.Status.WaitingSince = p.timestamp()
		}
		plans[p] = a
	}
	for _, p := range arbitrate(ordered, plans) {
		p.Status.Action = plans[p]
		p.Status.WaitingSince = nil
		p.Stage("Planned")
	}
	keep := updated.Pools[:0]
	for _, s := range updated.Pools {
		if s.Phase != "Released" {
			keep = append(keep, s)
		}
	}
	updated.Pools = keep
	if len(keep) == 0 {
		*status = nil
	}
	if err := save(ctx); err != nil {
		return true, err
	}
	for _, s := range keep {
		old := Find(previous, s.Key)
		if e.recorder != nil && (old == nil || old.Phase != s.Phase || old.Reason != s.Reason) {
			kind := core.EventTypeNormal
			if s.Phase == "Blocked" || s.Reason == "ProgressDeadlineExceeded" {
				kind = core.EventTypeWarning
			}
			e.recorder.Eventf(owner, kind, "Elasticity"+s.Phase, "%s", eventMessage(&s))
		}
	}
	return true, nil
}

// overdue reports a step without progress, and how to leave it.
func (p *Pool) overdue() {
	s, a := p.Status, p.Status.Action
	message := "No stage change for 15 minutes."
	if s.Message != "" {
		message += fmt.Sprintf(" Last wait: %s: %s.", s.Reason, strings.TrimSuffix(s.Message, "."))
	} else if s.Reason != "" {
		message += fmt.Sprintf(" Last wait: %s.", s.Reason)
	}
	message += " Check scheduling, registration, and database progress."
	if a.To > a.From || s.CommittedReplicas == a.To {
		message += " Mode Paused ends the step and keeps the count."
	}
	s.Reason, s.Message = "ProgressDeadlineExceeded", message
}

// eventMessage names the step or the cooldown, so that the parent's event
// recorder, which drops an identical event for ten minutes, keeps the events
// of every step.
func eventMessage(s *api.PoolStatus) string {
	parts := []string{s.Key}
	if a := s.Action; a != nil {
		parts = append(parts, fmt.Sprintf("step %d->%d", a.From, a.To))
		if !a.StartedAt.IsZero() {
			parts = append(parts, "started "+a.StartedAt.UTC().Format(time.RFC3339))
		}
	} else if s.Phase == "CoolingDown" && s.NextActionAt != nil {
		parts = append(parts, "until "+s.NextActionAt.UTC().Format(time.RFC3339))
	}
	for _, part := range []string{s.Reason, s.Message} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " ")
}

const targetCRD = "dorisscaletargets.autoscaling.doris.apache.org"

// parentWaits are the Reconciled reasons of the cluster controller's normal
// waits (condition.Wait). Any other False reason needs a change to the cluster.
var parentWaits = map[string]bool{
	condition.ReasonImageIdentityPending: true,
	condition.ReasonWaitFEAvailable:      true,
	condition.ReasonWaitBackendUpgrade:   true,
	condition.ReasonWaitFERollout:        true,
}

// fail reports a failed check. An expected wait keeps the phase and only
// records the reason. Anything else blocks the pool.
func (p *Pool) fail(err error) {
	if condition.Transient(err) {
		err = Wait("Retrying", err)
	}
	if w, ok := waiting(err); ok {
		p.wait(w)
		return
	}
	var b *blockErr
	if errors.As(err, &b) {
		p.Block(b.reason, b.err)
		return
	}
	reason := "SafetyCheckFailed"
	switch {
	case meta.IsNoMatchError(err):
		reason = "Unsupported"
		if strings.Contains(err.Error(), "DorisScaleTarget") {
			err = fmt.Errorf("the DorisScaleTarget API is not installed: apply the CRD %s of this Operator release (helm upgrade does not install CRDs). The pool continues once the CRD exists; restart the Operator afterwards so that it also watches the new objects (%w)", targetCRD, err)
		}
	case apierrors.IsForbidden(err):
		reason = "PermissionDenied"
	}
	p.Block(reason, err)
}

// retiring reports whether the pool takes a member out of Doris now. A step that
// needs help or makes no progress does not count, so that it cannot hold back
// the other pools for good.
func (p *Pool) retiring() bool {
	s, a := p.Status, p.Status.Action
	return a != nil && a.To < a.From && s.CommittedReplicas == a.From && s.Phase != "Blocked" && s.Reason != "ProgressDeadlineExceeded"
}

// arbitrate returns the pools whose plans start now. Every pool adds members on
// its own. Members leave a parent one at a time, so that a wrong signal cannot
// shrink every pool at once; the pool that has waited longest goes first. pools
// must be sorted by key.
func arbitrate(pools []*Pool, plans map[*Pool]*api.Action) []*Pool {
	var started []*Pool
	var first *Pool // The pool whose scale-in goes first.
	for _, p := range pools {
		if p.retiring() {
			first = p
		}
	}
	for _, p := range pools {
		switch a := plans[p]; {
		case a == nil:
		case a.To > a.From:
			started = append(started, p)
		case first == nil || plans[first] != nil && p.Status.WaitingSince.Before(first.Status.WaitingSince):
			first = p
		}
	}
	if plans[first] != nil {
		started = append(started, first)
	}
	for _, p := range pools {
		if a := plans[p]; a != nil && a.To < a.From && p != first {
			p.Status.Reason, p.Status.Message = "Queued", fmt.Sprintf("the scale-in of %s goes first", first.Status.Key)
		}
	}
	return started
}

func (p *Pool) reconcile(ctx context.Context) (*api.Action, error) {
	s := p.Status
	policy := p.Policy
	desired := mode(policy)
	managed := s.CommittedReplicas > 0
	s.ObservedGeneration = p.Owner.GetGeneration()
	s.Reason, s.Message = "", ""
	if p.legacy && policy != nil {
		p.Block("PolicyConflict", errors.New("autoScalingPolicy and elasticity are both set; remove one of them"))
		return nil, nil
	}
	st := &app.StatefulSet{}
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.Owner.GetNamespace(), Name: p.workload}, st); err != nil {
		if apierrors.IsNotFound(err) {
			s.Action = nil // No step survives the workload.
			if policy == nil {
				return nil, p.release(ctx)
			}
			// A new group or CN component, or somebody has deleted the workload.
			// The cluster controller has not created it yet. Quote its block if
			// it has one.
			if p.parent != "" && !p.parentWaiting {
				p.Block("WorkloadNotCreated", fmt.Errorf("StatefulSet %s does not exist and the cluster is not reconciled: %s", p.workload, p.parent))
				return nil, nil
			}
			wait := fmt.Errorf("waiting for StatefulSet %s to be created", p.workload)
			if p.parent != "" {
				wait = fmt.Errorf("%w; the cluster controller waits: %s", wait, p.parent)
			}
			return nil, Wait("WaitingForWorkload", wait)
		}
		return nil, err
	}
	p.STS = st
	if p.removed {
		// The cluster controller deletes the workload, maybe not at once.
		s.Action = nil
		return nil, p.release(ctx)
	}
	if st.Spec.Replicas == nil {
		return nil, errors.New("missing workload replicas")
	}
	n := *st.Spec.Replicas
	s.ObservedReplicas, s.ReadyReplicas = st.Status.Replicas, st.Status.ReadyReplicas
	marked := st.Annotations[Marker] != ""
	if marked && (!Matches(st, p.Owner, s.Key) || !managed) {
		return nil, errors.New("workload ownership marker disagrees with parent status")
	}
	if managed && s.WorkloadUID != st.UID {
		// Somebody has deleted the workload, and the cluster controller has
		// created it again with the same count.
		s.Action, s.WorkloadUID = nil, st.UID
	}
	if a := s.Action; a != nil && n != s.CommittedReplicas && n == a.To && st.Annotations[decommission] == "" &&
		(a.Stage == "Adding" || a.Stage == "Decommissioning" || a.Stage == "Withdrawing") {
		s.CommittedReplicas = n
		p.Stage("Verifying")
	}
	if a := s.Action; a != nil && desired != api.Auto && (a.To > a.From || a.Stage == "Planned" || a.Stage == "Withdrawing" || n == a.To) {
		// A new member needs nothing more from the Operator, so the count stays.
		// Only a scale-in that has begun must finish.
		p.endStep()
	}
	if s.Action == nil && (desired == "" || managed && desired == api.Observe) {
		return nil, p.release(ctx)
	}
	if managed && n != s.CommittedReplicas {
		return nil, fmt.Errorf("StatefulSet %s was changed from %d to %d replicas by hand. Set it back to %d", st.Name, s.CommittedReplicas, n, s.CommittedReplicas)
	}
	if managed && !marked {
		if err := k8s.ValidateResourceOwner(p.Owner, st); err != nil {
			return nil, err
		}
		if err := p.mark(ctx, true); err != nil {
			return nil, err
		}
	}
	if s.Action == nil && desired == api.Paused {
		return nil, p.pause(ctx, n)
	}
	if err := p.readPods(ctx); err != nil {
		return nil, err
	}
	if s.Action != nil && s.Action.Stage != "Planned" {
		return nil, p.resume(ctx)
	}
	if s.Action != nil {
		// Until an intent is submitted, any failed precondition cancels the plan.
		defer func() {
			if s.Action != nil && s.Action.Stage == "Planned" {
				s.Action = nil
			}
		}()
	}
	if err := Validate(policy, s.Key, p.Owner.GetName(), s.ComputeGroupID); err != nil {
		return nil, err
	}
	if s.Mode != "" && desired != s.Mode {
		done, err := p.remove(ctx, true)
		if err != nil {
			return nil, err
		}
		if !done {
			// The phase of the old mode, for example Blocked, no longer applies.
			s.Phase = "SwitchingMode"
			s.Message = fmt.Sprintf("switching from %s to %s: waiting until the HPA and scale target of %s are removed", s.Mode, desired, s.Mode)
			return nil, nil
		}
		s.RecommendedReplicas = 0
		s.LastSample = nil
	}
	s.Mode = desired
	s.ReleaseReady = false
	if managed && p.declared != s.DeclaredReplicas {
		p.Block("ManualReplicaConflict", fmt.Errorf("replicas was changed from %d to %d, but in mode Auto the HPA sets the count between minReplicas and maxReplicas. Set replicas back to %d. To set the count by hand, remove elasticity",
			s.DeclaredReplicas, p.declared, s.DeclaredReplicas))
		return nil, nil
	}
	if st.Annotations[decommission] != "" {
		return nil, errors.New("another decommission is active")
	}
	if !p.stable() {
		s.Phase = "WaitingForPods"
		s.Message = p.waitForPods(ctx)
		var err error
		// Paused has removed the HPA of a managed pool. Without a new one, a member
		// that cannot start would hold the pool for good.
		if s.HPAName != "" || managed {
			var recommended bool
			if recommended, err = p.syncTarget(ctx); err == nil && managed {
				err = p.withdraw(ctx, recommended)
			}
		}
		// A rollout or restart changes what the members serve. The next
		// step needs samples taken after the workload has settled.
		if settle := metav1.NewTime(p.now.Add(2 * Poll).UTC().Truncate(time.Second)); s.SampleAfter == nil || s.SampleAfter.Before(&settle) {
			s.SampleAfter = &settle
		}
		return nil, err
	}
	if !managed && (n != p.declared || n < policy.MinReplicas || n > policy.MaxReplicas) {
		return nil, fmt.Errorf("Auto can take over only a pool whose live count equals replicas and lies between minReplicas and maxReplicas: live %d, replicas %d, minReplicas %d, maxReplicas %d",
			n, p.declared, policy.MinReplicas, policy.MaxReplicas)
	}
	if err := p.engine.executor.Inspect(ctx, p); err != nil {
		p.refreshRecommendation(ctx)
		return nil, err
	}
	if err := Validate(policy, s.Key, p.Owner.GetName(), s.ComputeGroupID); err != nil {
		return nil, err
	}
	if err := p.checkSources(ctx); err != nil {
		return nil, err
	}
	ready, err := p.syncTarget(ctx)
	if err != nil {
		return nil, err
	}
	hash := Digest(policy)
	if hash != s.PolicyHash {
		s.PolicyHash = hash
		s.SampleAfter = p.timestamp()
		ready = false
		if p.hpaWait == "" {
			p.hpaWait = "the policy changed; the next step needs samples taken under the new policy"
		}
	}
	if desired == api.Auto && !managed {
		if p.unready != "" || s.HPAName == "" {
			s.Phase = "WaitingForCluster"
			if p.unready != "" {
				s.Message = "waiting for the cluster: " + p.unready
			}
			return nil, nil
		}
		s.Phase = "TakingOver"
		s.WorkloadUID, s.DeclaredReplicas, s.CommittedReplicas = st.UID, n, n
		return nil, nil
	}
	s.Phase = "Stable"
	if desired == api.Observe {
		s.Phase = "Observing"
	}
	if !ready {
		s.Reason, s.Message = "WaitingForHPA", p.hpaWait
		return nil, nil
	}
	to := step(policy, n, s.RecommendedReplicas)
	if s.NextActionAt != nil && p.now.Before(s.NextActionAt.Time) {
		s.Phase = "CoolingDown"
		return nil, nil
	}
	if to == n {
		switch {
		case n > policy.MaxReplicas && !scaleInAllowed(policy):
			s.Message = fmt.Sprintf("%d replicas exceed maxReplicas %d, but scale-in is disabled (%s), so the pool stays at %d", n, policy.MaxReplicas, scaleInOff(policy), n)
		case s.RecommendedReplicas < n && n > policy.MinReplicas && !scaleInAllowed(policy):
			s.Message = fmt.Sprintf("the HPA recommends %s, but scale-in is disabled (%s), so the pool stays at %d", replicaCount(s.RecommendedReplicas), scaleInOff(policy), n)
		case s.RecommendedReplicas > n && n < policy.MaxReplicas:
			s.Message = fmt.Sprintf("the HPA recommends %s, but behavior.scaleUp.selectPolicy is Disabled, so the pool stays at %d", replicaCount(s.RecommendedReplicas), n)
		}
		return nil, nil
	}
	if p.unready != "" {
		s.Reason, s.Message = "WaitingForCluster", "waiting for the cluster: "+p.unready
		return nil, nil
	}
	if to > n {
		// The cluster controller refuses to create members of this workload
		// while a storage change is unresolved. A step would only wait in
		// Adding.
		if refusal := p.storageRefusal(); refusal != "" {
			s.Reason, s.Message = "WaitingForCluster", fmt.Sprintf("the HPA recommends %s, but %s", replicaCount(s.RecommendedReplicas), refusal)
			return nil, nil
		}
	}
	if err := p.verifyMetrics(ctx, to); err != nil {
		w, ok := waiting(err)
		if !ok {
			p.Block("WaitingForMetrics", err)
			return nil, nil
		}
		// The HPA and the Operator read the metrics at different times. The HPA
		// also keeps a recommendation during its stabilization window, under a
		// rate policy, or while the load is within its tolerance.
		s.Reason, s.Message = w.reason, fmt.Sprintf("the HPA recommends %s, but %s, so the pool stays at %d for now", replicaCount(s.RecommendedReplicas), w.Error(), n)
		return nil, nil
	}
	if desired == api.Observe {
		s.Message = fmt.Sprintf("would scale from %d to %d", n, to)
		return nil, nil
	}
	// The HPA reads the live count from the target status. Prove that the
	// Operator can still write it before a step changes that count.
	if err := p.canWriteTargetStatus(ctx); err != nil {
		return nil, err
	}
	a := &api.Action{From: n, To: to, Ordinal: min(n, to), StartedAt: *p.timestamp(), LastProgress: *p.timestamp(), Cooldown: metav1.Duration{Duration: cooldown(policy, s.Key)}}
	a.ID = Digest([]any{p.identity(), p.Owner.GetResourceVersion(), n, to})[:20]
	if to < n {
		if p.CheckShrink == nil || p.Last == nil {
			return nil, errors.New("no safe retirement protocol available")
		}
		if err := p.CheckShrink(); err != nil {
			return nil, err
		}
		pod := p.Pod(to)
		a.PodUID, a.ContainerID = pod.UID, p.ContainerID(pod)
		a.BackendID, a.Endpoint, a.CloudUniqueID, a.RetainedHash = p.Last.BackendID, Endpoint(p.Last), p.CloudID, p.RetainedHash
	}
	if old := s.Action; old != nil {
		if old.To != to || old.From != n || old.PodUID != a.PodUID || old.ContainerID != a.ContainerID || old.BackendID != a.BackendID || old.Endpoint != a.Endpoint || old.CloudUniqueID != a.CloudUniqueID || old.RetainedHash != a.RetainedHash {
			return nil, Wait("Retrying", errors.New("a member changed while the step was planned"))
		}
		if to > n {
			p.Stage("Adding")
		} else {
			p.Stage("Draining")
		}
		return nil, nil
	}
	return a, nil
}

// storageRefusal says why the cluster controller would refuse a new member of
// this pool, or returns an empty string.
func (p *Pool) storageRefusal() string {
	if p.storageBlocked != "" {
		return fmt.Sprintf("the cluster controller does not create members of %s until its storage change is resolved (VolumeExpansion %s: %s)", p.workload, condition.ReasonExpansionBlocked, p.storageBlocked)
	}
	if p.engine != nil {
		if refusal := p.engine.refused(p.memoKey, p.now); refusal != "" {
			return refusal
		}
	}
	return ""
}

// cancelRefusedStep ends a scale-out that the cluster controller refused
// before it raised the StatefulSet count.
func (p *Pool) cancelRefusedStep() {
	s, a := p.Status, p.Status.Action
	why := fmt.Sprintf("the cluster controller refused to create members of %s (%s), so step %d->%d ended before any member was added", p.workload, p.parent, a.From, a.To)
	if p.engine != nil {
		p.engine.refuse(p.memoKey, why, p.now)
		if p.engine.recorder != nil {
			p.engine.recorder.Eventf(p.Owner, core.EventTypeWarning, "ElasticityStepRefused", "%s step %d->%d started %s: %s",
				s.Key, a.From, a.To, a.StartedAt.UTC().Format(time.RFC3339), why)
		}
	}
	s.Action = nil
	s.Phase = "Stable"
	s.Reason, s.Message = "WaitingForCluster", why
}

// NoteRestart starts the search for an idle backend again if the container of
// the member that leaves is a new one. Its counters start again too.
func (p *Pool) NoteRestart() {
	a := p.Status.Action
	pod := p.Pod(a.Ordinal)
	if pod == nil {
		return
	}
	if id := p.ContainerID(pod); id != "" && (id != a.ContainerID || pod.UID != a.PodUID) {
		a.PodUID, a.ContainerID = pod.UID, id
		a.IdleSince, a.Heartbeat, a.LoadRequests, a.TrafficAt = nil, "", nil, nil
	}
}

// Cancel ends a scale-in that Doris has not begun, or whose backend has joined
// again. The count stays.
func (p *Pool) Cancel(why string) {
	p.Status.Action = nil
	p.Status.Phase = "Cancelled"
	p.Status.Message = why
}

// endStep ends the step of a pool that leaves Auto. The count stays.
func (p *Pool) endStep() {
	s, a := p.Status, p.Status.Action
	if p.engine != nil && p.engine.recorder != nil {
		p.engine.recorder.Eventf(p.Owner, core.EventTypeNormal, "ElasticityStepEnded", "%s step %d->%d started %s ended with %s, because the mode is not %s any more",
			s.Key, a.From, a.To, a.StartedAt.UTC().Format(time.RFC3339), replicaCount(*p.STS.Spec.Replicas), api.Auto)
	}
	s.Action = nil
}

// pause removes the HPA and keeps the count. It does not wait for the members.
func (p *Pool) pause(ctx context.Context, n int32) error {
	s := p.Status
	managed := s.CommittedReplicas > 0
	// Nothing was taken over in an unmanaged pool, so there is nothing to pause.
	// It stays unmanaged: no target, no HPA, no step.
	done, err := p.remove(ctx, !managed)
	if err != nil {
		return err
	}
	s.Mode, s.ReleaseReady, s.RecommendedReplicas, s.LastSample = api.Paused, false, 0, nil
	s.Phase = "Pausing"
	if !managed {
		s.Reason, s.Message = "NotManaged", "the pool was never taken over; the Operator does not manage it while Paused"
	}
	if !done {
		return nil
	}
	s.Phase = api.Paused
	if managed {
		s.ReleaseReady = p.declared == n
		if s.ReleaseReady {
			s.DeclaredReplicas = n
		}
	}
	return nil
}

// release gives the count back to the cluster definition.
func (p *Pool) release(ctx context.Context) error {
	p.Status.Phase = "Releasing"
	done, err := p.remove(ctx, true)
	if !done || err != nil {
		return err
	}
	if p.STS != nil && p.STS.Annotations[Marker] == p.identity() {
		if err := p.Save(ctx); err != nil {
			return err
		}
		if err := p.mark(ctx, false); err != nil {
			return err
		}
	}
	p.Status.Phase = "Released"
	return nil
}

// withdraw takes back the last member while its container has never started, if
// the HPA wants fewer members and the policy allows that. Doris does not know
// such a member, so nothing has to leave it. The plan is saved first.
func (p *Pool) withdraw(ctx context.Context, recommended bool) error {
	s, a, n := p.Status, p.Status.Action, *p.STS.Spec.Replicas
	last := p.Pod(n - 1)
	ok := recommended && step(p.Policy, n, s.RecommendedReplicas) < n && last != nil && !started(last, s.Key)
	if ok {
		known, err := p.engine.executor.Registered(ctx, p, n-1)
		if err != nil {
			return err
		}
		ok = !known
	}
	planned := a != nil && a.Stage == "Withdrawing"
	switch {
	case !ok && planned:
		p.Cancel(fmt.Sprintf("Pod %s-%d has started, or the HPA wants it again", p.STS.Name, n-1))
		return nil
	case !ok:
		return nil
	case !planned:
		s.Action = &api.Action{From: n, To: n - 1, Ordinal: n - 1, StartedAt: *p.timestamp(), Cooldown: metav1.Duration{Duration: cooldown(p.Policy, s.Key)}}
		s.Action.ID = Digest([]any{p.identity(), p.Owner.GetResourceVersion(), n, n - 1})[:20]
		p.Stage("Withdrawing")
		return nil
	}
	if err := p.Guard(ctx); err != nil {
		return err
	}
	before := p.STS.DeepCopy()
	p.STS.Spec.Replicas = &a.To
	return p.Client.Patch(ctx, p.STS, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// started reports whether the main container of a Pod runs or has run.
func started(pod *core.Pod, key string) bool {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == mainContainer(key) {
			return c.State.Waiting == nil || c.LastTerminationState.Terminated != nil || c.RestartCount > 0
		}
	}
	return false
}

func (p *Pool) resume(ctx context.Context) error {
	s, a := p.Status, p.Status.Action
	n := *p.STS.Spec.Replicas
	if a.From < 1 || a.To < 1 || a.Ordinal != min(a.From, a.To) || max(a.From, a.To)-a.Ordinal != 1 || a.ID == "" || n != a.From && n != a.To {
		return errors.New("invalid persisted step")
	}
	p.Stage(a.Stage)
	recommended := false
	if mode(p.Policy) == api.Auto {
		err := Validate(p.Policy, s.Key, p.Owner.GetName(), s.ComputeGroupID)
		if err == nil {
			recommended, err = p.syncTarget(ctx)
		}
		if err != nil {
			recommended, p.hpaWait = false, err.Error()
		}
	} else {
		_, _ = p.remove(ctx, false)
	}
	if n == a.From && a.To < a.From && a.Stage != "Withdrawing" {
		refusal := ""
		if a.Stage == "Draining" || a.Stage == "Disabling" || a.Stage == "WaitingForDrain" {
			refusal = p.refusal(ctx, recommended)
		}
		return p.engine.executor.Advance(ctx, p, refusal)
	}
	if !p.stable() {
		a.StableSince = nil
		s.Reason = "WaitingForPods"
		s.Message = p.waitForPods(ctx)
		return p.withdraw(ctx, recommended)
	}
	if a.Stage == "Withdrawing" {
		return p.withdraw(ctx, false) // The member has started.
	}
	if n == a.From {
		if p.parentReason == condition.ReasonExpansionBlocked && condition.NamesStatefulSet(p.parentMessage, p.workload) {
			// The cluster controller refuses to create the member, so no
			// member was added. End the step.
			p.cancelRefusedStep()
			return nil
		}
		// The cluster controller applies the new count.
		s.Reason = "WaitingForWorkload"
		if p.parent != "" {
			s.Message = "waiting for the cluster controller: " + p.parent
		}
		return nil
	}
	if err := p.engine.executor.Inspect(ctx, p); err != nil {
		return err
	}
	if s.Action.Stage != "Completed" {
		return nil
	}
	end := metav1.NewTime(p.now.Add(a.Cooldown.Duration).Truncate(time.Second))
	s.NextActionAt = &end
	s.SampleAfter = p.timestamp()
	s.Action = nil
	s.Phase = "CoolingDown"
	return nil
}

// refusal says why a scale-in that Doris has not begun must not go on, or
// returns "".
func (p *Pool) refusal(ctx context.Context, recommended bool) string {
	s, a := p.Status, p.Status.Action
	switch {
	case mode(p.Policy) != api.Auto:
		return "the mode is not " + api.Auto + " any more"
	case !recommended && p.hpaWait != "":
		return p.hpaWait
	case !recommended || step(p.Policy, a.From, s.RecommendedReplicas) != a.To:
		return fmt.Sprintf("the HPA does not recommend %s any more", replicaCount(a.To))
	case p.unready != "":
		return p.unready
	case p.declared != s.DeclaredReplicas:
		return "replicas was changed"
	case !p.stable():
		return p.waitForPods(ctx)
	}
	if err := p.verifyMetrics(ctx, a.To); err != nil {
		return err.Error()
	}
	return ""
}
