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
	"errors"
	"fmt"
	"slices"
	"strings"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/condition"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeuser"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
)

// addClusterConditions repeats what the Operator reports in the status of
// the existing cluster: a component that waits or is blocked, a PVC permission
// migration in progress, and a Pod that cannot use its PVCs. The Operator writes
// these messages without manifest values.
func (r *report) addClusterConditions(cluster *unstructured.Unstructured) {
	conditions, _, _ := unstructured.NestedSlice(cluster.Object, "status", "conditions")
	for _, raw := range conditions {
		c, _ := raw.(map[string]interface{})
		kind, _ := c["type"].(string)
		status, _ := c["status"].(string)
		reason, _ := c["reason"].(string)
		if (kind == condition.Reconciled && status == "False") ||
			(kind == condition.VolumePermissionMigration && (status == "True" || reason == condition.ReasonMigrationPodWaiting)) {
			message, _ := c["message"].(string)
			r.add(advice, "cluster status", "the Operator reports %s=%s (%s): %s", kind, status, reason, message)
		}
	}
}

type initializerDetails struct {
	Name        string `json:"name"`
	UID         *int64 `json:"uid,omitempty"`
	Privileged  bool   `json:"privileged"`
	Restartable bool   `json:"restartable,omitempty"`
}

type templateDetails struct {
	StatefulSet    string                             `json:"statefulSet"`
	Source         *runtimeuser.IdentityEvidence      `json:"source,omitempty"`
	Target         *runtimeuser.IdentityEvidence      `json:"target,omitempty"`
	MainUID        *int64                             `json:"runAsUser,omitempty"`
	MainGID        *int64                             `json:"runAsGroup,omitempty"`
	Privileged     bool                               `json:"privileged"`
	Initializers   []initializerDetails               `json:"initializers"`
	SystemInit     string                             `json:"systemInitMode,omitempty"`
	Startup        string                             `json:"beStartupChecks,omitempty"`
	Migration      string                             `json:"volumePermissionMigration"`
	DeclaredSource *v1.VolumePermissionIdentity       `json:"declaredSource,omitempty"`
	DeclaredTarget *v1.VolumePermissionIdentity       `json:"declaredTarget,omitempty"`
	FSGroup        *int64                             `json:"fsGroup,omitempty"`
	PVCs           []runtimeuser.PVCMigrationProgress `json:"pvcs,omitempty"`
}

