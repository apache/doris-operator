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
// Inspect validates membership and verifies a committed step. Advance resumes
// an existing retirement intent.
type Executor interface {
	Inspect(context.Context, *Pool) error
	Advance(context.Context, *Pool, bool) error
}

type Engine struct {
	client.Client
	executor Executor
	metrics  metricReader
	recorder record.EventRecorder
	// memo keeps short-lived observations of a pool between passes: since when
	// fresh samples disagree with the HPA, when the cluster controller last
	// refused a scale-out, and the last check of the warmup list. A restart
	// forgets them, which only delays a decision.
	mu   sync.Mutex
	memo map[string]*poolMemo
}

type poolMemo struct {
	used          time.Time
	disagreeSince time.Time
	disagreeFor   int32
	refusedAt     time.Time
	refusal       string
	tablesHash    string
	tablesAt      time.Time
	tablesProblem string
}

// hpaGrace covers the HPA sync period (15 seconds) three times. Until then a
// recommendation that fresh samples do not support may still get the HPA's
// stabilization or rate-limit condition.
const hpaGrace = 45 * time.Second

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

// disagreement returns since when fresh samples have not supported the HPA's
// recommendation of rec replicas.
func (e *Engine) disagreement(key string, rec int32, now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.memoFor(key, now)
	if m.disagreeSince.IsZero() || m.disagreeFor != rec {
		m.disagreeSince, m.disagreeFor = now, rec
	}
	return m.disagreeSince
}

func (e *Engine) agree(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.memo[key]; m != nil {
		m.disagreeSince = time.Time{}
	}
}

func (e *Engine) refuse(key, why string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.memoFor(key, now)
	m.refusedAt, m.refusal = now, why
}

// checkedTables returns the result of the last check of the warmup list with
// this hash, while it is recent.
func (e *Engine) checkedTables(key, hash string, now time.Time) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.memo[key]; m != nil && m.tablesHash == hash && now.Sub(m.tablesAt) < tablesRecheck {
		return m.tablesProblem, true
	}
	return "", false
}

func (e *Engine) rememberTables(key, hash, problem string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.memoFor(key, now)
	m.tablesHash, m.tablesAt, m.tablesProblem = hash, now, problem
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
	legacy, healthy       bool
	workload              string
	// parent is the reason and message of the parent's Reconciled=False
	// condition. The pool quotes it while it waits for the cluster controller.
	// parentWaiting marks a normal wait of the cluster controller.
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
	// warmupProblem names an entry of the Explicit warmup list that FE does
	// not have. The pool adds no member until the list is corrected.
	warmupProblem string
	// unready says why the cluster is not healthy, for example an older
	// generation, a running PVC permission migration or an unfinished DDC
	// rollout. The pool quotes it while it waits for the cluster.
	unready string
	// hpaWait says why the HPA recommendation cannot be used yet, quoting the
	// HPA's own conditions where it reports them.
	hpaWait string
	// lastMessage is the status message of the previous pass, which this pass
	// clears before it decides again.
	lastMessage string
	// upPending marks a pool that is cooling down or waiting for fresh samples
	// while its recommendation is still above the live count. Other pools'
	// scale-ins wait behind it.
	upPending bool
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
	unready := clusterUnready(owner, conditions)
	healthy := unready == ""
	reconciled := meta.FindStatusCondition(conditions, condition.Reconciled)
	parent, parentWaiting, parentReason, parentMessage := "", false, "", ""
	if reconciled != nil && reconciled.Status == metav1.ConditionFalse {
		parent, parentWaiting = reconciled.Reason+": "+reconciled.Message, parentWaits[reconciled.Reason]
		parentReason, parentMessage = reconciled.Reason, reconciled.Message
	}
	storage := ""
	if v := meta.FindStatusCondition(conditions, condition.VolumeExpansion); v != nil && v.Status == metav1.ConditionFalse &&
		v.Reason == condition.ReasonExpansionBlocked && v.ObservedGeneration == owner.GetGeneration() {
		storage = v.Message
	}
	for key, p := range all {
		p.healthy, p.unready = healthy, unready
		p.parent, p.parentWaiting, p.parentReason, p.parentMessage = parent, parentWaiting, parentReason, parentMessage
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
				all[s.Key] = &Pool{}
			}
		}
	}
	return status, all
}

