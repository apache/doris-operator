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

package k8s_test

import (
	"context"
	"testing"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/k8s"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// takeover is a StatefulSet of an earlier Operator that this one applies.
type takeover struct {
	*testing.T
	api client.Client
}

func takeOver(t *testing.T, edit func(live *appsv1.StatefulSet)) *takeover {
	live := liveSTS()
	live.Annotations = map[string]string{v1.ComponentResourceHash: "earlier"}
	live.Generation, live.Status = 2, appsv1.StatefulSetStatus{ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 3, UpdateRevision: "first", CurrentRevision: "first"}
	edit(live)
	return &takeover{t, fake.NewClientBuilder().WithObjects(live).Build()}
}

func (f *takeover) live() *appsv1.StatefulSet {
	f.Helper()
	live := &appsv1.StatefulSet{}
	if err := f.api.Get(context.Background(), client.ObjectKeyFromObject(liveSTS()), live); err != nil {
		f.Fatal(err)
	}
	return live
}

// edit changes the StatefulSet like kubectl edit or another Operator.
func (f *takeover) edit(change func(live *appsv1.StatefulSet)) {
	f.Helper()
	live := f.live()
	change(live)
	status := live.Status
	if err := f.api.Update(context.Background(), live); err != nil {
		f.Fatal(err)
	}
	live.Status = status
	if err := f.api.Status().Update(context.Background(), live); err != nil {
		f.Fatal(err)
	}
}

func (f *takeover) apply(changes ...func(desired *appsv1.StatefulSet)) *appsv1.StatefulSet {
	f.Helper()
	desired := liveSTS()
	desired.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(200))
	for _, change := range changes {
		change(desired)
	}
	equal := func(new, old *appsv1.StatefulSet) bool { return resource.StatefulSetDeepEqual(new, old, false) }
	if err := k8s.ApplyStatefulSet(context.Background(), f.api, desired, equal); err != nil {
		f.Fatal(err)
	}
	version := f.live().ResourceVersion
	if err := k8s.ApplyStatefulSet(context.Background(), f.api, desired, equal); err != nil {
		f.Fatal(err)
	}
	live := f.live()
	if live.ResourceVersion != version {
		f.Error("a second reconcile wrote the StatefulSet again")
	}
	return live
}

func (f *takeover) wantTemplate(step string, got *appsv1.StatefulSet, want corev1.PodTemplateSpec) {
	f.Helper()
	if !equality.Semantic.DeepEqual(got.Spec.Template, want) {
		f.Errorf("%s: got %+v, want %+v", step, got.Spec.Template, want)
	}
}

func replicas(n int32) func(*appsv1.StatefulSet) {
	return func(st *appsv1.StatefulSet) { st.Spec.Replicas = ptr.To(n) }
}

func grace(seconds int64) func(*appsv1.StatefulSet) {
	return func(st *appsv1.StatefulSet) {
		st.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To(seconds)
	}
}

func image(name string) func(*appsv1.StatefulSet) {
	return func(st *appsv1.StatefulSet) { st.Spec.Template.Spec.Containers[0].Image = name }
}

func nodeSelector(pool string) func(*appsv1.StatefulSet) {
	return func(st *appsv1.StatefulSet) {
		st.Spec.Template.Spec.NodeSelector = map[string]string{"pool": pool}
	}
}

// leftovers are settings that were removed from the cluster while an Operator
// patched the template, and the shorter limit that it computed.
func leftovers(st *appsv1.StatefulSet) {
	nodeSelector("doris")(st)
	pod := &st.Spec.Template.Spec
	pod.Tolerations = []corev1.Toleration{{Key: "doris", Operator: corev1.TolerationOpExists}}
	pod.InitContainers = []corev1.Container{{Name: "init", Image: "alpine"}}
	pod.TerminationGracePeriodSeconds = ptr.To(int64(120))
}

// persistent keeps the metadata of the FE when its Pods are replaced.
func persistent(st *appsv1.StatefulSet) {
	st.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "meta"}}}
	st.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "meta", MountPath: "/opt/apache-doris/fe/doris-meta"}}
}

