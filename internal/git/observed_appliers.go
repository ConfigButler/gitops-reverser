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

// observedDeclaration is an applier as read: where, the repository and branch it applies, its object, and
// the folder it names.
type observedDeclaration struct {
	cluster, applier  k8stypes.NamespacedName
	url, branch       string
	declaration, path string
	// writers is who the applier writes as (ApplierWriters).
	writers ApplierWriters
	// replaced is, after the object was seen to change, the revision an apply of the object before may
	// still have made ("" when none was read), and changed says that it was: until the applier reports
	// another, what it left applied is the earlier object's.
	replaced string
	changed  bool
}

// sameApplier reports two readings of one applier applying one branch.
func (d observedDeclaration) sameApplier(other observedDeclaration) bool {
	return d.cluster == other.cluster && d.applier == other.applier && d.url == other.url && d.branch == other.branch
}

// Observe records what a claim, its status.source set by the same check, read of the applier it names: its
// object, the folder its spec names, and who it writes as. An empty declaration says the check could not
// tell what the applier applies. That is recorded too: the applier may change, and apply, before it can be
// told again.
func (o *ObservedAppliers) Observe(claim v1alpha3.ApplierClaim, declaration, path string, writers ApplierWriters) {
	if o == nil {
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
	url, branch, _ := claim.SourceBinding()
	read := observedDeclaration{
		cluster: claim.KubeProviderKey(), applier: claim.Applier(), url: url, branch: branch,
		declaration: declaration, path: path, writers: writers,
	}
	if before, known := o.byClaim[keyOfClaim(claim)]; known {
		applied, attempted := claimAppliedRevision(claim), claimAttemptedRevision(claim)
		read.changed, read.replaced = read.changeSince(before, applied, attempted)
	}
	o.byClaim[keyOfClaim(claim)] = read
}

// changeSince is changed and replaced of a reading after before, made while the applier reported applied
// as the revision it applied last, and attempted as that of an operation that has not succeeded.
func (d observedDeclaration) changeSince(before observedDeclaration, applied, attempted string) (bool, string) {
	if before.cluster != d.cluster || before.applier != d.applier {
		return false, ""
	}
	if !before.sameApplier(d) || before.declaration != d.declaration {
		if attempted != "" {
			return true, attempted // it may be applying the object before
		}
		return true, applied
	}
	if before.changed && (attempted != "" || applied == "" ||
		revisionNamesCommit(before.replaced, revisionCommit(applied))) {
		return true, before.replaced
	}
	return false, ""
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
// created again under its old name may name another, or one in another cluster. So may the repository and
// branch differ from the claim's status, which is written after the reading: the folder is then one of
// another repository.
func (o *ObservedAppliers) Of(claim v1alpha3.ApplierClaim) (string, string, bool) {
	seen, ok := o.reading(claim)
	return seen.declaration, seen.path, ok
}

// ChangedSinceApplied reports that the applier's object changed, or could not be told for a while, and that
// the applier has not been read applying a revision since: its next apply prunes what the object before
// applied, which nobody recorded.
// A change made while the operator was not running is not seen.
func (o *ObservedAppliers) ChangedSinceApplied(claim v1alpha3.ApplierClaim) bool {
	seen, ok := o.reading(claim)
	return ok && seen.changed
}

// WritersOf is who the applier a claim names now writes as, as the claim last read it, and whether it
// read it. Unlike Of, it does not need the applier's object to say what it applies.
func (o *ObservedAppliers) WritersOf(claim v1alpha3.ApplierClaim) (ApplierWriters, bool) {
	if o == nil {
		return ApplierWriters{}, false
	}
	url, branch, _ := claim.SourceBinding()
	now := observedDeclaration{cluster: claim.KubeProviderKey(), applier: claim.Applier(), url: url, branch: branch}
	o.mu.RLock()
	defer o.mu.RUnlock()
	seen, ok := o.byClaim[keyOfClaim(claim)]
	if !ok || !seen.sameApplier(now) {
		return ApplierWriters{}, false
	}
	return seen.writers, true
}

// reading is what Of answers from.
func (o *ObservedAppliers) reading(claim v1alpha3.ApplierClaim) (observedDeclaration, bool) {
	if o == nil {
		return observedDeclaration{}, false
	}
	url, branch, _ := claim.SourceBinding()
	now := observedDeclaration{cluster: claim.KubeProviderKey(), applier: claim.Applier(), url: url, branch: branch}
	o.mu.RLock()
	defer o.mu.RUnlock()
	seen, ok := o.byClaim[keyOfClaim(claim)]
	if !ok || seen.declaration == "" || !seen.sameApplier(now) {
		return observedDeclaration{}, false
	}
	return seen, true
}

func keyOfClaim(claim v1alpha3.ApplierClaim) claimKey {
	return claimKey{kind: claim.ClaimKind(),
		name: k8stypes.NamespacedName{Namespace: claim.GetNamespace(), Name: claim.GetName()}}
}