// memberLists names where a DBA finds the members of the pool: SHOW BACKENDS,
// and for a compute group also the node list of the meta service.
func (p *Pool) memberLists() string {
	if p.Group == nil {
		return "SHOW BACKENDS"
	}
	return "SHOW BACKENDS and the MS node list"
}

// clusterUnready says why the cluster is not ready for an elastic step, or
// returns "" when it is: the cluster controller reconciled the current
// generation without an error, no PVC permission migration is in progress,
// and the rollout of a DDC is complete.
func clusterUnready(owner client.Object, conditions []metav1.Condition) string {
	reconciled := meta.FindStatusCondition(conditions, condition.Reconciled)
	switch {
	case reconciled == nil:
		return "the cluster controller has not reported the Reconciled condition yet"
	case reconciled.ObservedGeneration != owner.GetGeneration():
		return fmt.Sprintf("the cluster controller has not reconciled generation %d yet", owner.GetGeneration())
	case reconciled.Status != metav1.ConditionTrue:
		return fmt.Sprintf("the cluster controller reports %s: %s", reconciled.Reason, reconciled.Message)
	}
	if m := meta.FindStatusCondition(conditions, condition.VolumePermissionMigration); m != nil && m.Status == metav1.ConditionTrue {
		return "a PVC permission migration is in progress: " + m.Message
	}
	if _, ok := owner.(*dv1.DorisDisaggregatedCluster); ok {
		if r := meta.FindStatusCondition(conditions, condition.RolloutComplete); r == nil || r.Status != metav1.ConditionTrue {
			if r == nil || r.Message == "" {
				return "the rollout of the cluster is not complete"
			}
			return "the rollout of the cluster is not complete: " + r.Message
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
	busy := false
	now := time.Now()
	for i, key := range keys {
		s := &updated.Pools[i]
		if old := Find(previous, key); old != nil {
			old.DeepCopyInto(s)
		} else {
			s.Key = key
		}
		if s.Action != nil {
			busy = true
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
				last := ""
				if p.Status.Reason != "" {
					last = fmt.Sprintf(" Last wait: %s: %s.", p.Status.Reason, p.Status.Message)
				}
				p.Status.Reason = "ProgressDeadlineExceeded"
				p.Status.Message = "No stage change for 15 minutes." + last + " Check scheduling, registration, and database progress."
			}
			p.Status.WaitingSince = nil
			continue
		}
		if p.Status.WaitingSince == nil {
			p.Status.WaitingSince = p.timestamp()
		}
		plans[p] = a
	}
	if winner := arbitrate(busy, ordered, plans); winner != nil {
		winner.Status.Action = plans[winner]
		winner.Status.WaitingSince = nil
		winner.Stage("Planned")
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

// arbitrate approves at most one plan per parent. Nothing starts while a pool
// of the parent has an action. A scale-out goes before a scale-in. A pool that
// cools down or waits for fresh samples while its recommendation is still
// above its live count also keeps the scale-ins of other pools waiting, so a
// step that just finished does not hand the next turn to a queued scale-in.
// Among the rest, the pool that has waited longest goes first. pools must be
// sorted by key.
func arbitrate(busy bool, pools []*Pool, plans map[*Pool]*api.Action) *Pool {
	up := ""
	for _, p := range pools {
		if a := plans[p]; up == "" && (p.upPending || a != nil && a.To > a.From) {
			up = p.Status.Key
		}
	}
	var winner *Pool
	for _, p := range pools {
		a := plans[p]
		if a == nil {
			continue
		}
		if busy {
			p.Status.Reason, p.Status.Message = "Queued", "waiting for the step in progress in this cluster"
			continue
		}
		if a.To < a.From && up != "" && up != p.Status.Key {
			p.Status.Reason, p.Status.Message = "Queued", fmt.Sprintf("a scale-out of %s goes first", up)
			continue
		}
		if winner == nil {
			winner = p
			continue
		}
		w := plans[winner]
		if a.To > a.From && w.To < w.From || (a.To > a.From) == (w.To > w.From) && p.Status.WaitingSince.Before(winner.Status.WaitingSince) {
			winner.Status.Reason, winner.Status.Message = "Queued", fmt.Sprintf("%s goes first", p.Status.Key)
			winner = p
			continue
		}
		p.Status.Reason, p.Status.Message = "Queued", fmt.Sprintf("%s goes first", winner.Status.Key)
	}
	return winner
}

func (p *Pool) reconcile(ctx context.Context) (*api.Action, error) {
	s := p.Status
	policy := p.Policy
	desired := mode(policy)
	managed := s.CommittedReplicas > 0
	s.ObservedGeneration = p.Owner.GetGeneration()
	p.lastMessage = s.Message
	s.Reason, s.Message = "", ""
	if p.workload == "" {
		if managed {
			_, _ = p.remove(ctx, false)
			p.Block("ReleaseBlocked", errors.New("restore the pool, pause and align replicas before removal"))
			return nil, nil
		}
		return nil, p.release(ctx)
	}
	st := &app.StatefulSet{}
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.Owner.GetNamespace(), Name: p.workload}, st); err != nil {
		if apierrors.IsNotFound(err) && !managed {
			if policy == nil {
				return nil, p.release(ctx)
			}
			// A new group or CN component: the cluster controller has not
			// created the workload yet. Quote its block if it has one.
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
		return nil, errors.New("StatefulSet identity changed")
	}
	if managed && !marked {
		if s.Phase == "Releasing" && s.Action == nil && s.ReleaseReady && n == s.CommittedReplicas && p.declared == n && (desired == "" || desired == api.Observe) {
			s.Phase = "Released"
			return nil, nil
		}
		if s.Phase != "TakingOver" || s.Action != nil || n != s.CommittedReplicas {
			return nil, errors.New("missing ownership marker")
		}
		if err := p.mark(ctx, true); err != nil {
			return nil, err
		}
	}
	if managed && n != s.CommittedReplicas {
		if a := s.Action; a == nil || a.To != n || (a.To > a.From && a.Stage != "Adding") || (a.To < a.From && a.Stage != "Decommissioning") || st.Annotations[decommission] != "" {
			return nil, errors.New("workload count changed outside the approved step")
		}
		s.CommittedReplicas = n
		p.Stage("Verifying")
	}
	if a := s.Action; a != nil && a.Stage == "Planned" && (desired != api.Auto || p.legacy) {
		s.Action = nil
	}
	if s.Action == nil && (desired == "" || managed && desired == api.Observe || p.legacy) {
		if managed && (s.Mode != api.Paused || !s.ReleaseReady || p.declared != n || p.legacy || st.Annotations[decommission] != "" || st.Annotations[graceful] != "") {
			_, _ = p.remove(ctx, false)
			p.Block("ReleaseBlocked", errors.New("pause and align declared, committed and live replicas before releasing"))
			return nil, nil
		}
		if p.legacy && policy != nil {
			p.Block("PolicyConflict", errors.New("remove autoScalingPolicy before enabling elasticity"))
			return nil, nil
		}
		if managed {
			if err := p.readPods(ctx); err != nil {
				return nil, err
			}
			if !p.stable() {
				return nil, Wait("WaitingForPods", errors.New("waiting for stable workload before release: "+p.waitForPods(ctx)))
			}
		}
		return nil, p.release(ctx)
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
	if desired == api.Paused {
		if !managed {
			// Nothing was taken over, so there is nothing to pause. Paused
			// keeps the pool unmanaged: no target, no HPA, no step.
			done, err := p.remove(ctx, true)
			if err != nil {
				return nil, err
			}
			s.Mode, s.ReleaseReady, s.RecommendedReplicas, s.LastSample = api.Paused, false, 0, nil
			s.Phase, s.Reason = "Pausing", "NotManaged"
			if done {
				s.Phase = api.Paused
			}
			s.Message = "the pool was never taken over; the Operator does not manage it while Paused"
			return nil, nil
		}
		s.Mode = api.Paused
		s.ReleaseReady = false
		done, err := p.remove(ctx, false)
		if err != nil {
			return nil, err
		}
		s.Phase = "Pausing"
		if done && p.stable() && st.Annotations[decommission] == "" {
			s.Phase = api.Paused
			s.ReleaseReady = p.declared == n && !p.legacy
			if s.ReleaseReady {
				s.DeclaredReplicas = n
			}
		}
		return nil, nil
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
		p.Block("ManualReplicaConflict", errors.New("replicas changed during Auto management"))
		return nil, nil
	}
	if st.Annotations[decommission] != "" {
		return nil, errors.New("another decommission is active")
	}
	if !p.stable() {
		s.Phase = "WaitingForPods"
		s.Message = p.waitForPods(ctx)
		var err error
		if s.HPAName != "" {
			_, err = p.syncTarget(ctx)
		}
		// A rollout or restart changes what the members serve. The next
		// step needs samples taken after the workload has settled.
		if settle := metav1.NewTime(p.now.Add(2 * Poll).UTC().Truncate(time.Second)); s.SampleAfter == nil || s.SampleAfter.Before(&settle) {
			s.SampleAfter = &settle
		}
		return nil, err
	}
	if !managed && (n != p.declared || n < policy.MinReplicas || n > policy.MaxReplicas) {
		return nil, errors.New("initial live replicas must match declared replicas and policy bounds")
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
		if !p.healthy || s.HPAName == "" {
			s.Phase = "WaitingForCluster"
			if !p.healthy {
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
		p.upPending = to > n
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
	if !p.healthy {
		s.Reason, s.Message = "WaitingForCluster", "waiting for the cluster: "+p.unready
		return nil, nil
	}
	if to > n && p.warmupProblem != "" {
		p.Block("WarmupFailed", fmt.Errorf("%s, checked before step %d->%d. The pool adds no member until warmup.tables is corrected", p.warmupProblem, n, to))
		return nil, nil
	}
	if to > n {
		// The cluster controller refuses to create members of this workload
		// while a storage change is unresolved. A step would only wait in
		// Adding and keep every other pool of the parent from acting.
		if refusal := p.storageRefusal(); refusal != "" {
			s.Reason, s.Message = "WaitingForCluster", fmt.Sprintf("the HPA recommends %s, but %s", replicaCount(s.RecommendedReplicas), refusal)
			return nil, nil
		}
	}
	if err := p.verifyMetrics(ctx, to); err != nil {
		if w, ok := waiting(err); ok {
			s.Reason, s.Message = w.reason, w.err.Error()
			p.upPending = to > n
			return nil, nil
		}
		var unsupported unsupportedStep
		if errors.As(err, &unsupported) {
			if held := p.hpaHolds(ctx); held != "" {
				s.Reason = "WaitingForMetrics"
				s.Message = fmt.Sprintf("the HPA still recommends %s (%s); %s, so the pool stays at %d until the HPA recommends again",
					replicaCount(s.RecommendedReplicas), held, unsupported, n)
				p.upPending = to > n
				return nil, nil
			}
			// Right after the demand changes, the HPA may not have synced the
			// stabilization or rate-limit condition that explains its
			// recommendation. Give it a few sync periods before blocking.
			if since := p.engine.disagreement(p.memoKey, s.RecommendedReplicas, p.now); p.now.Sub(since) < hpaGrace {
				s.Reason = "WaitingForMetrics"
				s.Message = fmt.Sprintf("the HPA recommends %s, but %s; waiting up to %s for the HPA to report a stabilization window or rate limit before the pool blocks",
					replicaCount(s.RecommendedReplicas), unsupported, hpaGrace)
				p.upPending = to > n
				return nil, nil
			}
		}
		if to < n && n > policy.MaxReplicas {
			err = fmt.Errorf("%w; %d replicas exceed maxReplicas %d, and a member is removed only when fresh demand fits %s", err, n, policy.MaxReplicas, replicaCount(to))
		}
		p.Block("WaitingForMetrics", err)
		return nil, nil
	}
	p.engine.agree(p.memoKey)
	if policy.Warmup != nil && policy.Warmup.VerifyPerformance {
		if err := p.performance(ctx); err != nil {
			return nil, err
		}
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
	a := &api.Action{From: n, To: to, Ordinal: min(n, to), StartedAt: *p.timestamp(), LastProgress: *p.timestamp(), Cooldown: metav1.Duration{Duration: cooldown(policy, s.Key)}, Warmup: policy.Warmup.DeepCopy()}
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
			return nil, errors.New("planned step changed")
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

func (p *Pool) release(ctx context.Context) error {
	done, err := p.remove(ctx, true)
	if !done || err != nil {
		return err
	}
	if p.Status.CommittedReplicas > 0 {
		p.Status.Phase = "Releasing"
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

func (p *Pool) resume(ctx context.Context) error {
	s, a := p.Status, p.Status.Action
	if a.From < 1 || a.To < 1 || a.Ordinal != min(a.From, a.To) || max(a.From, a.To)-a.Ordinal != 1 || a.ID == "" {
		return errors.New("invalid persisted step")
	}
	p.Stage(a.Stage)
	approved := false
	if mode(p.Policy) == api.Auto && !p.legacy && Validate(p.Policy, s.Key, p.Owner.GetName(), s.ComputeGroupID) == nil {
		ready, err := p.syncTarget(ctx)
		if err == nil && ready && (a.Stage == "Draining" || a.Stage == "Disabling" || a.Stage == "WaitingForDrain") && p.declared == s.DeclaredReplicas && p.canContinueDrain() && step(p.Policy, a.From, s.RecommendedReplicas) == a.To {
			approved = p.verifyMetrics(ctx, a.To) == nil
		}
	} else {
		_, _ = p.remove(ctx, false)
	}
	if !p.stable() {
		s.Reason = "WaitingForPods"
		s.Message = p.waitForPods(ctx)
		return nil
	}
	if *p.STS.Spec.Replicas == a.From {
		if a.To > a.From {
			if p.parentReason == condition.ReasonExpansionBlocked && condition.NamesStatefulSet(p.parentMessage, p.workload) {
				// The cluster controller refuses to create the member, so no
				// member was added. End the step instead of holding the parent.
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
		pod := p.Pod(a.Ordinal)
		if pod == nil || pod.UID != a.PodUID || p.ContainerID(pod) != a.ContainerID {
			now := "no ready Pod"
			if pod != nil {
				now = fmt.Sprintf("UID %s, container %s", pod.UID, shortID(p.ContainerID(pod)))
			}
			return fmt.Errorf("retiring Pod %s-%d changed during step %d->%d (stage %s): recorded UID %s, container %s; now %s. "+
				"The Operator sends no further SQL for this step. A DBA must check backend %s (%s) in %s before anything continues",
				p.STS.Name, a.Ordinal, a.From, a.To, a.Stage, a.PodUID, shortID(a.ContainerID), now, a.BackendID, a.Endpoint, p.memberLists())
		}
		return p.engine.executor.Advance(ctx, p, approved)
	}
	if *p.STS.Spec.Replicas != a.To {
		return errors.New("unexpected replicas during verification")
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

// Preparing the DDC journal changes the component phase to Decommissioning.
// This revokes RolloutComplete even with every replica at the latest revision.
// Allow only the existing drain to resume. Advance validates the journal's
// action ID, source and member identities again before any SQL.
func (p *Pool) canContinueDrain() bool {
	if p.healthy {
		return true
	}
	ddc, ok := p.Owner.(*dv1.DorisDisaggregatedCluster)
	if !ok || p.Group == nil || p.Status.Action == nil || p.Status.Action.Stage != "Draining" || p.STS.Annotations[decommission] == "" {
		return false
	}
	status := &ddc.Status
	c := meta.FindStatusCondition(status.Conditions, condition.Reconciled)
	if c == nil || c.ObservedGeneration != ddc.Generation || c.Status != metav1.ConditionTrue || meta.IsStatusConditionTrue(status.Conditions, condition.VolumePermissionMigration) {
		return false
	}
	if status.FEStatus.Phase != dv1.Ready || status.MetaServiceStatus.Phase != dv1.Ready || len(status.ComputeGroupStatuses) != len(ddc.Spec.ComputeGroups) {
		return false
	}
	found := false
	for _, g := range status.ComputeGroupStatuses {
		if g.UniqueId == p.Group.UniqueId {
			if found || g.Phase != dv1.Decommissioning || g.ComputeGroupId != p.Status.ComputeGroupID || g.Replicas != p.Status.Action.From || g.AvailableReplicas != g.Replicas || g.UpdatedReplicas != g.Replicas {
				return false
			}
			found = true
		} else if g.Phase != dv1.Ready {
			return false
		}
	}
	return found
}
