// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// Acceptance is the adoption gate between building the store and using it as the planning model.
// A folder is adopted only when it passes; any blocking refusal reconciles nothing until a human
// cleans the folder. It refuses:
//
//   - a duplicate manifest identity (we will not guess which copy the author meant);
//   - a managed file that is not entirely valid KRM, never an empty/non-KRM passenger. This is
//     what lets the store drop the per-document index: an accepted file's documents are contiguous;
//   - a standalone non-KRM or invalid YAML file;
//   - unwatched API-backed KRM: refused, never pruned;
//   - KRM the mapper cannot tie to a single served, watched resource and that is not allowlisted;
//   - a watched resource outside this GitTarget's scope (right kind, wrong namespace);
//   - a managed file mixing managed resources with an allowlisted non-API KRM document.
//
// Non-YAML files and standalone empty documents are ignored and never refuse.
//
// The mapping-aware refusals need an API source, so a structure-only store skips them and runs
// only the structural checks. See docs/spec/current-manifest-support-review.md.
type Acceptance struct {
	// Accepted is true only when no blocking refusal was found.
	Accepted bool
	// Issues names every refusal, each carrying the offending file and document so a
	// human (and GitTarget status) can resolve it. Empty when Accepted.
	Issues []AcceptanceIssue
	// Retained lists the allowlisted documents kept outside the managed model. It is
	// informational: retention never blocks acceptance on its own (only a managed
	// file that shares bytes with one does, via IssueMixedFile).
	Retained []RetainedDocument
}

// AcceptancePolicy configures the gate. The zero value allows no non-API KRM and
// restricts no scope, which is the structure-only analyzer / CLI default.
type AcceptancePolicy struct {
	// Allowlist names the non-API KRM kinds retained outside the managed model. It
	// is applied at store-build time (buildStoreFS), so allowlisted documents never
	// enter FilesByPath; the gate only refuses a managed file that illegally shares
	// bytes with one.
	Allowlist Allowlist
	// InScope reports whether a resolved resource belongs to this GitTarget's scope.
	// A nil predicate means "no scope restriction": every resolved resource is in
	// scope. The controller injects a namespace-aware predicate (M7); the CLI passes
	// nil.
	InScope func(types.ResourceIdentifier) bool
}

