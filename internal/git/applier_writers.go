// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"
	"strings"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// ApplierWriters is who an applier writes as in the cluster it applies to: the usernames the audit
// facts of its writes name. It is read from the applier and its configuration by the applier claim
// (internal/applier), and handed to the branch workers with what the claim read
// (ObservedAppliers.Observe). Nothing about it is stored on the claim.
//
//   - Flux: the ServiceAccount the Kustomization's spec.serviceAccountName names, which
//     kustomize-controller impersonates, in the Kustomization's namespace; else the user of the
//     kubeconfig spec.kubeConfig names; else kustomize-controller's own ServiceAccount.
//   - Argo CD: the application controller's ServiceAccount, for an Application whose destination is
//     the cluster Argo CD runs in.
//
// A username the configuration does not say is Unknown: an applier writing as somebody GitOps
// Reverser cannot name would have each of its writes mirrored as an edit, so its folder is not applied
// back (ApplierClaimReady, reason ApplierIdentityUnknown).
type ApplierWriters struct {
	// Users are the usernames. One of the form "system:serviceaccount:*:<name>" is the ServiceAccount
	// <name> in any namespace: the controller's own, whose namespace its applier does not say.
	Users []string
	// Unknown says why the username cannot be read; empty when Users holds it.
	Unknown string
}

// DefaultApplierWriters is who an applier of kind writes as when nothing in its configuration says
// otherwise: its controller's own ServiceAccount, in whichever namespace it runs. Flux's
// kustomize-controller and Argo CD's application controller are installed under these names.
// A DirectApplier has no default: its DirectClaim names who it writes as (spec.writesAs).
func DefaultApplierWriters(kind string) ApplierWriters {
	switch kind {
	case v1alpha3.ApplierKindApplication:
		return ApplierWriters{Users: []string{AnyNamespaceServiceAccount(ArgoCDControllerServiceAccount)}}
	case v1alpha3.ApplierKindDirect:
		return ApplierWriters{Unknown: "a DirectClaim names who its DirectApplier writes as in spec.writesAs"}
	}
	return ApplierWriters{Users: []string{AnyNamespaceServiceAccount(FluxControllerServiceAccount)}}
}

// FluxControllerServiceAccount is the ServiceAccount kustomize-controller runs as.
const FluxControllerServiceAccount = "kustomize-controller"

// ArgoCDControllerServiceAccount is the ServiceAccount Argo CD's application controller runs as.
const ArgoCDControllerServiceAccount = "argocd-application-controller"

// AnyNamespaceServiceAccount is the username pattern of the ServiceAccount name in any namespace.
func AnyNamespaceServiceAccount(name string) string {
	return serviceAccountPrefix + "*:" + name
}

// ServiceAccountUser is the username of the ServiceAccount name in namespace.
func ServiceAccountUser(namespace, name string) string {
	return serviceAccountPrefix + namespace + ":" + name
}

const serviceAccountPrefix = "system:serviceaccount:"

// Known reports whether the usernames are known.
func (w ApplierWriters) Known() bool {
	return w.Unknown == "" && len(w.Users) > 0
}

// Wrote reports whether username is one the applier writes as.
func (w ApplierWriters) Wrote(username string) bool {
	if username == "" || !w.Known() {
		return false
	}
	return slices.ContainsFunc(w.Users, func(user string) bool {
		if user == username {
			return true
		}
		name, anyNamespace := strings.CutPrefix(user, serviceAccountPrefix+"*:")
		if !anyNamespace {
			return false
		}
		rest, isServiceAccount := strings.CutPrefix(username, serviceAccountPrefix)
		namespace, saName, ok := strings.Cut(rest, ":")
		return isServiceAccount && ok && namespace != "" && saName == name
	})
}

// String names the usernames for a log line or a message.
func (w ApplierWriters) String() string {
	if !w.Known() {
		return "unknown"
	}
	return strings.Join(w.Users, ", ")
}
