// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"sort"
)

// IssueDocumentInOtherNamespace marks a document of a folder declared namespace-free
// (spec.serializeNamespace: false) that belongs to a namespace other than the folder's one source
// namespace: its own metadata.namespace, or the namespace field of a kustomization that lists it.
const IssueDocumentInOtherNamespace IssueKind = "document-in-other-namespace"

// DocumentInOtherNamespaceRefusal refuses a namespace-free folder holding a document of another
// namespace.
//
// serializeNamespace: false says every document of the folder belongs to one namespace and none
// names it. The writer keeps both halves for what it writes (no namespace in the bytes, and a second
// source namespace is refused), but a file already in the folder can still name one. Such a document
// has the identity shop/x, which never matches the live repo-a/x it is applied as, so the first edit
// or snapshot of x writes a second file beside it. An applier that sets the namespace for the whole
// folder (folder-apply's targetNamespace, Flux's) then builds two objects with one identity and fails
// every apply from then on. Refusing the folder when it is read names the file before anything is
// written to it.
//
// The namespace checked is the document's EFFECTIVE one, not only a namespace: line: a nested
// kustomization with namespace: shop gives its documents that namespace and breaks the folder in
// the same way. A store with no type registry (structure-only) leaves the kustomization's namespace
// unapplied, so it is looked up here; a cluster-scoped document is skipped only when the registry
// says it is one, because without a registry nothing can tell.
//
// sourceNamespace is the folder's one source namespace: a document of that namespace stays
// accepted, and its first edit takes the namespace line out. Empty means the folder has no source
// namespace yet (a folder nobody has connected), so any namespace a document names counts.
//
// Files spec.ignoredFiles names are not in the store, so they never count.
func DocumentInOtherNamespaceRefusal(store *ManifestStore, sourceNamespace string) []AcceptanceIssue {
	if store == nil {
		return nil
	}
	locations := documentLocations(store)
	paths := make([]string, 0, len(store.FilesByPath))
	for p := range store.FilesByPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var out []AcceptanceIssue
	for _, p := range paths {
		for _, dm := range store.FilesByPath[p].Documents {
			ns, from := store.namedNamespace(p, dm)
			if ns == "" || ns == sourceNamespace {
				continue
			}
			out = append(out, AcceptanceIssue{
				Kind:          IssueDocumentInOtherNamespace,
				Path:          p,
				DocumentIndex: locations[dm].DocumentIndex,
				Message:       otherNamespaceMessage(dm, ns, from, sourceNamespace),
				// The REPOSITORY AUTHOR fixes it: the remedy is an edit of a file in the folder.
				// The GitTarget is right to say the folder is namespace-free; the file is not.
				Solvable: true,
				Actor:    ActorRepositoryAuthor,
			})
		}
	}
	return out
}

// namedNamespace is the namespace the folder itself gives a document, and the kustomization that
// gives it when it does not come from the document's own bytes; "" for a document the folder gives
// none, which includes one the GitTarget's declared namespace was attributed to.
func (s *ManifestStore) namedNamespace(p string, dm *DocumentModel) (string, string) {
	// The registry knows the type is cluster-scoped: a namespace in its bytes is dropped by every
	// applier and by the writer's own resource identity, so it cannot split a namespace.
	if dm.Mapping == MappingFollowable && dm.ResourceIdentity != nil && dm.ResourceIdentity.Namespace == "" {
		return "", ""
	}
	switch dm.NamespaceSource.Kind {
	case NamespaceKustomize:
		return dm.ManifestIdentity.Namespace, dm.NamespaceSource.Path
	case NamespaceExplicit:
		if ns := dm.ManifestIdentity.Namespace; ns != "" {
			return ns, ""
		}
		// No registry was asked, so a kustomization's namespace was never applied. It is the
		// folder's answer all the same, and the only one a structure-only scan can give.
		if dm.Mapping == MappingNoSource {
			if a := s.namespaceAssignments[filepathToSlash(p)]; len(a.namespaces) == 1 {
				ns := a.namespaces[0]
				return ns, a.sourceByNamespace[ns]
			}
		}
	case NamespaceNone, NamespaceDeclared:
	}
	return "", ""
}

// otherNamespaceMessage says which document is in which namespace, where that namespace comes from,
// and what the folder holds instead.
func otherNamespaceMessage(dm *DocumentModel, ns, from, sourceNamespace string) string {
	what := fmt.Sprintf("%s %q is in namespace %q", dm.ManifestIdentity.Kind, dm.ManifestIdentity.Name, ns)
	if from != "" {
		what += fmt.Sprintf(" (the namespace field of %s)", from)
	}
	if sourceNamespace == "" {
		return what + ", but in a folder with serializeNamespace false no document names a namespace: " +
			"the namespace comes from the GitTarget's one source namespace"
	}
	return fmt.Sprintf("%s, but spec.serializeNamespace is false, which says every document in this folder "+
		"belongs to namespace %q and names none; an edit of the object would write a second file for it",
		what, sourceNamespace)
}