func TestTakeoverDropsLeftovers(t *testing.T) {
	want := liveSTS()
	persistent(want)
	grace(200)(want)
	f := takeOver(t, func(live *appsv1.StatefulSet) {
		persistent(live)
		leftovers(live)
	})
	f.wantTemplate("the upgrade", f.apply(persistent), want.Spec.Template)
	f.edit(func(live *appsv1.StatefulSet) {
		live.Annotations[v1.ComponentResourceHash] = "earlier again"
		leftovers(live)
	})
	f.wantTemplate("the upgrade after a rollback", f.apply(persistent), want.Spec.Template)

	// The limit of an earlier Operator alone does not replace the Pods.
	f = takeOver(t, func(live *appsv1.StatefulSet) {
		persistent(live)
		grace(120)(live)
	})
	before := f.live().Spec.Template
	f.wantTemplate("the shorter limit", f.apply(persistent), before)
	image("doris:next")(want)
	f.wantTemplate("the next change", f.apply(persistent, image("doris:next")), want.Spec.Template)
}

// The FE of the following tests has no persistent volume. New Pods would lose
// its metadata, so the leftovers wait for the next change of the cluster.
func TestTakeoverKeepsLeftoversUntilTheNextChange(t *testing.T) {
	for name, next := range map[string]func(*appsv1.StatefulSet){"image": image("doris:next"), "longer wait": grace(380), "setting": nodeSelector("new")} {
		t.Run(name, func(t *testing.T) {
			f := takeOver(t, leftovers)
			before := f.live().Spec.Template
			f.wantTemplate("the upgrade", f.apply(), before)
			got := f.apply(replicas(4))
			f.wantTemplate("the first scale-out", got, before)
			if *got.Spec.Replicas != 4 {
				t.Errorf("replicas = %d", *got.Spec.Replicas)
			}

			want := liveSTS()
			grace(200)(want)
			next(want)
			f.wantTemplate("the next change", f.apply(next), want.Spec.Template)

			// From now on the live template follows the cluster.
			f.edit(func(live *appsv1.StatefulSet) {
				live.Spec.Template.Spec.HostNetwork = true
				grace(30)(live)
			})
			f.wantTemplate("a manual edit", f.apply(next), want.Spec.Template)
			nodeSelector("other")(want)
			f.wantTemplate("a new setting", f.apply(next, nodeSelector("other")), want.Spec.Template)
			want.Spec.Template.Spec.NodeSelector = nil
			f.wantTemplate("its removal", f.apply(next, func(st *appsv1.StatefulSet) { st.Spec.Template.Spec.NodeSelector = nil }), want.Spec.Template)
		})
	}
}

// A cluster can ask for a kept setting again. Its next removal is a change.
func TestKeptSettingIsDeclaredAgain(t *testing.T) {
	f := takeOver(t, leftovers)
	before := f.live().Spec.Template
	f.wantTemplate("the upgrade", f.apply(), before)
	f.wantTemplate("the same setting", f.apply(nodeSelector("doris")), before)
	want := liveSTS()
	grace(200)(want)
	f.wantTemplate("its removal", f.apply(), want.Spec.Template)
}

// After a rollback, the earlier Operator can leave settings behind again. If a
// change is made and reverted, it also returns to its former hash.
func TestTakeoverAfterRollback(t *testing.T) {
	for name, tc := range map[string]struct {
		next []func(*appsv1.StatefulSet)
		hash string
	}{
		"after a change":       {[]func(*appsv1.StatefulSet){image("doris:next")}, "earlier again"},
		"without a change":     {nil, "earlier again"},
		"with the former hash": {nil, "earlier"},
	} {
		t.Run(name, func(t *testing.T) {
			f := takeOver(t, grace(120))
			f.apply(tc.next...)
			f.edit(func(live *appsv1.StatefulSet) {
				live.Annotations[v1.ComponentResourceHash] = tc.hash
				leftovers(live)
			})
			before := f.live().Spec.Template
			f.wantTemplate("the second upgrade", f.apply(tc.next...), before)
			want := liveSTS()
			grace(200)(want)
			image("doris:third")(want)
			f.wantTemplate("the next change", f.apply(image("doris:third")), want.Spec.Template)
		})
	}
}

// This Operator creates some StatefulSets without a component hash. They are not
// taken over, although the API server completes their templates and their status
// is still empty.
func TestCreatedStatefulSetIsNotTakenOver(t *testing.T) {
	f := &takeover{t, fake.NewClientBuilder().Build()}
	created := liveSTS()
	created.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	grace(200)(created)
	nodeSelector("doris")(created)
	if err := k8s.CreateStatefulSet(context.Background(), f.api, created); err != nil {
		t.Fatal(err)
	}
	f.edit(func(live *appsv1.StatefulSet) {
		live.Generation = 1
		live.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirst
	})
	if resource.RolloutPaused(f.live()) {
		t.Error("the new StatefulSet counts as a halted rollout")
	}
	want := liveSTS()
	grace(200)(want)
	f.wantTemplate("a removed setting", f.apply(), want.Spec.Template)
}

