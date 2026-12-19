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
	"time"

	api "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	app "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
}

func New(mgr ctrl.Manager, executor Executor, recorder record.EventRecorder) (*Engine, error) {
	cfg := mgr.GetConfig()
	direct, err := client.New(cfg, client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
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
	healthy := reconciled != nil && reconciled.ObservedGeneration == owner.GetGeneration() && reconciled.Status == metav1.ConditionTrue && !meta.IsStatusConditionTrue(conditions, condition.VolumePermissionMigration)
	if _, ok := owner.(*dv1.DorisDisaggregatedCluster); ok {
		healthy = healthy && meta.IsStatusConditionTrue(conditions, condition.RolloutComplete)
	}
	for key, p := range all {
		p.healthy = healthy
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
	}
	var winner *Pool
	var plan *api.Action
	for _, key := range keys {
		p := all[key]
		a, err := p.reconcile(ctx)
		if err != nil {
			reason := "SafetyCheckFailed"
			if meta.IsNoMatchError(err) || apierrors.IsForbidden(err) {
				reason = "Unsupported"
			}
			p.Block(reason, err)
		}
		if a == nil {
			if a := p.Status.Action; a != nil && p.now.Sub(a.LastProgress.Time) > 15*time.Minute && p.Status.Reason == "" {
				p.Status.Reason = "ProgressDeadlineExceeded"
				p.Status.Message = "No stage change for 15 minutes. Check scheduling, registration, and database progress."
			}
			p.Status.WaitingSince = nil
			continue
		}
		if p.Status.WaitingSince == nil {
			p.Status.WaitingSince = p.timestamp()
		}
		if !busy && (winner == nil || a.To > a.From && plan.To < plan.From || (a.To > a.From) == (plan.To > plan.From) && p.Status.WaitingSince.Before(winner.Status.WaitingSince)) {
			winner, plan = p, a
		}
	}
	if winner != nil {
		winner.Status.Action = plan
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
			if s.Phase == "Blocked" {
				kind = core.EventTypeWarning
			}
			e.recorder.Eventf(owner, kind, "Elasticity"+s.Phase, "%s %s %s", s.Key, s.Reason, s.Message)
		}
	}
	return true, nil
}

func (p *Pool) reconcile(ctx context.Context) (*api.Action, error) {
	s := p.Status
	policy := p.Policy
	desired := mode(policy)
	managed := s.CommittedReplicas > 0
	s.ObservedGeneration = p.Owner.GetGeneration()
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
		if apierrors.IsNotFound(err) && !managed && policy == nil {
			return nil, p.release(ctx)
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
				return nil, errors.New("waiting for stable workload before release")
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
			return nil, errors.New("Paused requires an existing takeover")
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
		if err != nil || !done {
			return nil, err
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
		if s.HPAName != "" {
			_, err := p.syncTarget(ctx)
			return nil, err
		}
		return nil, nil
	}
	if !managed && (n != p.declared || n < policy.MinReplicas || n > policy.MaxReplicas) {
		return nil, errors.New("initial live replicas must match declared replicas and policy bounds")
	}
	if err := p.engine.executor.Inspect(ctx, p); err != nil {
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
	}
	if desired == api.Auto && !managed {
		if !p.healthy || s.HPAName == "" {
			s.Phase = "WaitingForCluster"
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
		s.Reason = "WaitingForHPA"
		return nil, nil
	}
	if s.NextActionAt != nil && p.now.Before(s.NextActionAt.Time) {
		s.Phase = "CoolingDown"
		return nil, nil
	}
	to := step(policy, n, s.RecommendedReplicas)
	if to == n {
		return nil, nil
	}
	if !p.healthy {
		s.Reason = "WaitingForCluster"
		return nil, nil
	}
	if err := p.verifyMetrics(ctx, to); err != nil {
		p.Block("WaitingForMetrics", err)
		return nil, nil
	}
	if policy.Warmup != nil && policy.Warmup.VerifyPerformance {
		if err := p.performance(ctx); err != nil {
			return nil, err
		}
	}
	if desired == api.Observe {
		s.Message = fmt.Sprintf("would scale from %d to %d", n, to)
		return nil, nil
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
		return nil
	}
	if *p.STS.Spec.Replicas == a.From {
		if a.To > a.From {
			return nil
		}
		pod := p.Pod(a.Ordinal)
		if pod == nil || pod.UID != a.PodUID || p.ContainerID(pod) != a.ContainerID {
			return errors.New("retiring pod identity changed")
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
