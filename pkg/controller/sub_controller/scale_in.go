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
	"strconv"
	"strings"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/mysql"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An FE stays a member of the cluster in Doris when its Pod stops. An observer
// then remains in SHOW FRONTENDS, and a voting FE still counts for the majority
// that Doris needs to work. So the Operator asks Doris before it stops FE Pods.

// ChangeHeld is the error of a component that applied everything except one
// change, for example a smaller number of Pods, which has to wait.
type ChangeHeld struct{ Err error }

func (h *ChangeHeld) Error() string { return h.Err.Error() }

func (h *ChangeHeld) Unwrap() error { return h.Err }

func IsChangeHeld(err error) bool {
	var held *ChangeHeld
	return errors.As(err, &held)
}

// NewChangeHeld returns the ChangeHeld error for a text and its cause. A cause
// that is classified keeps its reason.
func NewChangeHeld(text string, cause error) *ChangeHeld {
	held := &condition.Error{Reason: condition.ReasonScaleInBlocked, Err: fmt.Errorf("%s: %w", text, cause)}
	if classified, ok := condition.From(cause); ok {
		held.Reason, held.Waiting = classified.Reason, classified.Waiting
	}
	return &ChangeHeld{held}
}

// HoldScaleIn keeps the Pods of live in desired, so that the other changes can be
// applied, and returns the ChangeHeld error that says why. The target is the
// current count if the user has taken back a scale-in that must end first.
func HoldScaleIn(live, desired *appv1.StatefulSet, problem string, err error) error {
	current, target := ptr.Deref(live.Spec.Replicas, 1), ptr.Deref(desired.Spec.Replicas, 1)
	desired.Spec.Replicas = ptr.To(current)
	text := fmt.Sprintf("%s stays at %d replicas instead of %d", live.Name, current, target)
	if target == current {
		text = fmt.Sprintf("%s cannot finish a scale-in that has begun", live.Name)
	}
	return NewChangeHeld(text+", because "+problem, err)
}

// PrepareFrontendScaleIn removes the observers from Doris that have no Pod
// with the smaller replica count of desired, and deletes their claims. It
// returns a Block error if a voting FE would stop. If the observers cannot be
// removed now, it keeps the Pods of live in desired, so that the other changes
// can be applied, and returns a ChangeHeld error.
func PrepareFrontendScaleIn(ctx context.Context, c client.Client, reader client.Reader, owner client.Object, live, desired *appv1.StatefulSet, connect func() (*mysql.DB, error)) error {
	current, target := ptr.Deref(live.Spec.Replicas, 1), ptr.Deref(desired.Spec.Replicas, 1)
	if target >= current {
		return nil
	}
	hold := func(problem string, err error) error { return HoldScaleIn(live, desired, problem, err) }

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
		if err := client.IgnoreNotFound(reader.Get(ctx, key, &pod)); err != nil {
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
	return deleteFrontendClaims(ctx, c, reader, owner, live, target, current)
}

// deleteFrontendClaims deletes the claims of the FEs from ordinal first up to
// end, which have just left Doris. An FE that starts with the metadata of a
// removed one exits. Only here is it certain that these FEs left: a cluster that
// is created again with too few FEs has the same claims, and still needs them.
// Kubernetes keeps a claim until its Pod has stopped.
func deleteFrontendClaims(ctx context.Context, c client.Client, reader client.Reader, owner client.Object, live *appv1.StatefulSet, first, end int32) error {
	selector, err := metav1.LabelSelectorAsSelector(live.Spec.Selector)
	if err != nil {
		return err
	}
	for n := first; n < end; n++ {
		for _, template := range live.Spec.VolumeClaimTemplates {
			var pvc corev1.PersistentVolumeClaim
			key := client.ObjectKey{Namespace: live.Namespace, Name: resource.BuildPVCName(live.Name, strconv.Itoa(int(n)), template.Name)}
			if err := reader.Get(ctx, key, &pvc); client.IgnoreNotFound(err) != nil {
				return err
			} else if err != nil || pvc.DeletionTimestamp != nil {
				continue
			}
			// The user created a claim that lacks the labels.
			if !selector.Matches(labels.Set(pvc.Labels)) || !claimMatches(&pvc, owner, live) {
				continue
			}
			if dcr, ok := owner.(*dorisv1.DorisCluster); ok && isSharedClaim(dcr, pvc.Name) {
				continue
			}
			if err := c.Delete(ctx, &pvc, client.Preconditions{UID: &pvc.UID, ResourceVersion: &pvc.ResourceVersion}); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("delete PVC %s of a removed FE: %w", key, err)
			}
			klog.Infof("deleted PVC %s of an FE that left Doris", key)
		}
	}
	return nil
}

// WaitForFrontend returns the error of a component that waits for a ready FE. A
// cluster that was deleted and created again with fewer FEs can wait forever,
// because Doris still counts the voting FEs of the earlier cluster. The claims of
// those FEs show how many there were.
func WaitForFrontend(ctx context.Context, c client.Reader, statefulSet client.ObjectKey, wait error) error {
	var live appv1.StatefulSet
	var claims corev1.PersistentVolumeClaimList
	// The hint is optional, so an error only leaves it out.
	if c.Get(ctx, statefulSet, &live) == nil && live.Spec.Selector != nil &&
		c.List(ctx, &claims, client.InNamespace(live.Namespace), client.MatchingLabels(live.Spec.Selector.MatchLabels)) == nil {
		replicas := ptr.Deref(live.Spec.Replicas, 1)
		before := replicas
		for _, pvc := range claims.Items {
			for _, template := range live.Spec.VolumeClaimTemplates {
				ordinal, found := strings.CutPrefix(pvc.Name, resource.BuildPVCName(live.Name, "", template.Name))
				if n, err := strconv.ParseInt(ordinal, 10, 32); found && err == nil && pvc.DeletionTimestamp == nil {
					before = max(before, int32(n)+1)
				}
			}
		}
		if before > replicas {
			wait = fmt.Errorf("%w. feSpec.replicas is %d, but PVCs of %d FEs exist. If this cluster had %d FEs before it was deleted and created again, "+
				"FE starts only while more than half of its voting FEs run: set replicas to %d, and electionNumber to its earlier value", wait, replicas, before, before, before)
		}
	}
	return condition.Wait(condition.ReasonWaitFEAvailable, wait)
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
