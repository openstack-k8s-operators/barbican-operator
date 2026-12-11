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

package functional

import (
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //revive:disable:dot-imports
	. "github.com/onsi/gomega"    //revive:disable:dot-imports

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	barbicanwebhook "github.com/openstack-k8s-operators/barbican-operator/internal/webhook/v1beta1"
)

// errUnexpectedAdmissionAcceptance marks a request the trust gate should have
// denied. It is a static error so the polling predicate below can wrap others.
var errUnexpectedAdmissionAcceptance = errors.New(
	"the request was accepted, want a webhook denial")

const (
	// untrustedCreatorMarker is the invariant part of every webhook denial, used
	// to tell a webhook refusal apart from an RBAC refusal.
	untrustedCreatorMarker = barbicanwebhook.ErrUntrustedCreatorMarker

	// rbacPropagationTimeout bounds the wait for the API server's authorizer to
	// pick up the RoleBinding created below. Its RBAC informer lags the write,
	// and until it catches up every impersonated request is answered with
	// Forbidden before admission is even consulted.
	rbacPropagationTimeout = 30 * time.Second
)

const (
	tenantUserName     = "tenant-user"
	operatorSAUserName = "system:serviceaccount:openstack-operators:barbican-operator-controller-manager"
)

// impersonatingClient returns a client that authenticates as the given identity
// through impersonation. The envtest apiserver authorizes such a client with
// RBAC, so the identity needs an explicit grant before its requests can reach
// the admission webhooks at all.
func impersonatingClient(userName string) client.Client {
	impersonatingCfg := rest.CopyConfig(cfg)
	impersonatingCfg.Impersonate = rest.ImpersonationConfig{
		UserName: userName,
		Groups:   []string{"system:authenticated"},
	}

	impersonatingK8sClient, err := client.New(impersonatingCfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	return impersonatingK8sClient
}

// grantBarbicanCRWrite grants the given subject permission to write the Barbican
// CRs in the test namespace, so that a rejected request is rejected by the
// admission gate instead of by RBAC.
func grantBarbicanCRWrite(suffix string, subject rbacv1.Subject) {
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "barbican-cr-writer-" + suffix,
			Namespace: namespace,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"barbican.openstack.org"},
				Resources: []string{"barbicans", "barbicanapis", "barbicanworkers", "barbicankeystonelisteners"},
				Verbs:     []string{"create", "get", "list", "watch", "update", "patch", "delete"},
			},
		},
	}
	Expect(k8sClient.Create(ctx, role)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, role)

	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "barbican-cr-writer-" + suffix,
			Namespace: namespace,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     role.Name,
		},
		Subjects: []rbacv1.Subject{subject},
	}
	Expect(k8sClient.Create(ctx, roleBinding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, roleBinding)
}

// isRBACForbidden reports whether err is the authorizer refusing the request, as
// opposed to the validating webhook refusing it.
func isRBACForbidden(err error) bool {
	return apierrors.IsForbidden(err) && !strings.Contains(err.Error(), untrustedCreatorMarker)
}

// isRetryableAdmissionError reports whether err means "the request did not reach
// the admission webhook yet": either the authorizer has not seen the fresh
// RoleBinding (a bare Forbidden), or the object changed under us between the Get
// and the Update because a controller is reconciling it.
func isRetryableAdmissionError(err error) bool {
	return isRBACForbidden(err) || apierrors.IsConflict(err)
}

// expectWebhookDenial retries attempt until the request is answered by the
// webhook instead of by the authorizer, and only then asserts that the answer is
// our denial. The negative controls have to stay strict: an acceptance is a
// failure, and a bare RBAC Forbidden only means "not propagated yet", never a
// pass.
func expectWebhookDenial(attempt func() error, wantSubstrings ...string) {
	var lastErr error

	Eventually(func() error {
		lastErr = attempt()
		if lastErr == nil {
			return errUnexpectedAdmissionAcceptance
		}
		if isRetryableAdmissionError(lastErr) {
			return fmt.Errorf("the request has not reached the admission webhook yet: %w", lastErr)
		}

		return nil
	}, rbacPropagationTimeout, interval).Should(Succeed(),
		"the impersonated request was never refused by the validating webhook")

	Expect(lastErr).To(HaveOccurred())
	Expect(lastErr.Error()).To(ContainSubstring(untrustedCreatorMarker))
	for _, want := range wantSubstrings {
		Expect(lastErr.Error()).To(ContainSubstring(want))
	}
}

