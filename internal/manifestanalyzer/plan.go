// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// Plan is a pure function of (ManifestStore, desired set, policy): the same value the live writer
// applies, scan mode renders, the CLI prints and status summarizes. It carries enough detail to
// render text/JSON/status without recomputing any decision.
// See docs/spec/current-manifest-support-review.md.
type Plan struct {
	// Actions are the decided changes, in a deterministic order (by file path, then
	// document index, then identity), so output is stable regardless of map
	// iteration order. A resource already in sync produces NO action — the plan
	// lists only what would change.
	Actions []PlanAction
	// Diagnostics are planning-level problems (e.g. a touched file whose bytes were
	// not provided for hydration). Store-level diagnostics stay on the ManifestStore.
	Diagnostics []manifestedit.Diagnostic
	// RetainedOrphans counts the managed drops the sweep policy SUPPRESSED: documents
	// that would have been PlanDropOrphan under SweepDropOrphans and produced no action
	// at all under SweepRetainOrphans. It exists because a suppressed drop leaves no other
	// trace — the whole point is that it is absent from Actions, so nothing downstream
	// could otherwise tell "the mirror is converged" from "the mirror has stale documents
	// the policy is deliberately keeping". Purely informational: it is a count, not an
	// action, and it never reaches the commit path.
	RetainedOrphans int
	// RetainedOrphansByType breaks the same population down by resource TYPE. A bare total names
	// nothing an operator can go and look at. Keyed by the type alone, never by object identity:
	// the consumers publish group/version/resource, so per-object keys would be one map entry per
	// document for a series they all share.
	RetainedOrphansByType map[schema.GroupVersionResource]int
}

// PlanActionKind enumerates what a single action does. The seven kinds are the
// full vocabulary the materialized model speaks; which milestone *emits* each is
// noted below, because M3 (this milestone) computes the plan from a whole desired
// set, while a few kinds only arise once the apply/event layers land.
type PlanActionKind string

const (
	// PlanCreate places a desired resource that has no managed document in Git yet.
	// The target path is a placement decision made at apply time (M7), so a create
	// action carries the Desired object but a zero Ref.
	PlanCreate PlanActionKind = "create"
	// PlanPatch edits an existing document field-by-field (Decide said the Git
	// document differs from desired and a mapping-root patch is possible).
	PlanPatch PlanActionKind = "patch"
	// PlanReplace re-renders an existing document canonically (Decide could not
	// patch field-by-field, e.g. a non-mapping root).
	PlanReplace PlanActionKind = "replace"
	// PlanDeleteDocument removes one document from a multi-document file. The
	// full-snapshot BuildPlan does not emit it — a resync managed drop is a
	// PlanDropOrphan — but the steady-state per-event path does: PlanDelete (M6) emits
	// it for a single live DELETE event, the design's "Two Paths, One Plan Type". Whether
	// removing the document also empties the file (a follow-on file delete) is realized
	// mechanically at apply time (M7), so a delete is one PlanDeleteDocument either way.
	PlanDeleteDocument PlanActionKind = "delete-document"
	// PlanDeleteFile removes a whole file (its last managed document was dropped).
	// Like PlanDeleteDocument it is realized at apply time (M7), not emitted by the
	// M3 planner. Reserved here for completeness.
	PlanDeleteFile PlanActionKind = "delete-file"
	// PlanDropOrphan deletes a watched resource the API no longer has — the managed
	// drop. It is emitted only for a document whose GVK the registry resolved to a
	// followable resource (MappingFollowable) that has no desired counterpart.
	// Duplicate identities and not-followable KRM produce NO plan action: they are
	// acceptance facts (M4), not planning outcomes. Allowlisted non-API KRM produces
	// none either (it never resolves to a followable resource).
	PlanDropOrphan PlanActionKind = "drop-orphan"
	// PlanSkip marks a document that exists but cannot be edited in place
	// (encrypted, a disallowed construct, or a soft Decide skip). It is reported,
	// never silently acted on.
	PlanSkip PlanActionKind = "skip"
)