func (r *report) addTemplate(c component) {
	pod := &c.template.Spec
	uid, gid := configuredRuntimeIDs(*pod)
	main := pod.Containers[0].SecurityContext
	d := &templateDetails{StatefulSet: c.statefulSet.Name, Source: c.source, Target: c.target, MainUID: uid, MainGID: gid,
		Privileged: main != nil && ptr.Deref(main.Privileged, false), Initializers: make([]initializerDetails, 0, len(pod.InitContainers)),
		Migration: "Auto", SystemInit: c.systemInit.Mode, Startup: c.startupChecks, PVCs: c.progress}
	if c.migration != nil {
		d.Migration = ptr.Deref(c.migration.Mode, "Auto")
		d.DeclaredSource, d.DeclaredTarget = c.migration.Source, c.migration.Target
	}
	if pod.SecurityContext != nil {
		d.FSGroup = pod.SecurityContext.FSGroup
	}
	var names []string
	for _, init := range pod.InitContainers {
		entry := initializerDetails{Name: init.Name, Restartable: ptr.Deref(init.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways}
		if pod.SecurityContext != nil {
			entry.UID = pod.SecurityContext.RunAsUser
		}
		if init.SecurityContext != nil {
			if init.SecurityContext.RunAsUser != nil {
				entry.UID = init.SecurityContext.RunAsUser
			}
			entry.Privileged = ptr.Deref(init.SecurityContext.Privileged, false)
		}
		d.Initializers = append(d.Initializers, entry)
		names = append(names, init.Name)
	}
	identity := "image default"
	if d.Target != nil {
		identity = fmt.Sprintf("%d:%d (%s)", d.Target.UID, d.Target.GID, d.Target.Origin)
	} else if uid != nil && gid != nil {
		identity = fmt.Sprintf("%d:%d (existing template)", *uid, *gid)
	}
	message := fmt.Sprintf("%s runs as %s. Volume mode %s", d.StatefulSet, identity, d.Migration)
	if len(names) != 0 {
		message += ". Init containers " + strings.Join(names, ", ")
	}
	if d.Source != nil {
		message += fmt.Sprintf(". Previous identity %d:%d (%s)", d.Source.UID, d.Source.GID, d.Source.Origin)
	}
	*r = append(*r, finding{Status: advice, Check: c.name + " final template", Message: message, Details: d})
	for _, pvc := range d.PVCs {
		r.add(advice, c.name+" PVC progress", "%s UID=%s ordinal=%d phase=%s revision=%s", pvc.Claim, pvc.UID, pvc.Ordinal, pvc.Phase, pvc.Revision)
	}
	if c.progressErr != nil {
		r.add(pending, c.name+" PVC progress", "could not verify the Operator's migration ledger")
	}
	if d.Migration == "VerifyOnly" && d.FSGroup != nil {
		r.add(advice, c.name+" PVC permissions", "configured fsGroup %d can still cause volume ownership changes by Kubernetes or the CSI driver", *d.FSGroup)
	}
}

// addClaims reports volumes in the cluster spec that differ from the existing
// claims. The Operator reports the same message in the status of the cluster.
func (r *report) addClaims(c component) {
	check := c.name + " existing claims"
	classified, held := condition.From(c.claimErr)
	switch {
	case held && classified.Waiting:
		r.add(pending, check, "%v", c.claimErr)
	case held:
		r.add(blocked, check, "%v", c.claimErr)
	case c.claimErr != nil:
		r.add(pending, check, "cannot read the existing claims (%s)", apiReason(c.claimErr))
	case c.claimSize != "":
		r.add(advice, check, "%s", c.claimSize)
	}
}

func (r *report) renderFailure(check string, err error) {
	var cleanup cleanupError
	var shutdown *resource.BEShutdownSettingError
	var conflict *dv1.ServiceNameConflict
	var copies *resource.ConfigCopyError
	var unreadable *resource.UnreadableSettingError
	var mounts *resource.MountConflict
	classified, held := condition.From(err)
	switch {
	case errors.As(err, &copies):
		r.add(blocked, check, "%s", copies)
	case errors.As(err, &mounts):
		r.add(blocked, check, "%v", err)
	case held && classified.Reason == "WaitSharedPVC":
		r.add(pending, check, "create the referenced shared PVC in the cluster namespace")
	case held && (classified.Reason == "SharedStorageMigrationRequired" || classified.Reason == "StorageMigrationRequired"):
		r.add(blocked, check, "verify existing PVC data and migrate storage before changing the mount layout")
	case errors.As(err, &conflict):
		r.add(blocked, check, "%s", conflict)
	case errors.As(err, &shutdown):
		r.add(blocked, check, "%s", shutdown)
	case errors.As(err, &unreadable):
		r.add(blocked, check, "%v", err)
	case errors.As(err, &cleanup):
		r.add(blocked, check, "%v", cleanup)
	case errors.Is(err, errIdentityEvidence):
		r.identityFailure(check, err)
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err), apierrors.IsNotFound(err):
		r.add(pending, check, "required live configuration could not be read (%s)", apiReason(err))
	default:
		// Controller errors for configuration files or API admission can
		// include supplied values. Report only known safe failure categories.
		message := err.Error()
		for _, reason := range []struct{ keyword, text string }{
			// These errors quote the annotation value, which can contain a later keyword.
			{"invalid " + feheap.PolicyAnnotation, "the " + feheap.PolicyAnnotation + " annotation must be auto or legacy"},
			{"invalid " + runtimeconfig.PolicyAnnotation, "the " + runtimeconfig.PolicyAnnotation + " annotation must be auto, legacy, enabled or disabled"},
			{"shared PVC", "use a separate shared PVC name and filesystem directory outside data, metadata and managed mounts"},
			{"shared volume", "use a unique shared volume name and a separate directory"},
			{"volumePermissionMigration.", "volumePermissionMigration conflicts with the resolved identity or contains an invalid direction"},
			{"VerifyOnly", "the PVC direction or ownership evidence is incompatible with the requested migration; check the migration ledger and VerifyOnly fields"},
			{"PVC permission migration", "PVC ownership evidence or migration progress rejects the requested template; check the Operator migration ledger"},
			{"HelperConfigInvalid", "helper configuration is incompatible with the selected runtime identity, platform, or mounts"},
			{"must not be privileged", "a non-root Doris main container cannot be privileged; remove containerSecurityContext.privileged and use enableWorkloadGroup for CPU control"},
			{"runAsNonRoot", "the resolved identity conflicts with runAsNonRoot"},
			{"systemInitMode", "systemInitMode value or its combination with skipDefaultSystemInit is invalid"},
			{"SKIP_CHECK_ULIMIT", "the configuration skips BE startup checks in a mode that requires them"},
			{"authSecretProviderClass", "check the authSecretProviderClass name, conflicting management credentials and /etc/basic_auth mounts"},
			{"initialRootPasswordSecretProviderClass conflicts", "remove initial_root_password from fe.conf before using initialRootPasswordSecretProviderClass"},
			{"initialRootPasswordSecretProviderClass", "check the initialRootPasswordSecretProviderClass name and the FE configuration mounts and paths"},
			{"FDB", "verify the FoundationDB coordinator configuration or FDB ConfigMap"},
			{"runtime configuration", "runtime configuration persistence cannot be prepared with the requested volume configuration"},
		} {
			if strings.Contains(message, reason.keyword) {
				r.add(blocked, check, "%s", reason.text)
				return
			}
		}
		r.add(blocked, check, "the Operator rejected the candidate template; inspect the component configuration")
	}
}

