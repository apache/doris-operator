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

const (
	// quotaRetryInterval is the pause before a probe Pod that a
	// ResourceQuota rejected is created again.
	quotaRetryInterval = 500 * time.Millisecond
	// quotaSettleTime is how long a ResourceQuota can still count a deleted
	// probe Pod: the quota controller updates the usage after the deletion.
	quotaSettleTime = 5 * time.Second
)

// probeLimits bounds the probe Pods that exist at the same time. Each probe
// Pod keeps the CPU and memory requests of its component, so a ResourceQuota
// can fit fewer of them than the limit allows: a probe Pod that the quota
// rejects while other probe Pods exist is created again once they are gone.
type probeLimits struct {
	slots   chan struct{}
	mu      sync.Mutex
	pods    int       // probe Pods that exist
	deleted time.Time // when the last of them was deleted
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

// created and removed count the probe Pods that exist.
func (l *probeLimits) created() {
	if l != nil {
		l.mu.Lock()
		l.pods++
		l.mu.Unlock()
	}
}

func (l *probeLimits) removed() {
	if l != nil {
		l.mu.Lock()
		l.pods--
		l.deleted = time.Now()
		l.mu.Unlock()
	}
}

// othersHoldQuota reports whether other probe Pods can still use quota that
// a rejected probe Pod needs.
func (l *probeLimits) othersHoldQuota() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pods > 0 || !l.deleted.IsZero() && time.Since(l.deleted) < quotaSettleTime
}