// PlanAction is one decided change over a single document or desired resource.
type PlanAction struct {
	// Kind is what the action does.
	Kind PlanActionKind
	// Ref is the Git document the action concerns. It is the zero value for
	// PlanCreate, which has no existing location.
	Ref RecordRef
	// Identity is the manifest identity (apiVersion + kind + namespace + name)
	// involved, always set.
	Identity manifestedit.Identity
	// Resource is the resolved API-side identity (GVR + namespace + name). For a
	// desired-side action (create / patch / replace / skip) it is the cluster-truth
	// identity carried on the DesiredResource, so a create carries everything
	// ResourceIdentifier.ToGitPath needs to place a new file at apply time (M7)
	// without re-resolving the mapping. For a Git-only managed drop it is the
	// store-resolved identity. It is the zero value only when neither is known (a
	// skip over a document a structure-only store never resolved).
	Resource types.ResourceIdentifier
	// Desired is the clean object Git should contain, set for create/patch/replace
	// and nil for removals and skips.
	Desired *unstructured.Unstructured
	// Generated marks a PlanDropOrphan of an object a configMapGenerator renders rather than
	// of a document: Ref names its kustomization, and the drop removes the generator entry.
	Generated bool
	// Reason is a human-readable explanation, carried so renderers and status need
	// no recomputation.
	Reason string
}

// Counts returns the number of actions per kind, for a bounded status summary.
func (p Plan) Counts() map[PlanActionKind]int {
	out := make(map[PlanActionKind]int)
	for _, a := range p.Actions {
		out[a.Kind]++
	}
	return out
}

// DesiredResource is one resource in the COMPLETE desired snapshot the planner
// compares Git against: a resource the cluster currently has, paired with the
// API-side identity the controller already resolved from the GVR it watched (or the
// CLI from the mapper). Carrying the ResourceIdentifier is what lets a create place
// its new file (ResourceIdentifier.ToGitPath) at apply time (M7) without re-resolving
// the mapping.
//
// A FULL-SNAPSHOT input, never a partial batch: BuildPlan mark-and-sweeps every watched document
// absent from this set as a managed drop.
//
// Object must be non-nil. A nil entry is malformed, deliberately NOT a delete tombstone: in a
// sweeping planner a lone tombstone is indistinguishable from "every other document is an orphan".
// It cannot be skipped either, since skipping would leave the matching document unmatched and let
// the sweep DROP it. BuildPlan instead protects that document and emits a diagnostic. A genuine
// per-event delete is PlanDelete, which targets one identity and never sweeps.
type DesiredResource struct {
	Resource types.ResourceIdentifier
	Object   *unstructured.Unstructured
	// UID and ResourceVersion name the live version Object was read at. They are carried beside it
	// because a sanitized object has neither; the planner does not read them, and a producer that
	// observed no live object leaves them empty.
	UID             string
	ResourceVersion string
	// Whole is the live version with what Object leaves out, as JSON. The planner does not read it, and only a
	// producer whose reader needs it fills it in.
	Whole []byte
}

// SweepMode decides whether the Git-only mark-and-sweep may turn an unmatched managed
// document into a managed drop. It is the planner-local shape of a GitTarget's
// spec.prune.mode, kept as its own type (like PlacementPolicy) so manifestanalyzer stays
// free of any Kubernetes API type dependency.
//
// Only the INFERRED deletion path is modelled here: an explicit DELETE never reaches this planner,
// so PruneNever and PruneOnEvent both map to SweepRetainOrphans. They differ only on the path this
// type knows nothing about.
type SweepMode string

