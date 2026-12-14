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
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	// TrustedOperatorNamespacesEnvVar holds the comma-separated list of the
	// ADDITIONAL namespaces whose service accounts are allowed to create the
	// Barbican sub-CRs (BarbicanAPI, BarbicanWorker, BarbicanKeystoneListener).
	// The namespace the operator itself runs in is always trusted and does not
	// have to be listed here.
	//
	// The Barbican controller creates and owns those sub-CRs, so the operator's
	// own service account must be able to create them. The default covers the
	// OLM install namespace, and covers sibling operators of the
	// openstack-k8s-operators family that create sub-CRs on the operator's
	// behalf; a deployment that runs the controllers anywhere else can add those
	// namespaces here.
	TrustedOperatorNamespacesEnvVar = "TRUSTED_OPERATOR_NAMESPACES"

	// DefaultTrustedOperatorNamespace is the install namespace of the
	// openstack-k8s-operators when deployed by OLM.
	DefaultTrustedOperatorNamespace = "openstack-operators"

	// defaultServiceAccountNamespaceFile is where the kubelet projects the
	// namespace of the running pod, which is the namespace the operator itself
	// runs in.
	defaultServiceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// serviceAccountNamespaceFile is the file the operator namespace is read from.
// It is a variable so tests can point it at a fixture.
var serviceAccountNamespaceFile = defaultServiceAccountNamespaceFile

// operatorNamespaceCache caches the namespace the operator runs in. It is a
// pointer so that it can be reset wholesale without copying a sync.Once.
type operatorNamespaceCache struct {
	once  sync.Once
	value string
}

var operatorNamespace = &operatorNamespaceCache{}

// serviceAccountUsernameRE matches the username kube-apiserver gives a service
// account identity and captures the namespace the service account lives in.
var serviceAccountUsernameRE = regexp.MustCompile(`^system:serviceaccount:([^:]+):`)

// ErrUntrustedCreatorMarker is the invariant part of every rejection built from
// UntrustedCreatorError. Callers and tests use it to tell a refusal by this gate
// apart from a refusal by RBAC ("forbidden") or by the API server.
const ErrUntrustedCreatorMarker = "is created by the Barbican operator only"

// adminUsernames are the cluster-administrator user identities that are
// matched by name. They are allowed so that a genuine cluster administrator can
// create or repair a sub-CR by hand -- the developer and manual-ops flows do
// exactly that.
var adminUsernames = map[string]struct{}{
	// kube:admin is the well-known cluster-administrator user name of
	// kube-apiserver/OpenShift when the identity is not backed by OAuth.
	"kube:admin": {},
	// system:admin is the "system" flavor of the same identity.
	"system:admin": {},
	// kubeadmin is OpenShift's OAuth cluster-administrator user (the password
	// identity the installer creates). It holds cluster-admin through a direct
	// ClusterRoleBinding on the user and is a member of no administrator group
	// -- only system:authenticated:oauth/system:authenticated -- so matching on
	// groups alone would reject it.
	"kubeadmin": {},
}

// adminGroups are the groups that make an identity a cluster administrator.
// system:masters is the hardcoded superuser group of kube-apiserver (and the
// identity envtest authenticates as), so it is equivalent to cluster-admin.
var adminGroups = map[string]struct{}{
	"system:cluster-admins": {},
	"cluster-admins":        {},
	"system:masters":        {},
}

// trustedOperatorNamespaces returns the namespaces whose service accounts may
// create the sub-CRs. An unset or empty setting falls back to the OLM install
// namespace, so the default deployment keeps working without configuration.
func trustedOperatorNamespaces() []string {
	raw := os.Getenv(TrustedOperatorNamespacesEnvVar)

	namespaces := []string{}
	for _, namespace := range strings.Split(raw, ",") {
		if namespace = strings.TrimSpace(namespace); namespace != "" {
			namespaces = append(namespaces, namespace)
		}
	}

	if len(namespaces) == 0 {
		return []string{DefaultTrustedOperatorNamespace}
	}

	return namespaces
}

// OperatorNamespace returns the namespace the operator itself runs in, read from
// the ServiceAccount namespace the kubelet projects into the pod. It returns an
// empty string when that cannot be determined, which is what running outside a
// cluster looks like (envtest, unit tests). An empty operator namespace never
// matches a ServiceAccount username, so the trust set is then exactly the
// configured one.
//
// A ServiceAccount in the operator's own namespace is by definition part of the
// control plane and is always trusted: with a stock `make deploy` the controller
// runs in the kustomize default namespace (barbican-operator-system), which is
// not in TRUSTED_OPERATOR_NAMESPACES, and it still has to be able to create its
// own BarbicanAPI/BarbicanWorker/BarbicanKeystoneListener children.
func OperatorNamespace() string {
	operatorNamespace.once.Do(func() {
		//nolint:gosec // the path is the kubelet projected ServiceAccount namespace
		namespace, err := os.ReadFile(serviceAccountNamespaceFile)
		if err != nil {
			return
		}
		operatorNamespace.value = strings.TrimSpace(string(namespace))
	})

	return operatorNamespace.value
}

