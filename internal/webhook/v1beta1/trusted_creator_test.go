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
	"context"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega" //revive:disable:dot-imports

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// requestCtx returns a context carrying an admission request issued by the
// given identity, which is how controller-runtime hands the UserInfo to a
// webhook implementation.
func requestCtx(username string, groups ...string) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Name: "barbican-api",
			UserInfo: authenticationv1.UserInfo{
				Username: username,
				Groups:   groups,
			},
		},
	})
}

// setOperatorNamespace simulates the operator running in the given namespace by
// pointing the projected ServiceAccount namespace file at a fixture. An empty
// namespace leaves the file missing, which is what running outside a cluster
// (envtest, this suite) looks like.
func setOperatorNamespace(t *testing.T, namespace string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "namespace")
	if namespace != "" {
		if err := os.WriteFile(path, []byte(namespace+"\n"), 0o600); err != nil {
			t.Fatalf("cannot write the operator namespace fixture: %v", err)
		}
	}

	t.Cleanup(SetOperatorNamespaceFileForTest(path))
}

// TestOperatorNamespace covers the resolution of the namespace the operator
// itself runs in, which is what makes the operator trust its own ServiceAccount
// even when it is installed outside the default trusted namespace (a stock
// `make deploy` installs it into barbican-operator-system).
func TestOperatorNamespace(t *testing.T) {
	t.Run("reads and trims the projected ServiceAccount namespace", func(t *testing.T) {
		setOperatorNamespace(t, "barbican-operator-system")

		if got := OperatorNamespace(); got != "barbican-operator-system" {
			t.Fatalf("OperatorNamespace() = %q, want %q", got, "barbican-operator-system")
		}
	})

	t.Run("is empty when the projected file is missing", func(t *testing.T) {
		setOperatorNamespace(t, "")

		if got := OperatorNamespace(); got != "" {
			t.Fatalf("OperatorNamespace() = %q, want an empty string", got)
		}
	})

	t.Run("is empty when the projected file is blank", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "namespace")
		if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
			t.Fatalf("cannot write the operator namespace fixture: %v", err)
		}
		t.Cleanup(SetOperatorNamespaceFileForTest(path))

		if got := OperatorNamespace(); got != "" {
			t.Fatalf("OperatorNamespace() = %q, want an empty string", got)
		}
	})
}