const (
	// SweepUnspecified is the ZERO VALUE, and it RETAINS.
	//
	// The direction is not arbitrary. A caller that forgets this field gets the outcome
	// whose failure mode is a stale document; the other default's failure mode is deleting
	// a tenant's manifests from a snapshot that was never authoritative. Every production
	// caller sets the field explicitly regardless — this is the backstop for the one that
	// is added later, not a default anyone should rely on.
	SweepUnspecified SweepMode = ""
	// SweepRetainOrphans emits no managed drop. An unmatched document produces no action
	// at all, so it is absent from the plan, the plan's action ordering, and the commit —
	// it is not a filtered-out action but an action that was never planned.
	SweepRetainOrphans SweepMode = "retain"
	// SweepDropOrphans emits PlanDropOrphan for every unmatched, followable managed
	// document in scope: full desired-state convergence.
	SweepDropOrphans SweepMode = "drop"
)

// DropsOrphans reports whether this mode may emit a managed drop. Only SweepDropOrphans
// does; every other value, including an unrecognized one, retains.
func (m SweepMode) DropsOrphans() bool { return m == SweepDropOrphans }

// Policy is the injected planning policy. The planner stays a pure function and
// pulls every cluster-shaped or rendering-shaped decision out into this struct, so
// the production wiring (manifestreport.Project / EditOptions) lives at the call
// sites and tests can substitute their own.
type Policy struct {
	// Project maps a live API object to the clean desired state Git should contain.
	// A nil Project is treated as an identity passthrough (the object compared as-is).
	Project func(*unstructured.Unstructured) *unstructured.Unstructured
	// EditOptions are the manifestedit options (canonical renderer, list-match) used
	// when Decide must compare and choose patch vs. whole-replace.
	EditOptions manifestedit.EditOptions
	// Sweep decides whether the Git-only mark-and-sweep may emit managed drops. Its zero
	// value retains, so every caller that wants convergence must say so — see SweepMode.
	Sweep SweepMode
}

// BuildPlan computes the Plan from the store, the bytes backing it, the COMPLETE desired snapshot
// and the policy.
//
// The full-snapshot planner: it mark-and-sweeps, so desired MUST be the whole desired state, never
// a partial batch. The per-event removal path is PlanDelete.
//
// Under a structure-only store (no resolved mappings) no managed drop is emitted, preserving the
// no-cluster promise even if a desired set is passed by mistake. policy.Sweep is a second,
// independent gate on the same deletions, and its zero value retains.
func BuildPlan(
	store *ManifestStore,
	files []manifestedit.FileContent,
	desired []DesiredResource,
	policy Policy,
) Plan {
	return BuildScopedPlan(store, files, desired, policy, allInScope)
}

// allInScope is BuildPlan's whole-folder sweep predicate: every managed document is in
// scope, so the Git-only sweep considers all of them. It makes BuildPlan a special case of
// BuildScopedPlan with byte-identical behaviour.
func allInScope(types.ResourceIdentifier) bool { return true }

