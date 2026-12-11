/*
Copyright 2026.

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

package v1beta1

import (
	ctrl "sigs.k8s.io/controller-runtime"

	barbicanv1beta1 "github.com/openstack-k8s-operators/barbican-operator/api/v1beta1"
)

// NOTE: The 'path' attribute must follow a specific pattern and should not be
// modified directly here. Modifying the path for an invalid path can cause API
// server errors; failing to locate the webhook.

// +kubebuilder:webhook:path=/validate-barbican-openstack-org-v1beta1-barbicanworker,mutating=false,failurePolicy=fail,sideEffects=None,groups=barbican.openstack.org,resources=barbicanworkers,verbs=create;update,versions=v1beta1,name=vbarbicanworker-v1beta1.kb.io,admissionReviewVersions=v1

// SetupBarbicanWorkerWebhookWithManager registers the validating webhook for
// BarbicanWorker in the manager. BarbicanWorker is an operator-internal sub-CR
// of Barbican, so only trusted creators may write it.
func SetupBarbicanWorkerWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).For(&barbicanv1beta1.BarbicanWorker{}).
		WithValidator(&trustedCreatorValidator{kind: "BarbicanWorker"}).
		Complete()
}
