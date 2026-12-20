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
	"errors"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
)

// joinGrace is how long after its Pod became Ready a member may still be
// registering with FE and MS without the pool reporting a problem.
const joinGrace = 5 * time.Minute

// waitErr is an expected, temporary state of a step or a check, such as a
// member that is still registering or a drain that is still in progress. It
// stops the step exactly like any other error. Sync keeps the phase, records
// the reason and sends a Normal event instead of blocking the pool.
type waitErr struct {
	reason string
	err    error
}

func (w *waitErr) Error() string { return w.err.Error() }
func (w *waitErr) Unwrap() error { return w.err }

// blockErr blocks the pool with a specific reason instead of the generic
// SafetyCheckFailed.
type blockErr struct {
	reason string
	err    error
}

func (b *blockErr) Error() string { return b.err.Error() }
func (b *blockErr) Unwrap() error { return b.err }

// Blocked marks err as a block with the given status reason.
func Blocked(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &blockErr{reason: reason, err: err}
}

// Wait marks err as an expected wait with the given status reason.
func Wait(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &waitErr{reason: reason, err: err}
}

func waiting(err error) (*waitErr, bool) {
	var w *waitErr
	if errors.As(err, &w) {
		return w, true
	}
	return nil, false
}

// WaitReason returns the status reason of an expected wait.
func WaitReason(err error) (string, bool) {
	if w, ok := waiting(err); ok {
		return w.reason, true
	}
	return "", false
}

// BlockReason returns the status reason of a typed block in err's chain.
func BlockReason(err error) (string, bool) {
	var b *blockErr
	if errors.As(err, &b) {
		return b.reason, true
	}
	return "", false
}

// joinErrors keeps a group of failures a wait only when every failure is one.
// Otherwise the waits are flattened so that errors.As cannot find them.
func joinErrors(reason string, errs []error) error {
	all := len(errs) > 0
	flat := make([]error, len(errs))
	for i, err := range errs {
		flat[i] = err
		if w, ok := waiting(err); ok {
			flat[i] = errors.New(w.err.Error())
		} else {
			all = false
		}
	}
	if all {
		return Wait(reason, errors.Join(flat...))
	}
	return errors.Join(flat...)
}

// wait records an expected wait without blocking the pool.
func (p *Pool) wait(w *waitErr) {
	if a := p.Status.Action; a != nil {
		p.Status.Phase = a.Stage
	} else if p.Status.Phase == "" || p.Status.Phase == "Blocked" {
		p.Status.Phase = w.reason
	}
	p.Status.Reason, p.Status.Message = w.reason, w.err.Error()
}

// shortID trims a runtime prefix and long container IDs for messages.
func shortID(id string) string {
	if _, after, ok := strings.Cut(id, "://"); ok {
		id = after
	}
	if len(id) > 12 {
		id = id[:12]
	}
	if id == "" {
		return "none"
	}
	return id
}

// Joining reports whether the Pod of ordinal i may still be registering: it
// is not Ready yet, or it became Ready less than joinGrace ago.
func (p *Pool) Joining(i int32) bool {
	pod := p.Pod(i)
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return false
	}
	now := p.now
	if now.IsZero() {
		now = time.Now()
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == core.PodReady {
			return c.Status != core.ConditionTrue || now.Sub(c.LastTransitionTime.Time) < joinGrace
		}
	}
	return true
}
