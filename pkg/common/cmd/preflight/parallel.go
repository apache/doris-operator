// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// defaultProbeConcurrency is the number of probe Pods that may exist at the
// same time unless --probe-concurrency says otherwise.
const defaultProbeConcurrency = 4

// parallel runs the checks at the same time, each with its own report, and
// appends their reports in the order of the checks, so that the output does
// not depend on which probe finishes first. probeLimits bounds the probe
// Pods that the checks start.
func (r *report) parallel(checks ...func(*report)) {
	parts := make([]report, len(checks))
	var wg sync.WaitGroup
	for i, check := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			check(&parts[i])
		}()
	}
	wg.Wait()
	for _, part := range parts {
		*r = append(*r, part...)
	}
}

// errProbeNotStarted marks a probe that was canceled while it waited for a
// free slot. The report leaves it out: the run reports the cancellation.
var errProbeNotStarted = errors.New("probe not started")

// probePollInterval is how often a probe reads its Pod.
var probePollInterval = time.Second

const (
	// quotaRetryInterval is the pause before a probe object that a
	// ResourceQuota rejected is created again.
	quotaRetryInterval = 500 * time.Millisecond
	// quotaSettleTime is how long a ResourceQuota can still count a deleted
	// object: the quota controller updates the usage after the deletion.
	quotaSettleTime = 5 * time.Second
)

// probeLimits bounds the probe objects of one kind, Pods or claims, that
// exist at the same time. Each probe Pod keeps the CPU and memory requests of
// its component, so a ResourceQuota can fit fewer of them than the limit
// allows: an object that the quota rejects while other objects of the run
// exist, or are being created, is created again once they are gone.
type probeLimits struct {
	slots    chan struct{}
	mu       sync.Mutex
	creating int       // creates in flight: admission may already count them
	alive    int       // created objects that still exist
	running  int       // probe Pods that a node runs
	deleted  time.Time // when the last created object was deleted
}

func newProbeLimits(concurrency int) *probeLimits {
	return &probeLimits{slots: make(chan struct{}, concurrency)}
}

// acquire waits for a free slot. A nil probeLimits has no limit.
func (l *probeLimits) acquire(ctx context.Context) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	select {
	case l.slots <- struct{}{}:
		// select picks either case when both are ready.
		if err := ctx.Err(); err != nil {
			<-l.slots
			return nil, fmt.Errorf("%w: %w", errProbeNotStarted, err)
		}
		return func() { <-l.slots }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", errProbeNotStarted, ctx.Err())
	}
}

func (l *probeLimits) update(change func()) {
	if l != nil {
		l.mu.Lock()
		change()
		l.mu.Unlock()
	}
}

// submitting and submitted bracket a create request; removed follows the
// deletion of a created object.
func (l *probeLimits) submitting() { l.update(func() { l.creating++ }) }

func (l *probeLimits) submitted(created bool) {
	l.update(func() {
		l.creating--
		if created {
			l.alive++
		}
	})
}

func (l *probeLimits) removed() {
	l.update(func() {
		l.alive--
		l.deleted = time.Now()
	})
}

// started and stopped count the probe Pods that a node runs.
func (l *probeLimits) started() { l.update(func() { l.running++ }) }

func (l *probeLimits) stopped() { l.update(func() { l.running-- }) }

// othersHoldQuota reports whether other objects of the run can still use
// quota that a rejected object needs. The caller's own create has returned.
func (l *probeLimits) othersHoldQuota() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.creating > 0 || l.alive > 0 || !l.deleted.IsZero() && time.Since(l.deleted) < quotaSettleTime
}

// othersRunning reports whether a node runs another probe Pod of the run.
// Its requests can be what keeps an unschedulable probe Pod off the nodes.
func (l *probeLimits) othersRunning() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running > 0
}