// BuildScopedPlan is BuildPlan restricted to the documents inScope reports: the sweep only touches
// a managed document whose RESOLVED identity is in scope, so no sibling type is collaterally
// deleted. The per-type primitive: a reconcile passes that type's objects with a matching
// predicate, a sweep passes an EMPTY desired set with the same one. The caller MUST keep desired
// in scope, since it is the scope on the upsert side.
//
// With allInScope this is exactly BuildPlan, so the two share one implementation and one set of
// safety guarantees. See docs/spec/type-lifecycle-events-and-wobble-settling.md.
func BuildScopedPlan(
	store *ManifestStore,
	files []manifestedit.FileContent,
	desired []DesiredResource,
	policy Policy,
	inScope func(types.ResourceIdentifier) bool,
) Plan {
	project := policy.Project
	if project == nil {
		project = func(obj *unstructured.Unstructured) *unstructured.Unstructured { return obj }
	}
	b := &planBuilder{
		store:         store,
		project:       project,
		opts:          policy.EditOptions,
		contentByPath: indexContent(files),
		docLoc:        documentLocations(store),
		nonClaiming:   nonClaimingIdentities(store),
		collided:      collidedIdentities(store),
		matched:       map[*DocumentModel]bool{},
		inScope:       inScope,

		matchedGenerated: map[*GeneratedObject]bool{},
		sweep:            policy.Sweep,
	}

	// Desired side: create / patch / replace / skip for every cluster object, and
	// mark the documents it matched so the Git-only sweep below does not drop them.
	for _, dr := range desired {
		if dr.Object == nil {
			// A malformed snapshot entry. It is NOT a delete tombstone, but it cannot be
			// silently skipped either: this planner sweeps, so an unmatched managed
			// document would be dropped. Protect the matching document and diagnose
			// instead — a nil object must never cause a destructive drop.
			b.protectFromSweep(dr)
			continue
		}
		b.planDesired(dr)
	}

	// Git-only side: documents with no desired counterpart — managed drops for
	// watched resources the API no longer has, skips for non-editable constructs,
	// and nothing at all for duplicates and unwatched API-backed KRM (acceptance
	// facts, not plan actions).
	for _, path := range sortedKeys(store.FilesByPath) {
		for _, dm := range store.FilesByPath[path].Documents {
			b.planGitOnly(dm)
		}
	}
	// The render's other members: what a configMapGenerator renders is as much the folder's
	// content as a document is, so an object the cluster no longer has is swept the same way.
	for _, g := range store.generated {
		b.planGeneratedOnly(g)
	}

	sortActions(b.actions)
	return Plan{
		Actions:               b.actions,
		Diagnostics:           b.diags,
		RetainedOrphans:       b.retained,
		RetainedOrphansByType: b.retainedByType,
	}
}

// planBuilder accumulates a plan's actions and diagnostics while BuildPlan walks
// the desired set and the store. It keeps the resolved inputs in one place so the
// per-document classifiers stay small, and keeps Plan itself a pure value type.
type planBuilder struct {
	store         *ManifestStore
	project       func(*unstructured.Unstructured) *unstructured.Unstructured
	opts          manifestedit.EditOptions
	contentByPath map[string][]byte
	docLoc        map[*DocumentModel]RecordRef
	nonClaiming   map[manifestedit.Identity]bool
	collided      map[manifestedit.Identity]bool

	matched map[*DocumentModel]bool
	// matchedGenerated is the generated objects a desired object matched, the sweep's other half.
	matchedGenerated map[*GeneratedObject]bool
	actions          []PlanAction
	diags            []manifestedit.Diagnostic
	// inScope gates the Git-only sweep to a subset of resolved resource identities. For the
	// whole-folder BuildPlan it is allInScope (always true); for a per-type reconcile/sweep
	// it matches one type's (group, resource), so out-of-scope documents are never dropped.
	inScope func(types.ResourceIdentifier) bool
	// sweep decides whether an in-scope, unmatched document becomes a managed drop at all.
	// It is orthogonal to inScope: inScope answers "is this document any of my business",
	// sweep answers "may I delete the ones that are".
	sweep SweepMode
	// retained counts the in-scope managed drops sweep suppressed, surfaced as
	// Plan.RetainedOrphans, and retainedByType breaks that count down by resource type.
	retained       int
	retainedByType map[schema.GroupVersionResource]int
}

