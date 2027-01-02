//go:build release_e2e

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

package framework

import (
	"context"
	"regexp"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Recorder notes once a second how the Pods of some namespaces change while a
// test works on them.
type Recorder struct {
	cancel context.CancelFunc
	done   chan struct{}

	lock     sync.Mutex
	identity map[string]types.UID
	replaced []string
	lowest   map[string]int
}

var ordinal = regexp.MustCompile(`-\d+$`)

// Record starts a recorder. It ends with Stop or with the test.
func (f *Framework) Record(ctx context.Context, namespaces ...string) *Recorder {
	GinkgoHelper()
	ctx, cancel := context.WithCancel(ctx)
	r := &Recorder{cancel: cancel, done: make(chan struct{}), identity: map[string]types.UID{}, lowest: map[string]int{}}
	look := func() error {
		var pods []corev1.Pod
		for _, namespace := range namespaces {
			list := &corev1.PodList{}
			if err := f.Client.List(ctx, list, client.InNamespace(namespace)); err != nil {
				return err
			}
			pods = append(pods, list.Items...)
		}
		r.note(pods)
		return nil
	}
	Expect(look()).To(Succeed())
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// The API server can be away for a while in a test of the control plane.
				_ = look()
			}
		}
	}()
	return r
}

func (r *Recorder) note(pods []corev1.Pod) {
	r.lock.Lock()
	defer r.lock.Unlock()
	ready := map[string]int{}
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	for _, pod := range pods {
		if shortLived(&pod) {
			continue
		}
		name := pod.Namespace + "/" + pod.Name
		if known, ok := r.identity[name]; ok && known != pod.UID {
			r.replaced = append(r.replaced, pod.Name)
		}
		r.identity[name] = pod.UID
		if podReady(&pod) {
			ready[ordinal.ReplaceAllString(pod.Name, "")]++
		}
	}
	for component, count := range ready {
		if _, ok := r.lowest[component]; !ok {
			r.lowest[component] = count
		}
	}
	for component, lowest := range r.lowest {
		r.lowest[component] = min(lowest, ready[component])
	}
}

// Stop ends the recording and reports it.
func (r *Recorder) Stop() {
	GinkgoHelper()
	r.cancel()
	<-r.done
	AddReportEntry("Pods replaced, in this order", r.replaced)
	AddReportEntry("fewest ready Pods", r.lowest)
}

// Replaced returns the Pods in the order in which they were replaced. A Pod that
// was replaced twice is in it twice.
func (r *Recorder) Replaced() []string {
	r.lock.Lock()
	defer r.lock.Unlock()
	return slices.Clone(r.replaced)
}

// Lowest returns the fewest Pods of a component that were ready at the same time.
func (r *Recorder) Lowest(component string) int {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.lowest[component]
}
