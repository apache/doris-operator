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

package resource

import (
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const managementMountRoot = "/var/run/doris-operator/management"

// ManagementClass returns the cluster kind and validated node class without
// reading credentials. The kind comes from the concrete type, never TypeMeta.
func ManagementClass(cluster client.Object) (kind, class string, err error) {
	switch c := cluster.(type) {
	case *dorisv1.DorisCluster:
		kind, class = "DorisCluster", c.Spec.AuthSecretProviderClass
		err = dorisv1.ValidateAuthSecretProviderClass(class, c.Spec.AuthSecret, c.Spec.AdminUser != nil)
	case *dv1.DorisDisaggregatedCluster:
		kind, class = "DorisDisaggregatedCluster", c.Spec.AuthSecretProviderClass
		err = dorisv1.ValidateAuthSecretProviderClass(class, c.Spec.AuthSecret, c.Spec.AdminUser != nil)
	default:
		err = fmt.Errorf("unsupported cluster type for spec.authSecretProviderClass")
	}
	return kind, class, condition.Block(condition.ReasonInvalidConfiguration, err)
}

// ReadManagementCSI reads the administrator's binding afresh for each SQL
// operation. The Operator and the nodes can use different namespaced classes.
func ReadManagementCSI(cluster client.Object) (string, string, error) {
	return readManagementCSI(managementMountRoot, cluster)
}

func readManagementCSI(root string, cluster client.Object) (string, string, error) {
	kind, class, err := ManagementClass(cluster)
	if err != nil {
		return "", "", err
	}
	ns, name := cluster.GetNamespace(), cluster.GetName()
	if class == "" || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return "", "", fmt.Errorf("invalid cluster identity or missing spec.authSecretProviderClass")
	}
	// Report only the binding and field, never file contents or provider errors.
	fail := func(reason string) (string, string, error) {
		return "", "", condition.Block(condition.ReasonInvalidConfiguration,
			fmt.Errorf("Operator management CSI binding for %s %s/%s (authSecretProviderClass %s): %s", kind, ns, name, class, reason))
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fail("missing or inaccessible mount")
	}
	dir := filepath.Join(root, kind, ns, name, class)
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir {
		return fail("missing or inaccessible mount")
	}
	if _, err := os.Lstat(filepath.Join(dir, "passwordHash")); !os.IsNotExist(err) {
		return fail("provide a plaintext password file and omit passwordHash")
	}

	// CSI uses symlinks into a versioned directory. Resolve both before
	// reading so a rotation cannot combine two different projections.
	userFile, err := filepath.EvalSymlinks(filepath.Join(dir, "username"))
	if err != nil || !strings.HasPrefix(userFile, dir+string(filepath.Separator)) {
		return fail("missing or unreadable username file")
	}
	passFile, err := filepath.EvalSymlinks(filepath.Join(dir, "password"))
	if err != nil || filepath.Dir(userFile) != filepath.Dir(passFile) {
		return fail("missing password file or inconsistent projection")
	}
	user, ok := managementField(userFile)
	if !ok || strings.EqualFold(user, "admin") || strings.Contains(user, ":") {
		return fail("invalid username file, use root or a dedicated user with NODE_PRIV")
	}
	password, ok := managementField(passFile)
	if !ok {
		return fail("invalid or unreadable password file")
	}
	return user, password, nil
}

func managementField(file string) (string, bool) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(file)
	// Keep the same contract as the image's shell entrypoint and startup check.
	value := strings.TrimSuffix(string(data), "\n")
	return value, err == nil && value != "" && !strings.ContainsAny(value, "\x00 \t\r\n\v\f")
}

//go:embed management.sh
var managementCheck string

// MountManagementCSI runs after the built-in initializers and helpers have
// selected their volumes. Only the main Doris container gets the login files.
func MountManagementCSI(st *appsv1.StatefulSet, cluster client.Object) error {
	_, class, err := ManagementClass(cluster)
	if err != nil || class == "" {
		return err
	}
	conflict := func(what string) error {
		return condition.Block(condition.ReasonInvalidConfiguration, fmt.Errorf("spec.authSecretProviderClass conflicts with %s", what))
	}
	pod := &st.Spec.Template.Spec
	for _, v := range pod.Volumes {
		if v.Name == auth_volume_name {
			return conflict("volume name " + auth_volume_name)
		}
	}
	for _, claim := range st.Spec.VolumeClaimTemplates {
		if claim.Name == auth_volume_name {
			return conflict("claim name " + auth_volume_name)
		}
	}
	main := &pod.Containers[0]
	for _, m := range main.VolumeMounts {
		p := path.Clean(m.MountPath)
		if p == "/" || p == basic_auth_path || strings.HasPrefix(p, basic_auth_path+"/") || strings.HasPrefix(basic_auth_path, p+"/") {
			return conflict("an existing mount at or overlapping " + basic_auth_path)
		}
	}
	for _, env := range main.Env {
		if env.Name == ADMIN_USER || env.Name == ADMIN_PASSWD {
			return conflict("the " + env.Name + " environment variable")
		}
	}

	pod.Volumes = append(pod.Volumes, SecretProviderClassVolume(auth_volume_name, class))
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: auth_volume_name, MountPath: basic_auth_path, ReadOnly: true})
	// Check on every container start, including restarts in the same Pod.
	main.Command = append([]string{"/bin/bash", "-ec", managementCheck, "check-management-credentials"}, main.Command...)
	return nil
}

func SecretProviderClassVolume(name, class string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: "secrets-store.csi.k8s.io", ReadOnly: ptr.To(true),
		VolumeAttributes: map[string]string{"secretProviderClass": class},
	}}}
}