// SetOperatorNamespaceFileForTest points the operator namespace lookup at path
// and forgets the cached value, so tests can simulate running inside a cluster.
// The returned function restores the previous state. It exists for tests only;
// production code never calls it.
func SetOperatorNamespaceFileForTest(path string) (restore func()) {
	previousPath := serviceAccountNamespaceFile
	serviceAccountNamespaceFile = path
	operatorNamespace = &operatorNamespaceCache{}

	return func() {
		serviceAccountNamespaceFile = previousPath
		operatorNamespace = &operatorNamespaceCache{}
	}
}

// UntrustedCreatorError is the rejection returned when an identity that may not
// manage the Barbican sub-CRs tries to create or update one. The admission
// response surfaces Error() to the caller, so it spells out what is allowed.
type UntrustedCreatorError struct {
	// Kind is the CR kind that was rejected, e.g. BarbicanAPI.
	Kind string
	// Identity is the username of the requesting identity.
	Identity string
}

// Error implements the error interface.
//
// The wording is deliberately explicit: it is the only thing a rejected caller
// (or the human reading their CI log) sees, so it names what would have been
// accepted and the knob that widens the trust set.
func (e *UntrustedCreatorError) Error() string {
	return fmt.Sprintf(
		"%s %s; direct creation is rejected (untrusted identity %q). "+
			"Only cluster administrators (users kube:admin, system:admin, kubeadmin, "+
			"or members of the groups system:cluster-admins, cluster-admins, system:masters), "+
			"ServiceAccounts in the operator's own namespace, and ServiceAccounts in a "+
			"namespace listed in the %s environment variable (default %q) are allowed -- "+
			"set that variable if the operator is installed elsewhere",
		e.Kind, ErrUntrustedCreatorMarker, e.Identity,
		TrustedOperatorNamespacesEnvVar, DefaultTrustedOperatorNamespace,
	)
}

// isTrustedCreator reports whether userInfo may create or modify the Barbican
// sub-CRs. A nil error means the identity is trusted; a non-nil error is the
// rejection the admission response returns to the caller.
func isTrustedCreator(userInfo authenticationv1.UserInfo, kind string) error {
	if _, ok := adminUsernames[userInfo.Username]; ok {
		return nil
	}

	for _, group := range userInfo.Groups {
		if _, ok := adminGroups[group]; ok {
			return nil
		}
	}

	// Service accounts are only trusted when they live in the operator's own
	// namespace or in one listed in the environment variable. The owner
	// reference on a sub-CR is forgeable by anyone who may write objects in the
	// tenant namespace, so the creator identity -- not ownership -- is what has
	// to be checked here.
	if match := serviceAccountUsernameRE.FindStringSubmatch(userInfo.Username); match != nil {
		serviceAccountNamespace := match[1]

		// A ServiceAccount in the operator's own namespace is part of the control
		// plane and is always trusted, whatever the environment says: a stock
		// `make deploy` installs the controller into a namespace that is not in
		// the list. An unknown own namespace (running outside a cluster, or a
		// missing projection) is never guessed -- the comparison is skipped.
		if ownNamespace := OperatorNamespace(); ownNamespace != "" &&
			serviceAccountNamespace == ownNamespace {
			return nil
		}

		if slices.Contains(trustedOperatorNamespaces(), serviceAccountNamespace) {
			return nil
		}
	}

	return &UntrustedCreatorError{Kind: kind, Identity: userInfo.Username}
}

// checkTrustedCreator extracts the UserInfo of the identity behind the current
// admission request and rejects it unless it is a trusted creator.
func checkTrustedCreator(ctx context.Context, kind string) error {
	request, err := admission.RequestFromContext(ctx)
	if err != nil {
		// Fail closed: without an admission request there is no identity to
		// verify, and silently allowing the write would defeat the gate.
		return fmt.Errorf("unable to determine the identity creating %s: %w", kind, err)
	}

	return isTrustedCreator(request.UserInfo, kind)
}

// trustedCreatorValidator is the shared validating-webhook implementation for
// the Barbican sub-CRs. It rejects create and update requests from identities
// that are not trusted to run the sub-CRs; deletion is not gated.
type trustedCreatorValidator struct {
	// kind is the CR kind being validated, used in the rejection message.
	kind string
}

var _ webhook.CustomValidator = &trustedCreatorValidator{}

// ValidateCreate implements webhook.CustomValidator.
func (v *trustedCreatorValidator) ValidateCreate(ctx context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, checkTrustedCreator(ctx, v.kind)
}

// ValidateUpdate implements webhook.CustomValidator. A spec change through an
// update is the same risk as a create, so the same gate applies.
func (v *trustedCreatorValidator) ValidateUpdate(ctx context.Context, _, _ runtime.Object) (admission.Warnings, error) {
	return nil, checkTrustedCreator(ctx, v.kind)
}

// ValidateDelete implements webhook.CustomValidator. Deletion is not gated.
func (v *trustedCreatorValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}
