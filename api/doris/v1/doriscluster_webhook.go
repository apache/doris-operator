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

/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	"context"
	"fmt"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"strings"
)

// log is for logging in this package.

func (r *DorisCluster) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithDefaulter(r).
		WithValidator(r).
		Complete()
}

// +kubebuilder:unnamedwatches:path=/mutate-doris-selectdb-com-v1-doriscluster,mutating=true,failurePolicy=ignore,sideEffects=None,groups=doris.selectdb.com,resources=dorisclusters,verbs=create;update;delete,versions=v1,name=mdoriscluster.kb.io,admissionReviewVersions=v1
var _ webhook.CustomDefaulter = &DorisCluster{}

// Default implements webhook.Defaulter so a unnamedwatches will be registered for the type
func (r *DorisCluster) Default(ctx context.Context, obj runtime.Object) error {
	klog.Infof("mutatingwebhook mutate doriscluster name=%s.", r.Name)
	// TODO(user): fill in your defaulting logic.
	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
//+kubebuilder:unnamedwatches:path=/validate-doris-selectdb-com-v1-doriscluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=doris.selectdb.com,resources=dorisclusters,verbs=create;update,versions=v1,name=vdoriscluster.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &DorisCluster{}

// ValidateCreate implements webhook.Validator so a unnamedwatches will be registered for the type
func (r *DorisCluster) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	cluster, ok := obj.(*DorisCluster)
	if !ok {
		return nil, fmt.Errorf("expected a DorisCluster but got %T", obj)
	}
	klog.Info("validate create", "name", cluster.Name)

	if errs := cluster.validateConfiguration(); len(errs) != 0 {
		return nil, kerrors.NewAggregate(errs)
	}

	return nil, nil
}

// ValidateUpdate implements webhook.Validator so a unnamedwatches will be registered for the type
func (r *DorisCluster) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	cluster, ok := newObj.(*DorisCluster)
	if !ok {
		return nil, fmt.Errorf("expected a DorisCluster but got %T", newObj)
	}
	klog.Info("validate update", "name", cluster.Name)
	var errors []error
	errors = append(errors, cluster.validateConfiguration()...)
	// Without electionNumber, a cluster with one or two FEs is below the default. It works,
	// and the creation accepts it, so later changes of anything else have to pass as well,
	// such as the annotations that the Operator adds.
	if fe := cluster.Spec.FeSpec; fe != nil && fe.Replicas != nil && *fe.Replicas < cluster.GetElectionNumber() && !keepsFENumbers(oldObj, cluster) {
		errors = append(errors, fmt.Errorf("'feSpec.replicas' error: replicas = %d is less than electionNumber = %d, the number of FEs that vote (%d if it is not set). Set electionNumber in feSpec as well",
			*fe.Replicas, cluster.GetElectionNumber(), DefaultFeElectionNumber))
	}

	if len(errors) != 0 {
		return nil, kerrors.NewAggregate(errors)
	}

	if old, ok := oldObj.(*DorisCluster); ok && old != nil && old.Spec.FeSpec != nil && cluster.Spec.FeSpec == nil {
		return admission.Warnings{"Removing spec.feSpec deletes the managed FE StatefulSet and both FE Services. Verify that clients and remaining components can reach another FE."}, nil
	}
	return nil, nil
}

// keepsFENumbers reports whether an update leaves the number of FEs and of those that vote alone.
func keepsFENumbers(oldObj runtime.Object, cluster *DorisCluster) bool {
	old, ok := oldObj.(*DorisCluster)
	return ok && old != nil && old.Spec.FeSpec != nil && old.Spec.FeSpec.Replicas != nil &&
		*old.Spec.FeSpec.Replicas == *cluster.Spec.FeSpec.Replicas && old.GetElectionNumber() == cluster.GetElectionNumber()
}

// ValidateDelete implements webhook.Validator so a unnamedwatches will be registered for the type
func (r *DorisCluster) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	klog.Info("validate delete", "name", r.Name)

	// TODO(user): fill in your validation logic upon object deletion.
	return nil, nil
}

func (r *DorisCluster) validateConfiguration() []error {
	errs := r.validateManagementUser()
	check := func(field string, p *PodExtensions) {
		if err := p.ValidatePodExtensions(field); err != nil {
			errs = append(errs, err)
		}
	}
	if fe := r.Spec.FeSpec; fe != nil {
		check("spec.feSpec", &fe.PodExtensions)
	}
	if be := r.Spec.BeSpec; be != nil {
		check("spec.beSpec", &be.PodExtensions)
	}
	if cn := r.Spec.CnSpec; cn != nil {
		check("spec.cnSpec", &cn.PodExtensions)
	}
	if broker := r.Spec.BrokerSpec; broker != nil {
		check("spec.brokerSpec", &broker.PodExtensions)
	}
	return errs
}

func (r *DorisCluster) validateManagementUser() []error {
	if err := ValidateAuthSecretProviderClass(r.Spec.AuthSecretProviderClass, r.Spec.AuthSecret, r.Spec.AdminUser != nil); err != nil {
		return []error{err}
	}
	if r.Spec.AdminUser == nil || !strings.EqualFold(r.Spec.AdminUser.Name, "admin") {
		return nil
	}

	return []error{fmt.Errorf("'adminUser.name' error: admin is not supported as management user, use root or a dedicated user with NODE_PRIV")}
}

// ValidateAuthSecretProviderClass is shared by admission and rendering, including
// clusters where the webhook is disabled. Keep existing non-CSI sources unchanged.
func ValidateAuthSecretProviderClass(class, secret string, hasAdminUser bool) error {
	if class == "" {
		return nil
	}
	if secret != "" || hasAdminUser {
		return fmt.Errorf("spec.authSecretProviderClass cannot be combined with spec.authSecret or spec.adminUser")
	}
	if len(validation.IsDNS1123Subdomain(class)) != 0 {
		return fmt.Errorf("spec.authSecretProviderClass must name a SecretProviderClass in the cluster namespace")
	}
	return nil
}