// IssueKind values added by the acceptance gate, beyond the structure-only
// IssueDuplicate / IssueNonKRM / IssueInvalidYAML the analyzer already reports.
const (
	// IssueImpureManagedFile marks a file holding managed resources that also holds a
	// non-managed document (empty/comment-only, non-KRM, or invalid YAML). A managed
	// file may contain only valid KRM documents.
	IssueImpureManagedFile IssueKind = "impure-managed-file"
	// IssueMixedFile marks a managed file that also holds an allowlisted non-API KRM
	// document. Allowlisted KRM must be retained in its own file.
	IssueMixedFile IssueKind = "mixed-managed-allowlisted"
	// IssueUnresolvedKRM marks recognised KRM the followability registry could not tie
	// to a single served, followable resource and that is not allowlisted (not served,
	// denied by policy, ambiguous, or missing a verb). It is refused, never pruned.
	IssueUnresolvedKRM IssueKind = "unresolved-krm"
	// IssueOutOfScope marks a watched kind whose resource falls outside this
	// GitTarget's scope (right kind, wrong namespace).
	IssueOutOfScope IssueKind = "out-of-scope"
	// IssueUnsupportedKustomize marks a kustomization using a feature the writer cannot map back
	// to editable source. The folder is refused rather than written, because the operator cannot
	// take responsibility for content produced that way.
	//
	// `patches:` is NOT on that list: a strategic-merge patch named by path is tolerated as
	// read-only build context. The shapes we cannot read still refuse by name.
	IssueUnsupportedKustomize IssueKind = "unsupported-kustomize"
	// IssueForeignFile marks a non-YAML regular file under spec.path that matches no
	// recognized role — the operator-exclusive subtree refuses content it cannot manage
	// (docs/spec/gittarget-folder-rule.md, "The folder rule"). Foreign YAML is already
	// refused as IssueNonKRM; this is the non-YAML case the gate was previously blind to.
	IssueForeignFile IssueKind = "foreign-file"
	// IssueFileTooLarge marks a manifest or a generator input larger than the operator reads
	// (MaxFileBytes). It is no foreign file: it may hold manifests, or be what a build needs, so leaving
	// it out of the folder is not always the fix.
	IssueFileTooLarge IssueKind = "file-too-large"
	// IssueForeignSymlink marks any symlink under spec.path. A writer could follow it out
	// of the subtree, so it is refused rather than silently skipped.
	IssueForeignSymlink IssueKind = "foreign-symlink"
	// IssueForeignSubmodule marks a gitlink / git submodule under spec.path — content the
	// operator cannot own or reason about.
	IssueForeignSubmodule IssueKind = "foreign-submodule"
	// IssueChartAtRoot marks a GitTarget path that is itself a Helm chart: Argo CD renders such a
	// path as Helm, so the operator's plain manifests there would never be applied.
	IssueChartAtRoot IssueKind = "chart-at-root"
	// IssueWriteIntoChart marks a planned write into a Helm chart's directory: chart files are never
	// written, as no file outside spec.path is.
	IssueWriteIntoChart IssueKind = "write-into-chart"
	// IssueSecondCopy marks a planned write that creates an object a document in an ignored file
	// under spec.path already declares: the applier reads the ignored file as a plain manifest, so a
	// second file for the object puts two copies in one build
	// (docs/spec/gittarget-folder-rule.md, "No second copy of an ignored object").
	IssueSecondCopy IssueKind = "second-copy"
	// IssueIgnoreShadowsManaged marks a spec.ignoredFiles pattern that would blind the operator to a
	// path it writes (§4.3): a catastrophic parse-time pattern, or — via the writer's
	// write-plan precondition — an ignore pattern matching a planned write/edit/delete path.
	// It surfaces as the GitTarget reason IgnoreShadowsManagedPath.
	IssueIgnoreShadowsManaged IssueKind = "ignore-shadows-managed"
	// IssueWriteEscapesScope marks a planned write whose path escapes the GitTarget write
	// scope (spec.path) — an absolute or ".."-escaping destination. It is the write-plan half
	// of the L1 write-boundary invariant: the operator reads shared context outside the scope
	// but never writes outside it. Enforced by the writer's pathScopePrecondition; today it is
	// defense-in-depth (planned write paths are base-relative by construction), made explicit
	// and tested per
	// docs/design/support-boundary/gittarget-granularity-and-cross-environment-edits.md §1.
	IssueWriteEscapesScope IssueKind = "write-escapes-scope"
	// IssueWriteFanIn marks a planned in-place edit of a source file that more than one
	// kustomize render path reaches with override entries at stake (write-fan-in > 1). Writing
	// the change through would corrupt what another render root renders, so the flush is
	// refused instead of falling back to write-through. It is the L2 write-boundary invariant
	// made explicit; the broader "any file shared by multiple render roots" generalization is
	// Per-render-root scoping would generalize this.
	IssueWriteFanIn IssueKind = "write-fan-in"
	// IssueRenderRefused marks a planned write that kustomize itself will not vouch for: the
	// flush was re-rendered with the write applied, and either the edited document did not
	// come out as the live object, or the write moved an object it never set out to touch.
	//
	// The write-plan half of "attribution may be heuristic, verification may not": the projection
	// is ALLOWED to guess which file an edit belongs in precisely because this refuses the guess
	// when the renderer disagrees. It must refuse LOUDLY, because a write that does not survive
	// the re-render would never converge and absorbing it leaves a resource silently un-mirrored.
	// See docs/design/support-boundary/render-attribution.md §5.
	IssueRenderRefused IssueKind = "kustomize-render-refused"
	// IssueRenderDoesNotMatchLive marks a rendered ${...} value whose corresponding live field is
	// absent or different. It is a runtime fidelity refusal, distinct from structural Git-path
	// acceptance and from a proposed write that fails the post-write render oracle.
	IssueRenderDoesNotMatchLive IssueKind = "render-does-not-match-live"
	// IssueUnplaceableEdit marks a live change the projection could not place in the source
	// document: the BUILD and the USER both rewrote one list whose elements carry no unique
	// name to pair the source's with the render's by (see SourceFormRefusedError).
	//
	// Aligning the two lists by position is not a conservative guess but measurably wrong:
	// kustomize's strategic merge PREPENDS a container a patch adds, so the source's first element
	// is not the render's first in exactly the case where it matters. Writing one element's fields
	// into another is corruption no re-render can catch, since the patch re-imposes its values.
	// This is the one place the oracle cannot see, so it must fail loudly.
	IssueUnplaceableEdit IssueKind = "unplaceable-edit"

	// IssueUnownedDeletePatch marks a removal or re-entry of an object an overlay inherits from its
	// base, refused because the path where the operator keeps that object's `$patch: delete` holds
	// something the operator did not write: a human-edited patch, or an unrelated file under the
	// same name. Overwriting it could lose someone's work, and retiring it could keep a deletion
	// the operator never made, so the batch commits nothing until the file is renamed or removed.
	// It also marks the re-entry of an object that some other `$patch: delete` keeps out of the
	// render: the operator cannot retire a patch it did not write, and upserting the hidden document
	// would report the object mirrored while the folder still builds without it.
	IssueUnownedDeletePatch IssueKind = "unowned-delete-patch"

	// A refusal made up purely of the write-boundary kinds above surfaces as the GitTarget
	// reason WriteBoundaryRefused rather than the umbrella UnsupportedContent: the folder holds
	// nothing the operator cannot manage, the edit simply had nowhere safe to land. See the
	// watch package's gitPathRefusalReason.
)