// Before its first change, such a template keeps manual additions as well.
// Changes of the cluster still apply.
func TestTakeoverAppliesChangesOfTheCluster(t *testing.T) {
	label := func(st *appsv1.StatefulSet) {
		st.Spec.Template.Labels["team"] = "data"
		resource.TrackPodLabels(st)
	}
	for name, change := range map[string]struct{ before, after func(*appsv1.StatefulSet) }{
		"removed setting": {nodeSelector("doris"), func(*appsv1.StatefulSet) {}},
		"removed label":   {label, func(*appsv1.StatefulSet) {}},
		"longer wait":     {grace(200), grace(380)},
	} {
		t.Run(name, func(t *testing.T) {
			f := takeOver(t, func(live *appsv1.StatefulSet) {
				change.before(live)
				grace(120)(live)
			})
			before := f.live().Spec.Template
			f.wantTemplate("the upgrade", f.apply(change.before), before)
			f.edit(func(live *appsv1.StatefulSet) { live.Spec.Template.Spec.PriorityClassName = "manual" })
			before = f.live().Spec.Template
			f.wantTemplate("a manual addition", f.apply(change.before), before)
			want := liveSTS()
			grace(200)(want)
			change.after(want)
			f.wantTemplate("the change", f.apply(change.after), want.Spec.Template)
		})
	}
}

func TestTakeoverKeepsHaltedRollout(t *testing.T) {
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	partition := func(n int32) appsv1.StatefulSetUpdateStrategy {
		return appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(n)}}
	}
	for name, halted := range map[string]appsv1.StatefulSetUpdateStrategy{"partition": partition(2), "OnDelete": onDelete} {
		halt := func(live *appsv1.StatefulSet) {
			live.Spec.UpdateStrategy = halted
			live.Status.UpdatedReplicas, live.Status.UpdateRevision = 1, "second"
		}
		wantStrategy := func(t *testing.T, step string, got *appsv1.StatefulSet, want appsv1.StatefulSetUpdateStrategy) {
			t.Helper()
			if !equality.Semantic.DeepEqual(got.Spec.UpdateStrategy, want) {
				t.Errorf("%s: got strategy %+v, want %+v", step, got.Spec.UpdateStrategy, want)
			}
		}
		t.Run(name+"/next change", func(t *testing.T) {
			f := takeOver(t, halt)
			before := f.live().Spec.Template
			for step, change := range map[string]func(*appsv1.StatefulSet){
				"the upgrade":   func(*appsv1.StatefulSet) {},
				"a scale-out":   replicas(4),
				"a label":       func(st *appsv1.StatefulSet) { st.Labels = map[string]string{"team": "data"} },
				"back to three": replicas(3),
			} {
				got := f.apply(change)
				wantStrategy(t, step, got, halted)
				if !equality.Semantic.DeepEqual(got.Spec.Template.Spec.Containers, before.Spec.Containers) {
					t.Errorf("%s changed the Pod template", step)
				}
			}
			wantStrategy(t, "the next change", f.apply(image("doris:next")), partition(0))
			// Only an earlier Operator's rollout can be halted by hand.
			f.edit(func(live *appsv1.StatefulSet) {
				halt(live)
				live.Status.UpdateRevision = "third"
			})
			wantStrategy(t, "a manual edit", f.apply(image("doris:next")), partition(0))
		})
		t.Run(name+"/finished by hand", func(t *testing.T) {
			f := takeOver(t, halt)
			wantStrategy(t, "the upgrade", f.apply(), halted)
			f.edit(func(live *appsv1.StatefulSet) { live.Status.UpdatedReplicas = 3 })
			wantStrategy(t, "the finished rollout", f.apply(), partition(0))
		})
		t.Run(name+"/status is behind", func(t *testing.T) {
			f := takeOver(t, func(live *appsv1.StatefulSet) {
				halt(live)
				live.Generation, live.Status.UpdatedReplicas, live.Status.UpdateRevision = 3, 3, "first"
			})
			wantStrategy(t, "the upgrade", f.apply(), halted)
			f.edit(func(live *appsv1.StatefulSet) {
				live.Status.ObservedGeneration, live.Status.UpdatedReplicas, live.Status.UpdateRevision = 3, 1, "second"
			})
			wantStrategy(t, "the observed rollout", f.apply(), halted)
		})
		t.Run(name+"/nothing halted", func(t *testing.T) {
			f := takeOver(t, func(live *appsv1.StatefulSet) { live.Spec.UpdateStrategy = halted })
			wantStrategy(t, "the upgrade", f.apply(), partition(0))
		})
	}
}
