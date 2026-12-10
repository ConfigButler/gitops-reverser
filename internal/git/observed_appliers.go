// SPDX-License-Identifier: Apache-2.0

package git

import (
	"sync"

	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// ObservedAppliers is the object of each claimed applier as its claim read it last
// (depgraph.DeclarationOf). The applier claim reconciler, which reads the applier in its cluster, fills
// it; the branch workers hand it to the graph, which draws an applier the repository does not declare
// from it.
//
// It is kept in memory, and not in the claim's status: a spec can be large, and it belongs to another
// object, which a person who may read the claim need not be allowed to read. After a restart an
// undeclared applier is unknown, like one no claim read, until its claim is reconciled.
//
// The zero value is ready to use. A nil one observes nothing.
type ObservedAppliers struct {
	mu      sync.RWMutex
	byClaim map[claimKey]observedDeclaration
}

// claimKey names an applier claim.
type claimKey struct {
	kind string
	name k8stypes.NamespacedName
}

// observedDeclaration is an applier as read: where, its object, and the folder it names.
type observedDeclaration struct {
	cluster, applier  k8stypes.NamespacedName
	declaration, path string
}

// Observe records what a claim read of the applier it names: its object, and the folder its spec names.
// An empty declaration forgets what was read before.
func (o *ObservedAppliers) Observe(claim v1alpha3.ApplierClaim, declaration, path string) {
	if o == nil {
		return
	}
	if declaration == "" {
		o.Forget(claim.ClaimKind(), k8stypes.NamespacedName{Namespace: claim.GetNamespace(), Name: claim.GetName()})
		return
	}
	if path == "" {
		path = "." // an empty path is the whole repository, not one that was not observed
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byClaim == nil {
		o.byClaim = map[claimKey]observedDeclaration{}
	}
	o.byClaim[keyOfClaim(claim)] = observedDeclaration{
		cluster: claim.KubeProviderKey(), applier: claim.Applier(), declaration: declaration, path: path,
	}
}

// Forget drops what a claim read: it is gone, or its applier can no longer be read.
func (o *ObservedAppliers) Forget(kind string, name k8stypes.NamespacedName) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.byClaim, claimKey{kind: kind, name: name})
}

// Of is what a claim read of the applier it names now, its object and the folder it names: a claim
// created again under its old name may name another, or one in another cluster.
func (o *ObservedAppliers) Of(claim v1alpha3.ApplierClaim) (string, string, bool) {
	if o == nil {
		return "", "", false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	seen, ok := o.byClaim[keyOfClaim(claim)]
	if !ok || seen.applier != claim.Applier() || seen.cluster != claim.KubeProviderKey() {
		return "", "", false
	}
	return seen.declaration, seen.path, true
}

func keyOfClaim(claim v1alpha3.ApplierClaim) claimKey {
	return claimKey{kind: claim.ClaimKind(),
		name: k8stypes.NamespacedName{Namespace: claim.GetNamespace(), Name: claim.GetName()}}
}
