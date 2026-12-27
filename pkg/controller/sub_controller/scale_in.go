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

package sub_controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An FE stays a member of the cluster in Doris when its Pod stops. An observer
// then remains in SHOW FRONTENDS, and a voting FE still counts for the majority
// that Doris needs to work. So the Operator asks Doris before it stops FE Pods.

// ScaleInHeld is the error of a component that applied everything except a
// smaller number of Pods.
type ScaleInHeld struct{ Err error }

func (h *ScaleInHeld) Error() string { return h.Err.Error() }

func (h *ScaleInHeld) Unwrap() error { return h.Err }

func IsScaleInHeld(err error) bool {
	var held *ScaleInHeld
	return errors.As(err, &held)
}

// PrepareFrontendScaleIn removes the observers from Doris that have no Pod
// with the smaller replica count of desired. It returns a Block error if a
// voting FE would stop. If the observers cannot be removed now, it keeps the
// Pods of live in desired, so that the other changes can be applied, and
// returns a ScaleInHeld error.
func PrepareFrontendScaleIn(ctx context.Context, c client.Reader, live, desired *appv1.StatefulSet, connect func() (*mysql.DB, error)) error {
	current, target := ptr.Deref(live.Spec.Replicas, 1), ptr.Deref(desired.Spec.Replicas, 1)
	if target >= current {
		return nil
	}
	hold := func(problem string, err error) error {
		desired.Spec.Replicas = ptr.To(current)
		reason := condition.ReasonScaleInBlocked
		if classified, ok := condition.From(err); ok {
			reason = classified.Reason
		}
		return &ScaleInHeld{condition.Block(reason, fmt.Errorf("%s stays at %d replicas instead of %d, because %s: %w", live.Name, current, target, problem, err))}
	}

	const cannotAsk = "the Operator cannot ask Doris which FEs vote"
	db, err := connect()
	if err != nil {
		return hold(cannotAsk, err)
	}
	defer db.Close()
	frontends, err := db.ShowFrontends()
	if err != nil {
		return hold(cannotAsk, err)
	}

	var observers []*mysql.Frontend
	var voters []string
	needed := target
	for n := target; n < current; n++ {
		var pod corev1.Pod
		key := client.ObjectKey{Namespace: live.Namespace, Name: fmt.Sprintf("%s-%d", live.Name, n)}
		if err := client.IgnoreNotFound(c.Get(ctx, key, &pod)); err != nil {
			return err
		}
		pod.Namespace, pod.Name = key.Namespace, key.Name
		for _, fe := range frontends {
			if !FrontendInPod(fe.Host, &pod, live.Spec.ServiceName) {
				continue
			}
			if fe.Role == mysql.FE_OBSERVE_ROLE {
				observers = append(observers, fe)
			} else {
				voters, needed = append(voters, pod.Name), n+1
			}
		}
	}
	if len(voters) != 0 {
		return condition.Block(condition.ReasonScaleInBlocked, fmt.Errorf(
			"replicas = %d would stop these voting FEs: %s (Role FOLLOWER in SHOW FRONTENDS). Doris stops working without a majority of its voting FEs, and electionNumber does not change the role of an FE that has joined. "+
				"Set replicas to at least %d and electionNumber to %d. To remove voting FEs, see the scale-in documentation of Doris Operator",
			target, strings.Join(voters, ", "), needed, needed))
	}
	if err := db.DropObserver(observers); err != nil {
		// The error of Doris can have several lines.
		return hold("Doris did not remove an observer", errors.New(strings.Join(strings.Fields(err.Error()), " ")))
	}
	return nil
}

// FrontendInPod reports whether a host in SHOW FRONTENDS names a Pod: by its
// hostname in the headless Service, or by its current IP.
func FrontendInPod(host string, pod *corev1.Pod, service string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.Equal(net.ParseIP(pod.Status.PodIP))
	}
	// Accept custom cluster domains but not a different Service or namespace.
	base := pod.Name + "." + service + "." + pod.Namespace
	return host == pod.Name || host == base || host == base+".svc" || strings.HasPrefix(host, base+".svc.")
}