// identityFailure reports an image identity probe that did not finish. The
// Operator runs its own probe with the same image and security context in
// the same namespace, so a Pod Security rejection or a runAsNonRoot conflict
// blocks the cluster as well.
func (r *report) identityFailure(check string, err error) {
	// The Operator names the probe of the previous image of a migration.
	previous := strings.Contains(err.Error(), "source runtime identity for ")
	probe := "image identity probe"
	if previous {
		probe = "identity probe of the previous image"
	}
	var status apierrors.APIStatus
	var conflict nonRootConflict
	if errors.As(err, &status) && apierrors.IsForbidden(err) {
		if level, controls, ok := podSecurityViolation(status.Status().Message); ok {
			fix := "for a non-root image, set Pod-level runAsNonRoot: true or declare runAsUser and runAsGroup"
			switch {
			case previous:
				fix = "declare the previous identity as volumePermissionMigration.source with mode VerifyOnly, or use a less strict Pod Security level"
			case strings.HasPrefix(level, "restricted"):
				fix += "; a root image cannot run where Pod Security enforces restricted"
			}
			r.add(blocked, check, "the %s violates Pod Security %q (%s), and so does the Operator's probe; %s", probe, level, strings.Join(controls, ", "), fix)
			return
		}
	}
	if errors.As(err, &conflict) {
		r.add(blocked, check, "the %s did not start: %v", probe, conflict)
		return
	}
	message := "image runtime identity could not be verified; supply explicit UID/GID or verify the image probe and pull access"
	var failed identityProbeError
	if errors.As(err, &failed) {
		message += " (probe: " + failed.cause.Error() + ")"
	}
	r.add(pending, check, "%s", message)
}

func hasHelper(spec corev1.PodSpec) bool {
	return slices.ContainsFunc(spec.InitContainers, func(init corev1.Container) bool {
		return init.Name == "doris-cgroup-helper" && ptr.Deref(init.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways
	})
}
