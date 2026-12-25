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

package charts_test

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"testing"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
)

func TestOperatorValidationWebhook(t *testing.T) {
	for _, tc := range []struct {
		name       string
		values     string
		validators int
	}{
		{"default", "", 0},
		{"classic", "startDisaggregatedOperator: false", 1},
		{"both", "startDisaggregatedOperator: true", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := ""
			if tc.validators > 0 {
				values = "dorisOperator:\n  " + tc.values + "\n  validationWebhook: {enabled: true, tlsSecretName: validation-tls, caBundle: test-ca}"
			}
			out := renderTemplate(t, "doris-operator", "", values)
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
			var deployment *appsv1.Deployment
			var service *corev1.Service
			var hooks []admissionv1.ValidatingWebhook
			for {
				var raw runtime.RawExtension
				if err := decoder.Decode(&raw); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if len(raw.Raw) == 0 { // Helm may emit a comment-only document.
					continue
				}
				obj, err := runtime.Decode(scheme.Codecs.UniversalDeserializer(), raw.Raw)
				if err != nil {
					t.Fatal(err)
				}
				switch v := obj.(type) {
				case *appsv1.Deployment:
					deployment = v
				case *corev1.Secret, *admissionv1.MutatingWebhookConfiguration:
					t.Fatalf("unexpected %T", v)
				case *corev1.Service:
					service = v
				case *admissionv1.ValidatingWebhookConfiguration:
					hooks = append(hooks, v.Webhooks...)
				case *rbacv1.ClusterRole:
					checkOperatorRules(t, v.Rules)
				case *rbacv1.Role:
					checkOperatorRules(t, v.Rules)
				}
			}
			if deployment == nil || len(hooks) != tc.validators {
				t.Fatalf("expected a deployment and %d validators", tc.validators)
			}
			pod := deployment.Spec.Template.Spec
			container := pod.Containers[0]
			env := map[string]string{}
			for _, variable := range container.Env {
				env[variable.Name] = variable.Value
			}
			if env["ENABLE_WEBHOOK"] != fmt.Sprint(tc.validators > 0) {
				t.Fatal("webhook registration and server disagree")
			}
			if tc.validators == 0 {
				if service != nil || len(pod.Volumes) != 0 || len(container.VolumeMounts) != 0 || env["WEBHOOK_CERT_DIR"] != "" {
					t.Fatal("disabled webhook still requires a service or a certificate")
				}
				return
			}
			if len(pod.Volumes) != 1 || pod.Volumes[0].Secret == nil || pod.Volumes[0].Secret.SecretName != "validation-tls" ||
				len(container.VolumeMounts) != 1 || container.VolumeMounts[0].MountPath != env["WEBHOOK_CERT_DIR"] || !container.VolumeMounts[0].ReadOnly {
				t.Fatal("expected an externally managed certificate mounted at WEBHOOK_CERT_DIR")
			}
			for i, hook := range hooks {
				wantPath := []string{"/validate-doris-selectdb-com-v1-doriscluster", "/validate-disaggregated-cluster-doris-com-v1-dorisdisaggregatedcluster"}[i]
				ref := hook.ClientConfig.Service
				if ref == nil || service == nil || ref.Name != service.Name || ref.Namespace != service.Namespace ||
					ref.Path == nil || *ref.Path != wantPath || string(hook.ClientConfig.CABundle) != "test-ca" {
					t.Fatalf("invalid service or CA for %s", hook.Name)
				}
			}
		})
	}
}

func checkOperatorRules(t *testing.T, rules []rbacv1.PolicyRule) {
	t.Helper()
	for _, rule := range rules {
		for _, resource := range rule.Resources {
			switch resource {
			case "*", "clusterrolebindings", "rolebindings", "serviceaccounts", "validatingwebhookconfigurations", "mutatingwebhookconfigurations":
				t.Fatalf("unexpected permission for %s", resource)
			case "secrets":
				for _, verb := range rule.Verbs {
					if !slices.Contains([]string{"get", "list", "watch"}, verb) {
						t.Fatalf("unexpected Secret permission %s", verb)
					}
				}
			}
		}
	}
}

// The operator sets blockOwnerDeletion on objects owned by either kind of cluster. Where
// OwnerReferencesPermissionEnforcement is on, as on OpenShift, that needs this permission.
func TestOperatorMayBlockOwnerDeletion(t *testing.T) {
	var role rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(renderTemplate(t, "doris-operator", "templates/clusterrole.yaml", ""), &role); err != nil {
		t.Fatal(err)
	}
	for group, resource := range map[string]string{
		dorisv1.GroupVersion.Group: "dorisclusters/finalizers",
		dv1.GroupVersion.Group:     "dorisdisaggregatedclusters/finalizers",
	} {
		if !slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) &&
				slices.Contains(rule.Verbs, "update")
		}) {
			t.Errorf("the operator may not update %s in %s", resource, group)
		}
	}
}

func TestOperatorValidationRequiresTLS(t *testing.T) {
	for _, partial := range []string{"tlsSecretName: validation-tls", "caBundle: test-ca"} {
		values := "dorisOperator:\n  validationWebhook: {enabled: true, " + partial + "}"
		if err := templateCommand(t, "doris-operator", "", values).Run(); err == nil {
			t.Fatalf("accepted incomplete validation configuration with %s", partial)
		}
	}
}
