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
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// EventRepeatWindow is how long a recorder from NewDedupRecorder drops an
// event that repeats the last one with the same object, type, reason and
// message. A persistent state is recorded again after the window, while
// Kubernetes keeps events for an hour by default.
const EventRepeatWindow = 10 * time.Minute

// NewDedupRecorder drops repeats of the same event. Controllers record
// waiting and blocked states on every reconcile, and client-go's spam filter
// allows each object a burst of 25 events and then one every 5 minutes.
// Repeats would spend that budget, so the first event of a new reason, such
// as a helper rollout or a different migration block, would be dropped.
func NewDedupRecorder(recorder record.EventRecorder) record.EventRecorder {
	return &dedupRecorder{EventRecorder: recorder, window: EventRepeatWindow, now: time.Now, last: map[string]time.Time{}}
}

type dedupRecorder struct {
	record.EventRecorder
	window time.Duration
	now    func() time.Time
	mu     sync.Mutex
	last   map[string]time.Time
}

func (r *dedupRecorder) Event(object runtime.Object, eventtype, reason, message string) {
	if !r.repeat(object, eventtype, reason, message) {
		r.EventRecorder.Event(object, eventtype, reason, message)
	}
}

func (r *dedupRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
	r.Event(object, eventtype, reason, fmt.Sprintf(messageFmt, args...))
}

func (r *dedupRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
	message := fmt.Sprintf(messageFmt, args...)
	if !r.repeat(object, eventtype, reason, message) {
		r.EventRecorder.AnnotatedEventf(object, annotations, eventtype, reason, "%s", message)
	}
}

func (r *dedupRecorder) repeat(object runtime.Object, eventtype, reason, message string) bool {
	accessor, err := meta.Accessor(object)
	if err != nil {
		return false
	}
	key := strings.Join([]string{string(accessor.GetUID()), accessor.GetNamespace(), accessor.GetName(), eventtype, reason, message}, "\x00")
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, found := r.last[key]; found && now.Sub(at) < r.window {
		return true
	}
	r.last[key] = now
	if len(r.last) > 4096 {
		for k, at := range r.last {
			if now.Sub(at) >= r.window {
				delete(r.last, k)
			}
		}
	}
	return false
}