// planDesired classifies one desired resource against the store and appends its
// action (or, for a no-op, nothing). dr.Resource is the cluster-truth identity, so
// every desired-side action carries it — a create included.
func (b *planBuilder) planDesired(dr DesiredResource) {
	obj := dr.Object
	id := identityOfObject(obj)
	if b.collided[id] {
		// A duplicate-identity collision refuses the whole GitTarget at acceptance
		// (M4): neither the winner nor the losers of a collided identity produce a
		// plan action. Suppress it here so an arbitrary copy is never edited.
		return
	}
	dm := b.store.ByManifestIdentity[id]
	if dm == nil {
		// No document claims this identity. If a non-claiming construct document
		// already holds it, Git has it but cannot edit it: defer to the skip the
		// Git-only sweep emits, rather than report a contradictory create. Only a
		// truly absent resource is a create.
		if b.nonClaiming[id] {
			return
		}
		// A configMapGenerator renders it: there is nothing to create, and its write goes into the
		// generator's inputs, which only the writer plans (PlanGeneratedWrite). It is matched, so
		// the sweep keeps its entry.
		if generated := b.store.GeneratedObjectsFor(obj); len(generated) > 0 {
			for _, g := range generated {
				b.matchedGenerated[g] = true
			}
			return
		}
		b.actions = append(b.actions, PlanAction{
			Kind:     PlanCreate,
			Identity: id,
			Resource: dr.Resource,
			Desired:  b.project(obj),
			Reason:   "desired resource has no managed document in Git; placement is decided at apply time",
		})
		return
	}

	b.matched[dm] = true
	ref := b.docLoc[dm]
	if !dm.Editable {
		// Claims its identity but is not patchable in place (encrypted, or a
		// disallowed construct that still carries an identity): reported, never edited.
		b.actions = append(b.actions, PlanAction{
			Kind: PlanSkip, Ref: ref, Identity: id, Resource: dr.Resource,
			Reason: skipReason(dm.Cause),
		})
		return
	}

	content, ok := b.contentByPath[ref.FilePath]
	if !ok {
		b.diags = append(b.diags, manifestedit.Diagnostic{
			Level: manifestedit.DiagWarning, Path: ref.FilePath, DocumentIndex: ref.DocumentIndex,
			Message: "no file content provided for hydration; cannot plan this document",
		})
		b.actions = append(b.actions, PlanAction{
			Kind: PlanSkip, Ref: ref, Identity: id, Resource: dr.Resource,
			Reason: "file content unavailable for planning",
		})
		return
	}

	gitDoc, _ := manifestedit.NewDocumentAt(ref.FilePath, content, ref.DocumentIndex)
	decision := manifestedit.Decide(manifestedit.Comparison{
		Git: gitDoc, Desired: b.project(obj), Options: b.opts,
	})
	if kind, action := actionFromDecision(decision.Action); action {
		b.actions = append(b.actions, PlanAction{
			Kind: kind, Ref: ref, Identity: id, Resource: dr.Resource,
			Desired: b.project(obj), Reason: decision.Reason,
		})
	}
}

// protectFromSweep handles a desired entry whose Object is nil. A nil object is a
// malformed snapshot entry, never a delete tombstone — but because BuildPlan
// mark-and-sweeps, simply ignoring it would leave the matching managed document
// unmatched and let the Git-only sweep drop it. So the matching document (resolved
// by resource identity) is marked matched, protecting it from the sweep, and a
// diagnostic records the malformed entry so the operator knows the snapshot was
// incomplete. A nil entry that matches no managed document is inert (still diagnosed).
func (b *planBuilder) protectFromSweep(dr DesiredResource) {
	d := manifestedit.Diagnostic{
		Level: manifestedit.DiagWarning,
		Message: fmt.Sprintf(
			"desired snapshot entry for %s has no object; protected from sweep (malformed entry, not a delete)",
			dr.Resource.Key()),
	}
	for _, g := range b.store.generated {
		if g.Resource != nil && *g.Resource == dr.Resource {
			b.matchedGenerated[g] = true
		}
	}
	if dm := b.store.ByResourceIdentity[dr.Resource]; dm != nil {
		b.matched[dm] = true
		ref := b.docLoc[dm]
		d.Path = ref.FilePath
		d.DocumentIndex = ref.DocumentIndex
	}
	b.diags = append(b.diags, d)
}

