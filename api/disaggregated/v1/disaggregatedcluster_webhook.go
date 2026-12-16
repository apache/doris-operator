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

package v1

import (
	"context"
	"fmt"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"strings"
)

// log is for logging in this package.
func (ddc *DorisDisaggregatedCluster) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(ddc).
		WithDefaulter(ddc).
		WithValidator(ddc).
		Complete()
}

// +kubebuilder:unnamedwatches:path=/mutate-disaggregated-doris-com-v1-dorisdisaggregatedcluster,mutating=true,failurePolicy=ignore,sideEffects=None,groups=disaggregated.cluster.doris.com,resources=dorisdisaggregatedclusters,verbs=create;update;delete,versions=v1,name=mdorisdisaggregatedcluster.kb.io,admissionReviewVersions=v1
var _ webhook.CustomDefaulter = &DorisDisaggregatedCluster{}

// Default implements webhook.Defaulter so a unnamedwatches will be registered for the type
func (ddc *DorisDisaggregatedCluster) Default(ctx context.Context, obj runtime.Object) error {
	klog.Infof("disaggregatedwebhook mutate disaggregated doris cluster name=%s.", ddc.Name)
	// TODO(user): fill in your defaulting logic.
	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// +kubebuilder:unnamedwatches:path=/validate-disaggregated-doris-com-v1-dorisdisaggregatedcluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=disaggregated.cluster.doris.com,resources=dorisdisaggregatedclusters,verbs=create;update,versions=v1,name=vdorisdisaggregatedcluster.kb.io,admissionReviewVersions=v1
var _ webhook.CustomValidator = &DorisDisaggregatedCluster{}

// ValidateCreate implements webhook.Validator so a unnamedwatches will be registered for the type
func (ddc *DorisDisaggregatedCluster) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	cluster, ok := obj.(*DorisDisaggregatedCluster)
	if !ok {
		return nil, fmt.Errorf("expected a DorisDisaggregatedCluster but got %T", obj)
	}
	klog.Info("validate create", "name", cluster.Name)

	if errs := cluster.validate(nil); len(errs) != 0 {
		return nil, kerrors.NewAggregate(errs)
	}

	return nil, nil
}

// ValidateUpdate implements webhook.Validator so a unnamedwatches will be registered for the type
func (ddc *DorisDisaggregatedCluster) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	cluster, ok := newObj.(*DorisDisaggregatedCluster)
	if !ok {
		return nil, fmt.Errorf("expected a DorisDisaggregatedCluster but got %T", newObj)
	}
	klog.Info("validate update", "name", cluster.Name)

	previous, ok := oldObj.(*DorisDisaggregatedCluster)
	if !ok {
		return nil, fmt.Errorf("expected a previous DorisDisaggregatedCluster but got %T", oldObj)
	}
	if errs := cluster.validate(previous); len(errs) != 0 {
		return nil, kerrors.NewAggregate(errs)
	}

	return nil, nil
}

// ValidateDelete implements webhook.Validator so a unnamedwatches will be registered for the type
func (ddc *DorisDisaggregatedCluster) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	klog.Info("validate delete", "name", ddc.Name)

	// TODO(user): fill in your validation logic upon object deletion.
	return nil, nil
}

func (ddc *DorisDisaggregatedCluster) validate(previous *DorisDisaggregatedCluster) []error {
	var errs []error
	if err := ddc.ServiceNameConflicts(previous).First(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, ddc.validateManagementUser()...)
	if err := ddc.validateFEReplicas(); err != nil {
		errs = append(errs, err)
	}
	if err := ddc.Spec.FeSpec.ValidatePodExtensions("spec.feSpec"); err != nil {
		errs = append(errs, err)
	}
	if err := ddc.Spec.MetaService.ValidatePodExtensions("spec.metaService"); err != nil {
		errs = append(errs, err)
	}
	for i := range ddc.Spec.ComputeGroups {
		if err := ddc.Spec.ComputeGroups[i].ValidatePodExtensions(fmt.Sprintf("spec.computeGroups[%d]", i)); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (ddc *DorisDisaggregatedCluster) validateManagementUser() []error {
	if err := dorisv1.ValidateAuthSecretProviderClass(ddc.Spec.AuthSecretProviderClass, ddc.Spec.AuthSecret, ddc.Spec.AdminUser != nil); err != nil {
		return []error{err}
	}
	if ddc.Spec.AdminUser == nil || !strings.EqualFold(ddc.Spec.AdminUser.Name, "admin") {
		return nil
	}

	return []error{fmt.Errorf("'adminUser.name' error: admin is not supported as management user, use root or a dedicated user with NODE_PRIV")}
}

func (ddc *DorisDisaggregatedCluster) validateFEReplicas() error {
	if ddc.Spec.FeSpec.Replicas == nil {
		return nil
	}
	if *ddc.Spec.FeSpec.Replicas < ddc.GetElectionNumber() {
		return fmt.Errorf("'FeSpec.Replicas' error: the number of FeSpec.Replicas should greater than or equal to FeSpec.ElectionNumber")
	}
	return nil
}