// Allowlist is the set of build-directive files that are retained on disk but never
// materialised — kustomization.yaml and friends. Membership is keyed by file
// basename, not GVK: a real kustomization.yaml carries no metadata.name, so it never
// becomes a KRM record and a GVK match would never see it. Matching the basename
// (as kustomize itself does) recognises the file regardless of its contents. The
// zero value allows nothing, the structure-only analyzer / legacy report default.
type Allowlist struct {
	names map[string]struct{}
}

// NewAllowlist builds an allowlist from the given file basenames. No names yields
// the empty allowlist (allows nothing).
func NewAllowlist(basenames ...string) Allowlist {
	if len(basenames) == 0 {
		return Allowlist{}
	}
	set := make(map[string]struct{}, len(basenames))
	for _, n := range basenames {
		set[n] = struct{}{}
	}
	return Allowlist{names: set}
}

// DefaultAllowlist returns the built-in build-directive allowlist: the kustomize
// entrypoint filenames, which are KRM but never served by the Kubernetes API. It
// returns a fresh value on every call, so no shared global state can be mutated.
func DefaultAllowlist() Allowlist {
	return NewAllowlist("kustomization.yaml", "kustomization.yml")
}

// WriterAllowlist returns the allowlist the live writer and resync apply build their store
// with: the kustomize build directives (DefaultAllowlist) plus the operator's own non-KRM
// bootstrap artifact, the ".sops.yaml" creation-rules config. That file legitimately lives in
// a managed subtree (it is staged by the bootstrap template when encryption is configured)
// but is never KRM the operator materialises, so the acceptance gate must retain it rather
// than refuse it as a standalone non-KRM file. Encrypted Secret payloads keep their own
// "<name>.sops.yaml" basenames and are still materialised as the KRM Secrets they are.
func WriterAllowlist() Allowlist {
	return NewAllowlist("kustomization.yaml", "kustomization.yml", ".sops.yaml")
}

// Allows reports whether the file at path is an allowlisted build directive,
// matching on basename.
func (a Allowlist) Allows(path string) bool {
	if a.names == nil {
		return false
	}
	_, ok := a.names[filepathBase(path)]
	return ok
}