// expectAllowed retries a request that has to succeed once the freshly created
// RoleBinding has propagated to the authorizer.
func expectAllowed(attempt func() error) {
	Eventually(attempt, rbacPropagationTimeout, interval).Should(Succeed())
}

// minimalSubCR returns an unstructured Barbican sub-CR that satisfies the CRD
// schema, so that the request reaches the validating webhook.
func minimalSubCR(kind string, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "barbican.openstack.org/v1beta1",
		"kind":       kind,
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"containerImage":   barbicanTest.ContainerImage,
			"databaseHostname": barbicanTest.DatabaseHostname,
			"databaseInstance": barbicanTest.DatabaseInstance,
			"serviceAccount":   barbicanTest.BarbicanSA.Name,
			"secret":           SecretName,
		},
	}}
}

var _ = Describe("Barbican sub-CR admission gate", func() {
	When("a tenant identity holds RBAC to write Barbican CRs", func() {
		BeforeEach(func() {
			grantBarbicanCRWrite("tenant", rbacv1.Subject{
				APIGroup: rbacv1.GroupName,
				Kind:     "User",
				Name:     tenantUserName,
			})
		})

		It("rejects the creation of a BarbicanAPI", func() {
			tenant := impersonatingClient(tenantUserName)

			expectWebhookDenial(
				func() error {
					return tenant.Create(ctx, minimalSubCR("BarbicanAPI", "tenant-api"))
				},
				"BarbicanAPI", tenantUserName, barbicanwebhook.TrustedOperatorNamespacesEnvVar)
		})

		It("rejects the creation of a BarbicanWorker", func() {
			tenant := impersonatingClient(tenantUserName)

			expectWebhookDenial(
				func() error {
					return tenant.Create(ctx, minimalSubCR("BarbicanWorker", "tenant-worker"))
				},
				"BarbicanWorker", tenantUserName)
		})

		It("rejects the creation of a BarbicanKeystoneListener", func() {
			tenant := impersonatingClient(tenantUserName)

			expectWebhookDenial(
				func() error {
					return tenant.Create(ctx, minimalSubCR("BarbicanKeystoneListener", "tenant-listener"))
				},
				"BarbicanKeystoneListener", tenantUserName)
		})

		It("rejects an update of an existing sub-CR", func() {
			// create it as the operator, then try to tamper with it as a tenant
			apiCR := minimalSubCR("BarbicanAPI", "operator-api")
			Expect(k8sClient.Create(ctx, apiCR)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, apiCR)

			tenant := impersonatingClient(tenantUserName)

			// the BarbicanAPI controller keeps updating the object (finalizer,
			// status), so the attempt re-reads it and is retried on conflicts
			expectWebhookDenial(
				func() error {
					tenantView := minimalSubCR("BarbicanAPI", "operator-api")
					if err := tenant.Get(ctx, client.ObjectKeyFromObject(tenantView), tenantView); err != nil {
						return err
					}
					if err := unstructured.SetNestedField(
						tenantView.Object, int64(3), "spec", "replicas"); err != nil {
						return err
					}

					return tenant.Update(ctx, tenantView)
				},
				"BarbicanAPI", tenantUserName)
		})

		It("allows the operator service account to create the same sub-CR", func() {
			// control: the same RBAC grant, the same object, a trusted identity
			grantBarbicanCRWrite("operator", rbacv1.Subject{
				Kind:      "ServiceAccount",
				Name:      "barbican-operator-controller-manager",
				Namespace: "openstack-operators",
			})

			operator := impersonatingClient(operatorSAUserName)
			apiCR := minimalSubCR("BarbicanAPI", "operator-allowed")

			expectAllowed(func() error { return operator.Create(ctx, apiCR) })
			DeferCleanup(k8sClient.Delete, ctx, apiCR)
		})
	})
})