// planGitOnly classifies one Git document that no desired object matched.
func (b *planBuilder) planGitOnly(dm *DocumentModel) {
	if b.matched[dm] {
		return
	}
	if b.inScope != nil && !b.inScope(resourceOf(dm)) {
		// A per-type plan only sweeps its own type. A document of any other type — and any
		// unresolved/non-claiming document, whose resourceOf is the zero identity — is left
		// exactly as Git holds it, never dropped or even reported.
		return
	}
	if b.collided[dm.ManifestIdentity] {
		// Duplicate-identity collision: an acceptance fact (M4 refuses the folder),
		// never a plan action — for the first-occurrence winner or its losers.
		return
	}
	ref := b.docLoc[dm]
	if !dm.claimsIdentity() {
		// A disallowed construct that does not claim an identity: surfaced as a skip
		// so an operator sees a document Git holds but the editor refuses.
		b.actions = append(b.actions, PlanAction{
			Kind: PlanSkip, Ref: ref, Identity: dm.ManifestIdentity, Resource: resourceOf(dm),
			Reason: skipReason(dm.Cause),
		})
		return
	}
	// A claiming document with no desired counterpart. Only a followable resource —
	// one the registry resolved to a served, policy-allowed GVR — is dropped.
	// Not-followable KRM and no-source documents produce no action: they are refused
	// at acceptance, never pruned.
	if dm.Mapping != MappingFollowable {
		return
	}
	if !b.sweep.DropsOrphans() {
		// The target's prune policy keeps inferred deletions off. The drop is not planned
		// at all — not planned and then filtered — so it cannot reach the plan's action
		// list, its ordering, or the commit. Counting it is the only trace it leaves.
		b.retain(resourceOf(dm))
		return
	}
	b.actions = append(b.actions, PlanAction{
		Kind: PlanDropOrphan, Ref: ref, Identity: dm.ManifestIdentity, Resource: resourceOf(dm),
		Reason: "watched resource absent from the cluster: managed drop",
	})
}

// retain counts one drop the prune policy suppressed.
func (b *planBuilder) retain(id types.ResourceIdentifier) {
	b.retained++
	if b.retainedByType == nil {
		b.retainedByType = map[schema.GroupVersionResource]int{}
	}
	b.retainedByType[schema.GroupVersionResource{
		Group: id.Group, Version: id.Version, Resource: id.Resource,
	}]++
}

// planGeneratedOnly classifies one generated object that no desired object matched, as
// planGitOnly does a document: only one the registry names as a followable resource, in scope,
// is dropped, and only under a prune policy that drops orphans.
func (b *planBuilder) planGeneratedOnly(g *GeneratedObject) {
	if b.matchedGenerated[g] || g.Resource == nil {
		return
	}
	if b.inScope != nil && !b.inScope(*g.Resource) {
		return
	}
	if !b.sweep.DropsOrphans() {
		b.retain(*g.Resource)
		return
	}
	b.actions = append(b.actions, PlanAction{
		Kind:      PlanDropOrphan,
		Ref:       RecordRef{FilePath: g.GeneratedIn},
		Identity:  g.Identity(),
		Resource:  *g.Resource,
		Generated: true,
		Reason:    "generated resource absent from the cluster: its configMapGenerator entry is dropped",
	})
}

// actionFromDecision maps a manifestedit decision intent to a plan action kind. The
// boolean is false for ActionNoChange, which produces no plan action: an in-sync
// document is not a change. ActionDelete cannot arise here (desired is non-nil), so
// it falls through to a defensive skip.
func actionFromDecision(a manifestedit.DecisionAction) (PlanActionKind, bool) {
	switch a {
	case manifestedit.ActionNoChange:
		return "", false
	case manifestedit.ActionPatch:
		return PlanPatch, true
	case manifestedit.ActionReplace:
		return PlanReplace, true
	case manifestedit.ActionSkip:
		return PlanSkip, true
	case manifestedit.ActionDelete:
		return PlanSkip, true
	default:
		return PlanSkip, true
	}
}