func TestIsTrustedCreator(t *testing.T) {
	tests := []struct {
		name                string
		username            string
		groups              []string
		trustedNamespace    string
		trustedNamespaceSet bool
		operatorNamespace   string
		expectTrusted       bool
	}{
		{
			name:          "kube:admin is trusted",
			username:      "kube:admin",
			expectTrusted: true,
		},
		{
			name:          "system:admin is trusted",
			username:      "system:admin",
			expectTrusted: true,
		},
		{
			// the OpenShift OAuth cluster administrator: cluster-admin comes from
			// a direct ClusterRoleBinding on the user, and it is in no
			// administrator group -- only the generic authenticated ones.
			name:          "kubeadmin (OpenShift OAuth cluster-admin) is trusted",
			username:      "kubeadmin",
			groups:        []string{"system:authenticated:oauth", "system:authenticated"},
			expectTrusted: true,
		},
		{
			name:          "kubeadmin is trusted even with no groups at all",
			username:      "kubeadmin",
			expectTrusted: true,
		},
		{
			name:          "system:cluster-admins group is trusted",
			username:      "someone",
			groups:        []string{"system:authenticated", "system:cluster-admins"},
			expectTrusted: true,
		},
		{
			name:          "cluster-admins group is trusted",
			username:      "someone",
			groups:        []string{"cluster-admins"},
			expectTrusted: true,
		},
		{
			name:          "system:masters group is trusted",
			username:      "admin",
			groups:        []string{"system:masters"},
			expectTrusted: true,
		},
		{
			name:          "operator service account in the default namespace is trusted",
			username:      "system:serviceaccount:openstack-operators:barbican-operator-controller-manager",
			groups:        []string{"system:serviceaccounts", "system:authenticated"},
			expectTrusted: true,
		},
		{
			name:                "operator service account in a configured namespace is trusted",
			username:            "system:serviceaccount:operators:barbican-operator-controller-manager",
			trustedNamespace:    "openstack-operators, operators",
			trustedNamespaceSet: true,
			expectTrusted:       true,
		},
		{
			name:                "empty configured namespaces fall back to the default",
			username:            "system:serviceaccount:openstack-operators:barbican-operator-controller-manager",
			trustedNamespace:    " ",
			trustedNamespaceSet: true,
			expectTrusted:       true,
		},
		{
			// A stock `make deploy` installs the controller into the kustomize
			// default namespace, which is not in the env knob and must still be
			// able to author its own Barbican sub-CRs.
			name:              "service account in the operator's own namespace is trusted",
			operatorNamespace: "barbican-operator-system",
			username:          "system:serviceaccount:barbican-operator-system:barbican-operator-controller-manager",
			expectTrusted:     true,
		},
		{
			name:                "service account in the operator's own namespace is trusted with a different env list",
			trustedNamespace:    "other-operators",
			trustedNamespaceSet: true,
			operatorNamespace:   "barbican-operator-system",
			username:            "system:serviceaccount:barbican-operator-system:barbican-operator-controller-manager",
			expectTrusted:       true,
		},
		{
			name:              "service account in the operator's own namespace is trusted with an empty env",
			operatorNamespace: "barbican-operator-system",
			username:          "system:serviceaccount:barbican-operator-system:barbican-operator-controller-manager",
			groups:            []string{"system:serviceaccounts"},
			expectTrusted:     true,
		},
		{
			name:              "service account in a namespace that only shares a prefix with the operator's own one is rejected",
			operatorNamespace: "barbican-operator-system",
			username:          "system:serviceaccount:barbican-operator-system-evil:builder",
			expectTrusted:     false,
		},
		{
			name:              "service account in the operator's own namespace is rejected when the own namespace is unknown",
			operatorNamespace: "",
			username:          "system:serviceaccount:barbican-operator-system:barbican-operator-controller-manager",
			expectTrusted:     false,
		},
		{
			name:          "tenant service account is rejected",
			username:      "system:serviceaccount:tenant-namespace:default",
			groups:        []string{"system:serviceaccounts", "system:authenticated"},
			expectTrusted: false,
		},
		{
			name:                "service account outside a configured namespace is rejected",
			username:            "system:serviceaccount:openstack-operators:barbican-operator-controller-manager",
			trustedNamespace:    "operators",
			trustedNamespaceSet: true,
			expectTrusted:       false,
		},
		{
			name:          "tenant user is rejected",
			username:      "tenant-user",
			groups:        []string{"system:authenticated"},
			expectTrusted: false,
		},
		{
			name:          "authenticated user with no groups is rejected",
			username:      "system:anonymous",
			expectTrusted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			if tt.trustedNamespaceSet {
				t.Setenv(TrustedOperatorNamespacesEnvVar, tt.trustedNamespace)
			} else {
				// make sure the ambient environment does not leak into the test
				t.Setenv(TrustedOperatorNamespacesEnvVar, "")
			}
			setOperatorNamespace(t, tt.operatorNamespace)

			err := isTrustedCreator(
				authenticationv1.UserInfo{Username: tt.username, Groups: tt.groups},
				"BarbicanAPI",
			)

			if tt.expectTrusted {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				// the rejection has to tell the caller what to do about it
				g.Expect(err.Error()).To(ContainSubstring("BarbicanAPI"))
				g.Expect(err.Error()).To(ContainSubstring(TrustedOperatorNamespacesEnvVar))
				g.Expect(err.Error()).To(ContainSubstring(tt.username))
				// ... and which identities would have been accepted instead
				for _, allowed := range []string{"kube:admin", "system:admin", "kubeadmin",
					"system:cluster-admins", "cluster-admins", "system:masters",
					// the own namespace is always trusted and the knob only ADDS to it
					"operator's own namespace"} {
					g.Expect(err.Error()).To(ContainSubstring(allowed))
				}
			}
		})
	}
}

