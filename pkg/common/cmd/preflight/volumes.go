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

package preflight

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	operatorresource "github.com/apache/doris-operator/pkg/common/utils/resource"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const probeMountPath = "/doris-preflight-volume"

func (r *report) checkVolume(ctx context.Context, p probeRunner, c component, template corev1.PersistentVolumeClaim) {
	check := c.name + " volume " + template.Name
	spec := *template.Spec.DeepCopy()
	if spec.VolumeName != "" || spec.Selector != nil || spec.DataSource != nil || spec.DataSourceRef != nil ||
		ptr.Deref(spec.VolumeMode, corev1.PersistentVolumeFilesystem) != corev1.PersistentVolumeFilesystem ||
		hasStorageAnnotations(template.Annotations) {
		r.add(pending, check, "requires a storage-specific test for this claim; verify the target UID/GID can access it")
		return
	}
	class, err := resolveStorageClass(ctx, p.api, spec.StorageClassName)
	if err != nil {
		r.add(pending, check, "%v", err)
		return
	}
	if class.Provisioner == "kubernetes.io/no-provisioner" || ptr.Deref(class.ReclaimPolicy, corev1.PersistentVolumeReclaimDelete) != corev1.PersistentVolumeReclaimDelete {
		r.add(pending, check, "StorageClass %s does not provide disposable dynamically provisioned volumes with reclaim policy Delete", class.Name)
		return
	}
	spec.StorageClassName = &class.Name
	size := resource.MustParse("1Gi")
	if requested := spec.Resources.Requests[corev1.ResourceStorage]; requested.Sign() > 0 && requested.Cmp(size) < 0 {
		size = requested
	}
	spec.Resources = corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "doris-preflight-", Namespace: c.namespace,
			Labels: map[string]string{"app.kubernetes.io/name": "doris-preflight"}},
		Spec: spec,
	}
	// The claim slot is separate from the Pod slots that the probes on the
	// claim take, so that a claim never waits for itself.
	release, err := p.claims.acquire(ctx)
	if err != nil {
		r.probeFailure(check, err, false)
		return
	}
	defer release()
	if err := p.create(ctx, claim, time.Now().Add(p.timeout)); err != nil {
		r.probeFailure(check, fmt.Errorf("provision disposable %s claim: %w", size.String(), err), false)
		return
	}
	defer func() {
		if err := p.cleanup(ctx, claim); err != nil {
			r.probeFailure(check, err, false)
		}
		p.claims.removed()
	}()
	write := "umask 077; printf 'doris-preflight\\n' > /doris-preflight-volume/probe; id -u; id -g"
	read := "test \"$(id -u)\" = \"$1\"; test \"$(id -g)\" = \"$2\"; test \"$(cat /doris-preflight-volume/probe)\" = doris-preflight; printf 'append\\n' >> /doris-preflight-volume/probe"
	mountedProbe := func(script string, args ...string) *corev1.Pod {
		pod := c.probePod(script, args...)
		pod.Spec.Volumes = []corev1.Volume{{Name: "probe", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name},
		}}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "probe", MountPath: probeMountPath}}
		return pod
	}
	log, node, err := p.runPod(ctx, mountedProbe(write))
	if err != nil {
		var exit probeExitError
		r.probeFailure(check, fmt.Errorf("write to disposable claim on %s: %w", class.Name, err), errors.As(err, &exit))
		return
	}
	id, err := parseRuntimeID(log)
	if err != nil {
		r.probeFailure(check, err, false)
		return
	}
	uid, gid := configuredRuntimeIDs(c.template.Spec)
	if !id.matches(uid, gid) {
		r.add(blocked, check, "disposable claim was written by %d:%d, which differs from the configured identity", id.uid, id.gid)
		return
	}
	if node == "" {
		r.add(pending, check, "could not identify the node that mounted the disposable claim")
		return
	}
	second := mountedProbe(read, strconv.FormatInt(id.uid, 10), strconv.FormatInt(id.gid, 10))
	pinNode(&second.Spec, node)
	if _, _, err := p.runPod(ctx, second); err != nil {
		var exit probeExitError
		r.probeFailure(check, fmt.Errorf("remount disposable claim on %s as %d:%d: %w", class.Name, id.uid, id.gid, err), errors.As(err, &exit))
		return
	}
	r.add(passed, check, "wrote, remounted and appended a disposable %s claim as %d:%d on %s", size.String(), id.uid, id.gid, node)
}

func hasStorageAnnotations(annotations map[string]string) bool {
	for key := range annotations {
		switch key {
		case operatorresource.PVCManagerAnnotationApache, operatorresource.PVCManagerAnnotationLegacy, dorisv1.ComponentResourceHash:
			// Operator tracking metadata is not part of provisioning.
		default:
			return true
		}
	}
	return false
}