// documentLocations indexes every managed document to its (file path, document index).
// DocumentModel stores neither: the path is the map key, and the position is reconstructed from
// record-less diagnostic gaps. Exact for every file, contiguous or not, so a plan's reference
// targets the right document even in an impure managed file the gate is refusing.
func documentLocations(store *ManifestStore) map[*DocumentModel]RecordRef {
	diagsByPath := diagnosticsByPath(store.Diagnostics)
	out := map[*DocumentModel]RecordRef{}
	for path, fm := range store.FilesByPath {
		idxs := reconstructManagedIndices(fm, gapIndices(diagsByPath[path]))
		for i, dm := range fm.Documents {
			out[dm] = RecordRef{FilePath: path, DocumentIndex: idxs[i]}
		}
	}
	return out
}

// nonClaimingIdentities collects the manifest identities held only by documents
// that do not claim their identity (disallowed constructs). The desired side uses
// it to defer to the Git-only skip instead of reporting a contradictory create.
func nonClaimingIdentities(store *ManifestStore) map[manifestedit.Identity]bool {
	out := map[manifestedit.Identity]bool{}
	for _, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			if !dm.claimsIdentity() {
				out[dm.ManifestIdentity] = true
			}
		}
	}
	return out
}

// collidedIdentities collects every manifest identity involved in a duplicate
// collision — the identities for which IsDuplicate flags at least one loser, which
// by definition also covers the first-occurrence winner that shares the identity.
// A duplicate collision refuses the whole GitTarget at acceptance (M4), so the
// planner emits no action for either copy; this set is how it suppresses both.
func collidedIdentities(store *ManifestStore) map[manifestedit.Identity]bool {
	out := map[manifestedit.Identity]bool{}
	for _, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			if store.IsDuplicate(dm) {
				out[dm.ManifestIdentity] = true
			}
		}
	}
	return out
}

// resourceOf returns the resolved resource identity of a document, or the zero
// value when the mapper left it unresolved.
func resourceOf(dm *DocumentModel) types.ResourceIdentifier {
	if dm != nil && dm.ResourceIdentity != nil {
		return *dm.ResourceIdentity
	}
	return types.ResourceIdentifier{}
}

// skipReason renders a display reason for a skipped document from its structured
// cause, never from a diagnostic message string.
func skipReason(c DocumentCause) string {
	switch c.Kind {
	case CauseEncrypted:
		return "encrypted document: cannot patch in place"
	case CauseNonEditable:
		if c.Detail != "" {
			return "not editable: " + c.Detail
		}
		return "not editable"
	case CauseNone:
		return "document cannot be edited in place"
	default:
		return "document cannot be edited in place"
	}
}

// identityOfObject reads the manifest identity from a live API object, matching how
// manifestedit derives identity from YAML.
func identityOfObject(obj *unstructured.Unstructured) manifestedit.Identity {
	return manifestedit.Identity{
		APIVersion: obj.GetAPIVersion(),
		Kind:       obj.GetKind(),
		Namespace:  obj.GetNamespace(),
		Name:       obj.GetName(),
	}
}

// indexContent maps each file path to its raw bytes for document hydration.
func indexContent(files []manifestedit.FileContent) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for _, f := range files {
		out[f.Path] = f.Content
	}
	return out
}

// sortedKeys returns the file paths of the store's managed files in sorted order,
// so the Git-only sweep is deterministic.
func sortedKeys(m map[string]*FileModel) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortActions orders actions deterministically by file path, then document index,
// then identity. Creates (zero Ref) group first, ordered by identity.
func sortActions(actions []PlanAction) {
	sort.SliceStable(actions, func(i, j int) bool {
		a, b := actions[i], actions[j]
		if a.Ref.FilePath != b.Ref.FilePath {
			return a.Ref.FilePath < b.Ref.FilePath
		}
		if a.Ref.DocumentIndex != b.Ref.DocumentIndex {
			return a.Ref.DocumentIndex < b.Ref.DocumentIndex
		}
		return identityString(a.Identity) < identityString(b.Identity)
	})
}

// identityString renders a manifest identity for stable sorting.
func identityString(id manifestedit.Identity) string {
	return id.APIVersion + "/" + id.Kind + "/" + id.Namespace + "/" + id.Name
}
