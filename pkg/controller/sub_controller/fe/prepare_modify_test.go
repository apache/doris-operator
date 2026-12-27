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

package fe

import (
	"context"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	appv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestScaleInRequiresManagementCredentials(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*dorisv1.DorisClusterSpec)
		want string
	}{
		"missing Secret": {func(spec *dorisv1.DorisClusterSpec) { spec.AuthSecret = "management" }, "ns/management"},
		"missing Secret beside a legacy login": {func(spec *dorisv1.DorisClusterSpec) {
			spec.AuthSecret = "management"
			spec.AdminUser = &dorisv1.AdminUser{Name: "legacy", Password: "legacy-password"}
		}, "ns/management"},
		"missing CSI binding": {func(spec *dorisv1.DorisClusterSpec) { spec.AuthSecretProviderClass = "unbound" }, "management CSI binding"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := rootTestCluster()
			tc.edit(&cluster.Spec)
			live := &appv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-fe", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{Name: "test", UID: "test-uid"}}},
				Spec: appv1.StatefulSetSpec{Replicas: ptr.To(int32(4))}}
			desired := live.DeepCopy()
			desired.Spec.Replicas = ptr.To(int32(3))
			fc, _ := newFeController(t, live)
			err := fc.prepareScaleIn(context.Background(), cluster, desired, nil)
			if !sc.IsScaleInHeld(err) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "legacy-password") {
				t.Fatalf("expected the scale-in to wait for %q, got %v", tc.want, err)
			}
			if got := *desired.Spec.Replicas; got != 4 {
				t.Fatalf("got %d replicas, want 4", got)
			}
		})
	}
}
