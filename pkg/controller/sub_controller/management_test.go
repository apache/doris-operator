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
	"strings"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestManagementLogin(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		data           map[string][]byte
		user, password string
		invalid        bool
	}{
		{"defaults", nil, "root", "", false},
		{"password only", map[string][]byte{"password": []byte("configured")}, "root", "configured", false},
		{"explicit empty password", map[string][]byte{"password": {}}, "root", "", false},
		{"dedicated account", map[string][]byte{"username": []byte("manager"), "password": []byte("two words")}, "manager", "two words", false},
		{"missing password", map[string][]byte{"username": []byte("manager")}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &v1.DorisCluster{}
			dd := &dv1.DorisDisaggregatedCluster{}
			c := fake.NewClientBuilder().Build()
			if tc.data != nil {
				d.Spec.AuthSecret = "login"
				dd.Spec.AuthSecret = "login"
				if err := c.Create(ctx, &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "login"}, Data: tc.data}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(user, pw string, err error) {
				t.Helper()
				if user != tc.user || pw != tc.password || (err != nil) != tc.invalid {
					t.Error("unexpected management credentials or error")
				}
			}
			check(ManagementCredentials(ctx, c, d))
			ctl := DisaggregatedSubDefaultController{K8sclient: c}
			check(ctl.GetManagementAdminUserAndPWD(ctx, dd))
		})
	}
}

func TestManagementConflictWarnings(t *testing.T) {
	envs := []core.EnvVar{{Name: "PASSWD", Value: "private-value"}}
	d := &v1.DorisCluster{}
	d.Spec.BeSpec = &v1.BeSpec{BaseSpec: v1.BaseSpec{EnvVars: envs}}
	r := record.NewFakeRecorder(3)
	c := fake.NewClientBuilder().WithObjects(&core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "private-secret"}, Data: map[string][]byte{"password": []byte("private-value")}}).Build()
	CheckManagementSource(context.Background(), c, r, d)
	if len(r.Events) != 0 {
		t.Fatal("unexpected warning without an explicit management source")
	}
	d.Spec.AdminUser = &v1.AdminUser{Password: "private-value"}
	d.Spec.AuthSecret = "private-secret"
	CheckManagementSource(context.Background(), c, r, d)
	dd := &dv1.DorisDisaggregatedCluster{}
	dd.Spec.AuthSecret = "private-secret"
	dd.Spec.FeSpec.EnvVars = envs
	CheckManagementSource(context.Background(), c, r, dd)
	for _, want := range []string{"spec.beSpec.envVars[PASSWD]", "spec.feSpec.envVars[PASSWD]"} {
		select {
		case msg := <-r.Events:
			if !strings.Contains(msg, want) || strings.Contains(msg, "private") {
				t.Error("warning missing field or exposing contents")
			}
		default:
			t.Error("expected a warning")
		}
	}
}

func TestMissingSecretWarnsButDoesNotBlockExistingPods(t *testing.T) {
	for _, data := range []map[string][]byte{nil, {"username": []byte("private-name")}} {
		ctx := context.Background()
		d := &v1.DorisCluster{}
		d.Spec.AuthSecret = "private-ref"
		d.Spec.AdminUser = &v1.AdminUser{Name: "legacy", Password: "private-pwd"}
		c := fake.NewClientBuilder().Build()
		if data != nil {
			if err := c.Create(ctx, &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "private-ref"}, Data: data}); err != nil {
				t.Fatal(err)
			}
		}
		r := record.NewFakeRecorder(4)
		if err := CheckManagementSource(ctx, c, r, d); err != nil {
			t.Fatal(err)
		}
		if len(r.Events) != 2 {
			t.Fatal("expected unavailable and conflict diagnostics")
		}
		for _, reason := range []string{"ManagementSecretUnavailable", "ManagementCredentialConflict"} {
			event := <-r.Events
			if !strings.Contains(event, reason) || strings.Contains(event, "private") {
				t.Error("missing or sensitive diagnostic")
			}
		}
		if u, p, err := ManagementCredentials(ctx, c, d); err == nil || u != "" || p != "" {
			t.Error("unreadable explicit source must not fall back")
		}
	}
}

func TestMixedLoginMigration(t *testing.T) {
	ctx := context.Background()
	d := &v1.DorisCluster{}
	d.Spec.AdminUser = &v1.AdminUser{Name: "node_manager", Password: "old"}
	d.Spec.AuthSecret = "login"
	sec := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: "login"}, Data: map[string][]byte{"password": []byte("new")}}
	c := fake.NewClientBuilder().WithObjects(sec).Build()
	rec := record.NewFakeRecorder(5)
	if err := CheckManagementSource(ctx, c, rec, d); err != nil {
		t.Fatal(err)
	}
	if len(rec.Events) != 1 || !strings.Contains(<-rec.Events, "defaults to root") {
		t.Fatal("missing username migration guidance")
	}
	sec.Data["username"] = []byte("node_manager")
	if err := c.Update(ctx, sec); err != nil {
		t.Fatal(err)
	}
	for _, inline := range []*v1.AdminUser{d.Spec.AdminUser, nil} {
		d.Spec.AdminUser = inline
		user, pw, err := ManagementCredentials(ctx, c, d)
		if err != nil || user != "node_manager" || pw != "new" {
			t.Fatal("explicit Secret login must survive removal of the legacy source")
		}
	}
}