func TestTrustedOperatorNamespaces(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		isSet    bool
		expected []string
	}{
		{
			name:     "unset falls back to the OLM install namespace",
			expected: []string{DefaultTrustedOperatorNamespace},
		},
		{
			name:     "empty falls back to the OLM install namespace",
			value:    "",
			isSet:    true,
			expected: []string{DefaultTrustedOperatorNamespace},
		},
		{
			name:     "whitespace only falls back to the OLM install namespace",
			value:    " , ,",
			isSet:    true,
			expected: []string{DefaultTrustedOperatorNamespace},
		},
		{
			name:     "single namespace is parsed",
			value:    "operators",
			isSet:    true,
			expected: []string{"operators"},
		},
		{
			name:     "list is split and trimmed",
			value:    " openstack-operators , operators-ns ",
			isSet:    true,
			expected: []string{"openstack-operators", "operators-ns"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			if tt.isSet {
				t.Setenv(TrustedOperatorNamespacesEnvVar, tt.value)
			} else {
				t.Setenv(TrustedOperatorNamespacesEnvVar, "")
			}

			g.Expect(trustedOperatorNamespaces()).To(Equal(tt.expected))
		})
	}
}

func TestTrustedCreatorValidator(t *testing.T) {
	tests := []struct {
		name              string
		validator         *trustedCreatorValidator
		ctx               context.Context
		operatorNamespace string
		operation         string
		expectRejected    bool
	}{
		{
			name:      "create by the operator is allowed",
			validator: &trustedCreatorValidator{kind: "BarbicanAPI"},
			ctx: requestCtx(
				"system:serviceaccount:openstack-operators:barbican-operator-controller-manager",
			),
			operation: "create",
		},
		{
			name:      "update by the operator is allowed",
			validator: &trustedCreatorValidator{kind: "BarbicanWorker"},
			ctx: requestCtx(
				"system:serviceaccount:openstack-operators:barbican-operator-controller-manager",
			),
			operation: "update",
		},
		{
			name:      "create by a service account in the operator's own namespace is allowed",
			validator: &trustedCreatorValidator{kind: "BarbicanWorker"},
			ctx: requestCtx(
				"system:serviceaccount:barbican-operator-system:barbican-operator-controller-manager",
			),
			operatorNamespace: "barbican-operator-system",
			operation:         "create",
		},
		{
			name:      "create by the OpenShift OAuth cluster-admin kubeadmin is allowed",
			validator: &trustedCreatorValidator{kind: "BarbicanAPI"},
			ctx: requestCtx(
				"kubeadmin", "system:authenticated:oauth", "system:authenticated",
			),
			operation: "create",
		},
		{
			name:           "create by a tenant is rejected",
			validator:      &trustedCreatorValidator{kind: "BarbicanAPI"},
			ctx:            requestCtx("tenant-user", "system:authenticated"),
			operation:      "create",
			expectRejected: true,
		},
		{
			name:           "update by a tenant is rejected",
			validator:      &trustedCreatorValidator{kind: "BarbicanKeystoneListener"},
			ctx:            requestCtx("system:serviceaccount:tenant-namespace:default"),
			operation:      "update",
			expectRejected: true,
		},
		{
			name:           "create without an admission request fails closed",
			validator:      &trustedCreatorValidator{kind: "BarbicanAPI"},
			ctx:            context.Background(),
			operation:      "create",
			expectRejected: true,
		},
		{
			name:      "delete is not gated",
			validator: &trustedCreatorValidator{kind: "BarbicanAPI"},
			ctx:       requestCtx("tenant-user", "system:authenticated"),
			operation: "delete",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			t.Setenv(TrustedOperatorNamespacesEnvVar, "openstack-operators")
			setOperatorNamespace(t, tt.operatorNamespace)

			var err error
			switch tt.operation {
			case "create":
				_, err = tt.validator.ValidateCreate(tt.ctx, nil)
			case "update":
				_, err = tt.validator.ValidateUpdate(tt.ctx, nil, nil)
			case "delete":
				_, err = tt.validator.ValidateDelete(tt.ctx, nil)
			default:
				t.Fatalf("unknown operation %q", tt.operation)
			}

			if tt.expectRejected {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}