// filepathBase returns the final path element of a slash-separated fs.FS path. The
// analyzer walks an fs.FS, whose paths always use "/" regardless of OS, so this is
// deliberately not filepath.Base (which would split on "\\" on Windows).
func filepathBase(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// Accept runs the adoption acceptance gate over a built store. The store must have
// been built with policy.Allowlist (via buildStoreFS or Scan) so that allowlisted
// documents are already in store.Retained rather than FilesByPath; Accept does not
// re-derive retention. It is a pure function of (store, policy) and writes nothing.
func Accept(store *ManifestStore, policy AcceptancePolicy) Acceptance {
	return acceptWith(store, policy, hasAPISource(store))
}

// AcceptStructureOnly runs only the refusals that are pure structural facts about the folder. It
// NEVER runs the mapping-aware ones, which depend on live discovery and can blink on a wobble.
//
// This is the live writer's entry point. Its store has a ready followability registry, so plain
// Accept would run the mapping refusals too — but the writer must refuse only on what is a problem
// from structure alone, never on a transient discovery fact.
func AcceptStructureOnly(store *ManifestStore) Acceptance {
	return acceptWith(store, AcceptancePolicy{}, false)
}

// acceptWith is the shared gate core. The structure-only refusals always run; the
// mapping-aware refusals run only when includeMapping is set (Accept, with an API
// source). The unsupported-kustomize refusal is structural and always runs.
func acceptWith(store *ManifestStore, policy AcceptancePolicy, includeMapping bool) Acceptance {
	var issues []AcceptanceIssue
	issues = append(issues, duplicateRefusals(store)...)
	issues = append(issues, recordlessRefusals(store)...)
	issues = append(issues, mixedFileRefusals(store)...)
	issues = append(issues, unsupportedKustomizeRefusals(store)...)
	// Structural foreign-content refusals and the parse-time spec.ignoredFiles denylist are
	// pure facts about the bytes/entries on disk, so they run on every path (live writer
	// and resync via AcceptStructureOnly, dry-run scan via Accept) and never false-refuse
	// on a discovery wobble.
	issues = append(issues, foreignContentRefusals(store)...)
	issues = append(issues, rootChartRefusals(store)...)
	issues = append(issues, store.IgnoreIssues...)
	if includeMapping {
		issues = append(issues, mappingRefusals(store, policy)...)
	}
	sortIssues(issues)
	return Acceptance{
		Accepted: len(issues) == 0,
		Issues:   issues,
		Retained: store.Retained,
	}
}

// unsupportedKustomizeRefusals refuses every retained kustomization.yaml the store marked
// Unsupported at build time. These are the cases where we already know the folder cannot
// be safely materialised, so the operator stops rather than write into it.
func unsupportedKustomizeRefusals(store *ManifestStore) []AcceptanceIssue {
	var out []AcceptanceIssue
	for _, rd := range store.Retained {
		if !rd.Unsupported {
			continue
		}
		// One code, three answers: a broken kustomization is the author's to fix, a
		// remote base is ours to support later, and a generator is the support boundary.
		// The construct that raised the refusal is the only thing that knows which, so
		// the classification is computed from the retention's own feature set here rather
		// than looked up per code.
		class := classifyKustomizeFeatures(rd.UnsupportedFeatures)
		out = append(out, AcceptanceIssue{
			Kind:          IssueUnsupportedKustomize,
			Path:          rd.Location.Path,
			DocumentIndex: rd.Location.DocumentIndex,
			// Same stem as the render-root refusal in scan_repo, from the same
			// classification: the two surfaces describe one directory and must not hand a
			// consumer two different answers about it. The tail differs because only this
			// one can point at a build-error diagnostic.
			Message: rd.Location.Path + ": " +
				unsupportedKustomizeDetail(class, rd.UnsupportedFeatures, "") +
				"; the operator will not write into this folder " +
				"(a kustomize-build-failed diagnostic on this path carries the build error)",
		}.classified(class))
	}
	return out
}

// duplicateRefusals refuses every duplicate manifest identity, naming the loser and
// the first-occurrence winner. Positions come from documentLocations, which
// reconstructs true file indices from record-less diagnostic gaps, so refused
// non-contiguous files still name the right documents.
func duplicateRefusals(store *ManifestStore) []AcceptanceIssue {
	docLoc := documentLocations(store)
	var out []AcceptanceIssue
	for _, path := range sortedKeys(store.FilesByPath) {
		for _, dm := range store.FilesByPath[path].Documents {
			if !store.IsDuplicate(dm) {
				continue
			}
			loser := docLoc[dm]
			winner := docLoc[store.ByManifestIdentity[dm.ManifestIdentity]]
			out = append(out, AcceptanceIssue{
				Kind:          IssueDuplicate,
				Path:          path,
				DocumentIndex: loser.DocumentIndex,
				// Two documents claim one identity; the author deletes or renames one.
				Solvable: true,
				Actor:    ActorRepositoryAuthor,
				Message: fmt.Sprintf("duplicate manifest identity %s at %s#%d; first occurrence at %s#%d",
					identityRef(dm.ManifestIdentity), path, loser.DocumentIndex,
					winner.FilePath, winner.DocumentIndex),
			})
		}
	}
	return out
}

// recordlessRefusals refuses the record-less documents — empty, non-KRM, invalid.
// Inside a managed file any of them makes the file impure (a managed file may hold
// only valid KRM); standalone, a non-KRM or invalid YAML file is the bucket-2
// dangerous unknown, while a standalone empty document is ignored.
func recordlessRefusals(store *ManifestStore) []AcceptanceIssue {
	var out []AcceptanceIssue
	for _, d := range store.Diagnostics {
		if issue, ok := recordlessRefusal(store, d); ok {
			out = append(out, issue)
		}
	}
	return out
}

// recordlessRefusal classifies one diagnostic into a refusal, or reports that it is
// not a blocking record-less fact (it accompanies a managed record, or is an
// ignored standalone empty document).
func recordlessRefusal(store *ManifestStore, d manifestedit.Diagnostic) (AcceptanceIssue, bool) {
	managed := store.FilesByPath[d.Path] != nil
	switch d.Reason {
	case manifestedit.ReasonEmptyDocument:
		if managed {
			return impureIssue(d, "an empty document"), true
		}
		return AcceptanceIssue{}, false
	case manifestedit.ReasonNotKRM:
		if managed {
			return impureIssue(d, "a non-KRM document"), true
		}
		if store.isReferencedValuesFile(d.Path) {
			// A values file a release names by a locally matching path — an Argo CD Application's
			// helm.valueFiles or a Flux HelmRelease's spec.chart.spec.valuesFiles — is NAMED
			// read-only context, not a stray: the repository points at it in a field we already
			// parse, so it is retained (never written) and must not refuse the folder it sits in.
			// This is a name match, not proof the deployer consumes the file. See
			// docs/design/support-boundary/values-file-projection.md §2 (Move 1).
			return AcceptanceIssue{}, false
		}
		return AcceptanceIssue{
			Kind: IssueNonKRM, Path: d.Path, DocumentIndex: d.DocumentIndex,
			Message:  "YAML with no recognized role; remove it, or name it in spec.ignoredFiles",
			Solvable: true, Actor: ActorRepositoryAuthor,
		}, true
	case manifestedit.ReasonInvalidYAML, manifestedit.ReasonMissingSopsKey:
		if managed {
			return impureIssue(d, "an invalid document"), true
		}
		return AcceptanceIssue{
			Kind: IssueInvalidYAML, Path: d.Path, DocumentIndex: d.DocumentIndex, Message: d.Message,
			// The document does not parse: one broken document away from working.
			Solvable: true, Actor: ActorRepositoryAuthor,
		}, true
	case manifestedit.ReasonNonEditable, manifestedit.ReasonDuplicateIdentity:
		// Accompany a managed record (handled by duplicateRefusals / the planner skip);
		// not a record-less gap.
		return AcceptanceIssue{}, false
	}
	return AcceptanceIssue{}, false
}

// impureIssue builds the all-or-nothing refusal for a non-managed document found in
// a managed file.
func impureIssue(d manifestedit.Diagnostic, what string) AcceptanceIssue {
	return AcceptanceIssue{
		Kind:          IssueImpureManagedFile,
		Path:          d.Path,
		DocumentIndex: d.DocumentIndex,
		// Split the file: the passenger document moves to one of its own.
		Solvable: true,
		Actor:    ActorRepositoryAuthor,
		Message: fmt.Sprintf(
			"a file with managed resources may contain only valid KRM documents; document #%d is %s",
			d.DocumentIndex, what),
	}
}

// mixedFileRefusals refuses a managed resource hiding in an allowlisted
// build-directive file. A whole-file retention (no identity) is retained cleanly; a
// retained entry that carries an identity is a named KRM record found inside an
// allowlisted file, which must not be silently un-managed.
func mixedFileRefusals(store *ManifestStore) []AcceptanceIssue {
	var out []AcceptanceIssue
	for _, rd := range store.Retained {
		if rd.Identity.Name == "" {
			continue // a clean whole-file retention, nothing to refuse
		}
		out = append(out, AcceptanceIssue{
			Kind:          IssueMixedFile,
			Path:          rd.Location.Path,
			DocumentIndex: rd.Location.DocumentIndex,
			// Move the kustomization into its own file.
			Solvable: true,
			Actor:    ActorRepositoryAuthor,
			Message: "managed resource " + identityRef(rd.Identity) +
				" must not live in the allowlisted build-directive file " + rd.Location.Path,
		})
	}
	return out
}

// mappingRefusals refuses every managed document whose mapping is not a watched,
// in-scope resolution. It is called only when the store has an API source. Each
// document's true file position comes from documentLocations (reconstructed from the
// record-less diagnostic gaps), so a refusal names the right document even in an
// impure, non-contiguous file.
func mappingRefusals(store *ManifestStore, policy AcceptancePolicy) []AcceptanceIssue {
	docLoc := documentLocations(store)
	var out []AcceptanceIssue
	for _, path := range sortedKeys(store.FilesByPath) {
		for _, dm := range store.FilesByPath[path].Documents {
			if store.IsDuplicate(dm) {
				continue // already refused as a duplicate
			}
			if issue, ok := mappingRefusal(docLoc[dm], dm, policy); ok {
				out = append(out, issue)
			}
		}
	}
	return out
}

// mappingRefusal classifies one document's followability outcome into a refusal, or
// reports that it is an accepted, in-scope, followable resource. The registry is the
// single owner of *why* a type is not followable; acceptance only needs the verdict,
// so every not-followable case collapses to one refusal.
func mappingRefusal(ref RecordRef, dm *DocumentModel, policy AcceptancePolicy) (AcceptanceIssue, bool) {
	switch dm.Mapping {
	case MappingFollowable:
		if outOfScope(dm, policy) {
			// Right kind, wrong namespace: only the person who owns the GitTarget can
			// widen its scope, and their wizard may not have that person on the screen.
			return refusal(IssueOutOfScope, ref,
				"followable kind out of this GitTarget's scope: "+identityRef(dm.ManifestIdentity),
				Classification{Solvable: true, Actor: ActorPlatformOperator}), true
		}
		return AcceptanceIssue{}, false
	case MappingNotFollowable:
		// One code, two answers, and the registry is the only thing that knows which:
		// a kind the cluster has never heard of is one CRD install away from working,
		// while a kind that is served but ambiguous, or missing a verb, is not something
		// anyone can fix from here. resolveMapping records the answer it saw.
		return refusal(IssueUnresolvedKRM, ref,
			"KRM "+identityRef(dm.ManifestIdentity)+" is not a followable resource type",
			dm.MappingRefusal), true
	case MappingNoSource:
		// hasAPISource gates this call, so a lone no-source document among followable
		// ones is not judged on followability grounds.
		return AcceptanceIssue{}, false
	}
	return AcceptanceIssue{}, false
}

// outOfScope reports whether a resolved document falls outside the policy scope. A
// nil predicate means no scope restriction.
func outOfScope(dm *DocumentModel, policy AcceptancePolicy) bool {
	return policy.InScope != nil && dm.ResourceIdentity != nil && !policy.InScope(*dm.ResourceIdentity)
}

// refusal builds a per-document refusal at the given reference, carrying the
// classification its caller decided on.
func refusal(kind IssueKind, ref RecordRef, message string, class Classification) AcceptanceIssue {
	return AcceptanceIssue{
		Kind:          kind,
		Path:          ref.FilePath,
		DocumentIndex: ref.DocumentIndex,
		Message:       message,
		Solvable:      class.Solvable,
		Actor:         class.Actor,
	}
}

// hasAPISource reports whether any managed document was judged against a ready API
// source. A structure-only store leaves every document MappingNoSource, so the
// followability-aware refusals are skipped.
func hasAPISource(store *ManifestStore) bool {
	for _, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			if dm.Mapping != MappingNoSource {
				return true
			}
		}
	}
	return false
}

// sortIssues orders issues deterministically by file path, then document index, then
// kind, so status/JSON/text output is stable.
func sortIssues(issues []AcceptanceIssue) {
	sort.SliceStable(issues, func(i, j int) bool {
		a, b := issues[i], issues[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.DocumentIndex != b.DocumentIndex {
			return a.DocumentIndex < b.DocumentIndex
		}
		return a.Kind < b.Kind
	})
}