func resolveStorageClass(ctx context.Context, api client.Reader, name *string) (*storagev1.StorageClass, error) {
	if name != nil {
		if *name == "" {
			return nil, fmt.Errorf("an explicitly empty storageClassName uses static provisioning")
		}
		var class storagev1.StorageClass
		if err := api.Get(ctx, client.ObjectKey{Name: *name}, &class); err != nil {
			return nil, fmt.Errorf("read StorageClass API (%s)", apiReason(err))
		}
		return &class, nil
	}
	var classes storagev1.StorageClassList
	if err := api.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("read StorageClass API (%s)", apiReason(err))
	}
	var chosen *storagev1.StorageClass
	for i := range classes.Items {
		class := &classes.Items[i]
		if class.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" ||
			class.Annotations["storageclass.beta.kubernetes.io/is-default-class"] == "true" {
			if chosen != nil {
				return nil, fmt.Errorf("multiple default StorageClasses; specify the intended class explicitly")
			}
			chosen = class
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("no default StorageClass; specify storageClassName")
	}
	return chosen, nil
}

func (r *report) checkDependencies(ctx context.Context, p probeRunner, ms component, fdb *dv1.FDB, configMaps map[client.ObjectKey]*corev1.ConfigMap, storageEndpoint string, live bool) {
	live = live && len(ms.template.Spec.Containers) > 0 && ms.template.Spec.Containers[0].Image != ""
	// The endpoint probes run in parallel; the other results keep their place.
	var checks []func(*report)
	add := func(status, check, format string, args ...any) {
		checks = append(checks, func(r *report) { r.add(status, check, format, args...) })
	}
	probe := func(check, endpoint string) {
		checks = append(checks, func(r *report) { r.checkEndpoint(ctx, p, ms, check, endpoint, live) })
	}
	address := fdb.Address
	if address == "" && fdb.ConfigMapNamespaceName.Name != "" {
		ref := fdb.ConfigMapNamespaceName
		if ref.Namespace == "" {
			ref.Namespace = ms.namespace
		}
		cm, err := getConfigMap(ctx, p.api, configMaps, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name})
		if err != nil {
			add(pending, "FoundationDB", "cannot load coordinator ConfigMap (%s)", apiReason(err))
		} else {
			address = cm.Data["cluster-file"]
			if address == "" {
				address = cm.Data["fdb.cluster"]
			}
		}
	}
	if address == "" {
		add(pending, "FoundationDB", "verify the configured connection string and coordinator reachability")
	} else if _, hosts, ok := strings.Cut(strings.TrimSpace(address), "@"); !ok || hosts == "" {
		add(blocked, "FoundationDB", "invalid coordinator connection string")
	} else {
		for _, host := range strings.Split(hosts, ",") {
			probe("FoundationDB", strings.TrimSuffix(strings.TrimSpace(host), ":tls"))
		}
	}
	if storageEndpoint == "" {
		add(pending, "object storage", "provide --storage-endpoint for a network probe or verify access from the target namespace")
	} else if endpoint, err := normalizedEndpoint(storageEndpoint); err != nil {
		add(blocked, "object storage", "%v", err)
	} else {
		probe("object storage", endpoint)
	}
	add(advice, "disaggregated dependencies", "check FoundationDB health and Storage Vault read/write permissions with the deployment identity before using the cluster")
	r.parallel(checks...)
}

func normalizedEndpoint(value string) (string, error) {
	if !strings.Contains(value, "://") {
		if host, port, err := net.SplitHostPort(value); err == nil && validProbeHost(host) && validPort(port) {
			return value, nil
		}
		return "", fmt.Errorf("expected an HTTP(S) URL or host:port")
	}
	u, err := url.Parse(value)
	if err != nil || !validProbeHost(u.Hostname()) || u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("expected an HTTP(S) URL or host:port")
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	if !validPort(port) {
		return "", fmt.Errorf("invalid endpoint port")
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

func validProbeHost(host string) bool {
	return net.ParseIP(host) != nil || len(validation.IsDNS1123Subdomain(strings.ToLower(strings.TrimSuffix(host, ".")))) == 0
}

func validPort(value string) bool {
	port, err := strconv.ParseUint(value, 10, 16)
	return err == nil && port > 0
}

func (r *report) checkEndpoint(ctx context.Context, p probeRunner, ms component, check, endpoint string, live bool) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || !validProbeHost(host) || !validPort(port) {
		r.add(blocked, check, "invalid dependency host:port")
		return
	}
	if !live {
		r.add(pending, check, "%s configured; use --probe to test DNS and TCP reachability", endpoint)
		return
	}
	pod := ms.probePod("exec 3<>/dev/tcp/\"$1\"/\"$2\"", host, port)
	pod.Spec.Containers[0].Command[0] = "/bin/bash"
	if _, _, err := p.runPod(ctx, pod); err != nil {
		r.probeFailure(check, fmt.Errorf("DNS/TCP reachability for %s: %w", endpoint, err), false)
		return
	}
	r.add(passed, check, "%s reachable from the probe Pod", endpoint)
}
