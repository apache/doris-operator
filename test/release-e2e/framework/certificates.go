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
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	certManager        = "cert-manager"
	certManagerVersion = "v1.22.0"
	// validationCertificate is the name of the certificate and of its Secret.
	validationCertificate = "doris-validation-tls"
	validationAuthority   = "validation-ca"
)

// InstallCertManager installs cert-manager and removes it at the end of the
// test. It leaves one alone that the cluster has already.
func (f *Framework) InstallCertManager(ctx context.Context) {
	GinkgoHelper()
	if _, err := f.Kubectl(ctx, "get", "crd", "certificates.cert-manager.io"); err == nil {
		return
	}
	DeferCleanup(func(ctx SpecContext) {
		_, err := f.Helm(ctx, "uninstall", certManager, "-n", certManager, "--ignore-not-found", "--wait")
		Expect(err).NotTo(HaveOccurred())
		_, err = f.Kubectl(ctx, "delete", "namespace", certManager, "--ignore-not-found", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(8*time.Minute))
	_, err := f.Helm(ctx, "upgrade", "--install", certManager, "oci://quay.io/jetstack/charts/cert-manager", "--version", certManagerVersion,
		"-n", certManager, "--create-namespace", "--set", "crds.enabled=true", "--set", "crds.keep=false", "--wait", "--timeout", "5m")
	Expect(err).NotTo(HaveOccurred())
}

// TurnOnValidation turns on the validation webhook of an Operator that Helm
// manages, with a certificate of cert-manager. At the end of the test Helm
// returns to the settings that it had before. An Operator that has the webhook
// already keeps its settings and its certificate.
func (f *Framework) TurnOnValidation(ctx context.Context) {
	GinkgoHelper()
	out, err := f.Helm(ctx, "get", "values", operatorName, "-n", OperatorNamespace, "--all", "-o", "json")
	Expect(err).NotTo(HaveOccurred(), "only for an Operator that Helm manages")
	var values struct {
		DorisOperator struct {
			ValidationWebhook struct {
				Enabled       bool   `json:"enabled"`
				TLSSecretName string `json:"tlsSecretName"`
			} `json:"validationWebhook"`
		} `json:"dorisOperator"`
	}
	Expect(json.Unmarshal([]byte(out), &values)).To(Succeed())
	if webhook := values.DorisOperator.ValidationWebhook; webhook.Enabled {
		Expect(webhook.TLSSecretName).To(Equal(validationCertificate), "the certificate that the test renews")
		return
	}
	f.InstallCertManager(ctx)
	DeferCleanup(func(ctx SpecContext) {
		_, err := f.Kubectl(ctx, "-n", OperatorNamespace, "delete", "certificates.cert-manager.io,issuers.cert-manager.io", "--all", "--timeout=1m")
		Expect(err).NotTo(HaveOccurred())
		_, err = f.Kubectl(ctx, "-n", OperatorNamespace, "delete", "secret", validationCertificate, validationAuthority, "--ignore-not-found")
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(3*time.Minute))
	f.ApplyManifest(ctx, "validation-cert.yaml", map[string]string{"NAMESPACE": OperatorNamespace})
	_, err = f.Kubectl(ctx, "-n", OperatorNamespace, "wait", "certificates.cert-manager.io/"+validationCertificate, "--for=condition=Ready", "--timeout=3m")
	Expect(err).NotTo(HaveOccurred())
	authority := filepath.Join(GinkgoT().TempDir(), "ca.crt")
	Expect(os.WriteFile(authority, f.validationSecret(ctx).Data["ca.crt"], 0o600)).To(Succeed())

	f.restoreOperatorSettings(ctx)
	f.InstallOperatorChart(ctx, f.OperatorVersion, "--reuse-values", "--force-conflicts", "--set", "dorisOperator.validationWebhook.enabled=true",
		"--set", "dorisOperator.validationWebhook.tlsSecretName="+validationCertificate, "--set-file", "dorisOperator.validationWebhook.caBundle="+authority)
}

// restoreOperatorSettings has Helm return to the settings of now at the end of the test.
func (f *Framework) restoreOperatorSettings(ctx context.Context) {
	GinkgoHelper()
	out, err := f.Helm(ctx, "history", operatorName, "-n", OperatorNamespace, "--max", "1", "-o", "json")
	Expect(err).NotTo(HaveOccurred(), "only for an Operator that Helm manages")
	var releases []struct{ Revision int }
	Expect(json.Unmarshal([]byte(out), &releases)).To(Succeed())
	Expect(releases).To(HaveLen(1))
	DeferCleanup(func(ctx SpecContext) {
		_, err := f.Helm(ctx, "rollback", operatorName, fmt.Sprint(releases[0].Revision), "-n", OperatorNamespace, "--force-conflicts", "--wait", "--timeout", "3m")
		Expect(err).NotTo(HaveOccurred())
		f.WaitOperatorLeads(ctx)
	}, NodeTimeout(8*time.Minute))
}

func (f *Framework) validationSecret(ctx context.Context) *corev1.Secret {
	GinkgoHelper()
	secret := &corev1.Secret{}
	Expect(f.Client.Get(ctx, client.ObjectKey{Namespace: OperatorNamespace, Name: validationCertificate}, secret)).To(Succeed())
	return secret
}

// RenewValidationCertificate has cert-manager sign a new certificate, and waits
// until the running Operator answers with it.
func (f *Framework) RenewValidationCertificate(ctx context.Context) {
	GinkgoHelper()
	old, err := serialNumber(f.validationSecret(ctx))
	Expect(err).NotTo(HaveOccurred())
	Expect(f.servedSerialNumber(ctx)).To(Equal(old), "the Operator answers with the first certificate")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: OperatorNamespace, Name: validationCertificate}}
	Expect(f.Client.Delete(ctx, secret)).To(Succeed())
	started := time.Now()
	Eventually(ctx, func() (string, error) {
		if err := f.Client.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
			return old, client.IgnoreNotFound(err)
		}
		return serialNumber(secret)
	}).WithTimeout(time.Minute).WithPolling(poll).ShouldNot(Equal(old), "a new certificate in the Secret")
	renewed, err := serialNumber(secret)
	Expect(err).NotTo(HaveOccurred())
	Eventually(ctx, func() (string, error) { return f.servedSerialNumber(ctx) }).
		WithTimeout(5*time.Minute).WithPolling(5*time.Second).Should(Equal(renewed), "the Operator answers with the new certificate")
	AddReportEntry("seconds until the Operator uses the new certificate", int(time.Since(started).Seconds()))
}

// serialNumber returns the serial number of the certificate in a TLS Secret as
// openssl prints it.
func serialNumber(secret *corev1.Secret) (string, error) {
	block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
	if block == nil {
		return "", fmt.Errorf("secret %s has no certificate", secret.Name)
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%X", certificate.SerialNumber.Bytes()), nil
}

// servedSerialNumber returns the serial number of the certificate that the
// Operator shows to clients.
func (f *Framework) servedSerialNumber(ctx context.Context) (string, error) {
	const script = `openssl s_client -connect "$1" < /dev/null 2> /dev/null | openssl x509 -noout -serial`
	out, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "exec", clientPod, "--", "bash", "-c", script, "openssl", "doris-operator-service."+OperatorNamespace+":443")
	return strings.TrimPrefix(strings.TrimSpace(out), "serial="), err
}
