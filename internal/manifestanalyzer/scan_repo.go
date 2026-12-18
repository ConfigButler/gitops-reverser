// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Repo discovery (the onboarding scan): walks a WHOLE repository once, enumerates candidate
// GitTarget subtrees, classifies each layout, runs the same acceptance gate the operator runs, and
// emits a machine-readable report. What a kustomize build renders and reads, what its generators
// read, and who applies a folder are the dependency graph's answers (RepoGraph), the ones the
// operator's writer acts on; the scan holds no walk of its own over the kustomizations.
//
// It REPORTS, it does not PROPOSE: no GitTarget/WatchRule generation, no repo-level refuse exit. The
// one thing it suggests is the spec.ignoredFiles lines that would clear a candidate's refusals.
// See docs/design/support-boundary/repo-discovery-and-onboarding-scan.md and
// docs/design/onboarding-cli-improvements.md.

// Layout is the structural shape of a candidate subtree. Layout and acceptedByOperator are
// two distinct truths: a kustomize-overlay has a well-understood layout and is now adopted
// when its render scope passes the gate, but its editable count can still be 0 when every
// rendered field is base-owned.
type Layout string

const (
	// LayoutPlain is a directory of raw KRM documents with explicit namespaces and no
	// kustomization — the "one plain folder per environment" launch layout. Accepted.
	LayoutPlain Layout = "plain"
	// LayoutKustomizeSingle is a self-contained render root: one kustomization whose
	// resources graph stays within its own subtree (local files, or a base directory
	// nested underneath it). Accepted — the operator can render the whole subtree.
	LayoutKustomizeSingle Layout = "kustomize-single"
	// LayoutKustomizeOverlay is a render root that reaches a base kustomization OUTSIDE
	// its own subtree (the classic base/ + overlays/{env} shape reached via ../../base).
	// Render-root scoping shipped, so the operator adopts it when the adoption gate accepts
	// its render scope; the editable count shows how much of the render the overlay owns (a
	// pure passthrough overlay is adopted yet editable: 0). It is a distinct layout from
	// kustomize-single because it still renders — and cannot edit — an out-of-subtree base.
	LayoutKustomizeOverlay Layout = "kustomize-overlay"
	// LayoutRefusedStructural is a render root whose kustomization uses a feature the
	// contextual-namespace writer cannot map back to editable source (helm inflation,
	// generators, patches, components, name(pre|suf)fix, remote bases, malformed
	// images/replicas). This is the support boundary: the folder cannot be adopted as it
	// stands, and each refusal says whether anyone can solve that.
	LayoutRefusedStructural Layout = "refused-structural"
)

// ReasonRefusedStructural is the support boundary: a render root whose kustomization
// uses a construct the writer cannot map back to editable source. It is the only render-root
// refusal reason now that external-base overlays are adopted through render-root scoping (the
// former forward-looking overlay-fan-out-unsupported reason is retired; the public
// pkg/manifestanalyzer constant is kept for consumers pinning the string, but the classifier no
// longer emits it). An overlay refused for a real structural fault carries that fault's own
// gate-issue code instead.
const ReasonRefusedStructural = "refused-structural"

// RefusalReason is one machine-readable reason a candidate is not accepted, with a
// human detail. A candidate carries none when accepted.
type RefusalReason struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	// Path is the file or folder the refusal is about, slash and relative to the repo root; empty
	// when it is about the candidate as a whole.
	Path string `json:"path,omitempty"`
	// Fix says what clears it, when the detail does not say so itself.
	Fix string `json:"fix,omitempty"`
	// Solvable and Actor carry the refusal's own answer to "can this be solved, and by
	// whom" — projected verbatim from the acceptance issue that raised it, or decided by
	// the raise site for the reasons that are not issue kinds. Empty means unclassified; say
	// nothing about whether it can be solved.
	Solvable bool  `json:"solvable"`
	Actor    Actor `json:"actor,omitempty"`
}

// RenderedTypes is what a folder renders, keeping the PAIRING between a type and the namespace it
// lands in. A set of types beside a set of namespaces loses it: a Deployment into frontend and a
// Service into backend would read as four combinations, and a tool generating one rule per pair
// would authorize two that match nothing.
//
// For a render root the sets come off the graph's kustomize build, so an outside base is included
// and a `namespace:` transformer is applied. A root that failed to build reports nothing: what it
// renders is not knowable.
type RenderedTypes struct {
	// ByNamespace lists the types that land in each namespace, sorted, keyed by namespace.
	ByNamespace map[string][]string `json:"byNamespace,omitempty"`

	// NamespaceUndeclared lists the types that render WITHOUT a namespace, sorted.
	//
	// NOT a list of cluster-scoped types: it cannot tell a genuinely cluster-scoped type from a
	// namespaced one relying on the applier's default, which needs API discovery. A type can
	// appear here AND under ByNamespace, which is an ordinary folder, not a contradiction.
	NamespaceUndeclared []string `json:"namespaceUndeclared,omitempty"`
}

// ResourceCounts splits the KRM a candidate covers into what it renders versus what it
// can actually edit. For a plain or self-contained kustomize candidate the two are
// equal but for generated objects; for an overlay they diverge — rendered counts the objects
// pulled from the out-of-subtree base, editable counts only those whose source is physically in
// the candidate's own subtree (zero for a pure overlay), making the gap legible at a glance.
type ResourceCounts struct {
	// Rendered is the number of objects the candidate renders: for a render root, what its
	// kustomize build produces, generated objects included (zero when the build fails); for a
	// plain folder, the managed KRM documents it holds.
	Rendered int `json:"rendered"`
	// Editable is the number of those objects whose source document is physically in the
	// candidate's own subtree — the source the operator would own and write in place.
	Editable int `json:"editable"`
	// NonKRM is the number of non-KRM YAML documents and foreign (non-YAML/symlink)
	// entries in the candidate's own subtree. Retained build directives (kustomization
	// files), operator artifacts (README.md), and accepted benign passengers (a license,
	// docs, .gitignore) are neither KRM nor NonKRM and are not counted.
	NonKRM int `json:"nonKrm"`
}

// RepoCandidate is one subtree the product could turn into a GitTarget, with its
// layout, current operator acceptance, and the facts a tool built on top needs to decide.
// This cut reports these; it proposes no GitTarget/WatchRule.
type RepoCandidate struct {
	// Path is the candidate directory, slash-separated and relative to the repo root.
	Path string `json:"path"`
	// Layout is the candidate's structural shape.
	Layout Layout `json:"layout"`
	// AcceptedByOperator reports whether the operator would adopt this subtree today.
	AcceptedByOperator bool `json:"acceptedByOperator"`
	// RefusalReasons explains a non-acceptance; empty when accepted.
	RefusalReasons []RefusalReason `json:"refusalReasons,omitempty"`
	// SuggestedIgnoredFiles are the spec.ignoredFiles lines that would clear refusals without taking a
	// file from anything the repository shows reading it; NotSuggested are the refused files that get
	// none, each with why. AcceptedWithSuggestions says the operator adopts the folder with them.
	SuggestedIgnoredFiles   []SuggestedLine `json:"suggestedIgnoredFiles,omitempty"`
	NotSuggested            []NotSuggested  `json:"notSuggested,omitempty"`
	AcceptedWithSuggestions bool            `json:"acceptedWithSuggestions,omitempty"`
	// RenderRoot reports whether the candidate is a kustomize render root (versus a
	// plain KRM folder).
	RenderRoot bool `json:"renderRoot"`
	// ReadScope lists the directories outside this candidate's own subtree whose files its
	// build reads: base kustomizations, components, patches, generator inputs and the folders of
	// individual resource files it renders from elsewhere. Empty for plain and self-contained
	// candidates.
	ReadScope []string `json:"readScope,omitempty"`
	// ReadBy is the reverse edge: the candidates whose build reads THIS directory. It is
	// usually empty, and structurally so — a directory another kustomization references is
	// never a render root, hence never a candidate — but not always: a plain folder holding
	// one file some distant kustomization lists in resources: is a candidate that another
	// folder depends on, and adopting it is the disruptive case a consumer must be able to
	// see. The rest of these edges end at directories no candidate list mentions; see
	// [RepoSummary.ReadEdges].
	ReadBy []string `json:"readBy,omitempty"`
	// InferredNamespace is the namespace the candidate resolves to: the kustomization's
	// namespace transformer for a render root, or the single explicit metadata.namespace
	// for a plain folder. Empty when none is set or the folder is ambiguous.
	InferredNamespace string `json:"inferredNamespace,omitempty"`
	// Resources counts the KRM this candidate covers (rendered vs editable) plus non-KRM.
	Resources ResourceCounts `json:"resources"`
	// RenderedTypes says which type lands in which namespace when this candidate renders.
	// It is what a tool must know before it provisions from the folder: the schemas that
	// have to be served where this is applied, and the exact (type, namespace) pairs a
	// watch rule can be written for. Empty for a render root kustomize could not build.
	RenderedTypes RenderedTypes `json:"renderedTypes"`
	// GeneratorInputs are the files a configMapGenerator of the candidate's build reads, each with
	// the kustomization and entry that read it. Their role is decided before the ignore patterns:
	// the operator reads them whatever spec.ignoredFiles says, and writes a live edit of the
	// generated ConfigMap back into them. A file a kustomization also lists under resources: is a
	// resource, and is not among them. Sorted by file.
	GeneratorInputs []GeneratorInputReport `json:"generatorInputs,omitempty"`
	// OverlapsWith lists other candidate paths this one nests with. Two overlapping
	// candidates can never both be proposed (one-owner-per-folder); the conflict is
	// reported, not resolved, in this cut.
	OverlapsWith []string `json:"overlapsWith,omitempty"`
	// AppliedBy are the Flux Kustomizations and Argo CD Applications of the repository that apply
	// the candidate, or may. None is an answer too: its applier may be defined elsewhere.
	AppliedBy AppliedBy `json:"appliedBy"`
	// Mirror says whether the candidate can be a full mirror, which keeping it in sync
	// (spec.prune.mode "Always") needs first, and why.
	Mirror MirrorAnswer `json:"mirror"`
	// Unknown is what the repository does not tell about the candidate: a build that fails, a
	// source the graph cannot read. Empty when the repository tells all it is asked.
	Unknown []string `json:"unknown,omitempty"`
}

// GeneratorInputReport is one file a configMapGenerator or secretGenerator entry reads.
type GeneratorInputReport struct {
	// File is the input, slash and relative to the repo root.
	File string `json:"file"`
	// Kustomization is the kustomization file that declares the entry.
	Kustomization string `json:"kustomization"`
	// Kind is what the entry generates: "ConfigMap" or "Secret".
	Kind string `json:"kind"`
	// Entry is the entry's name.
	Entry string `json:"entry"`
	// Field is "files" or "envs"; Key is the data key of a files: source.
	Field string `json:"field"`
	Key   string `json:"key,omitempty"`
}

// OverlapConflict records a nesting conflict between two candidates: ancestor strictly
// contains descendant in the folder tree.
type OverlapConflict struct {
	Ancestor   string `json:"ancestor"`
	Descendant string `json:"descendant"`
}

// ReadEdge is one folder-to-folder read: From's build renders documents that live in To,
// which is outside From's own subtree. From is always a candidate; To is a candidate only
// in the file-reference case described on [RepoCandidate.ReadBy], and is otherwise a
// directory the scan offers to nobody.
type ReadEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// RepoSummary is the repo-level roll-up a product uses to describe onboardability.
type RepoSummary struct {
	// CandidatesByLayout counts candidates per layout class.
	CandidatesByLayout map[Layout]int `json:"candidatesByLayout"`
	// Accepted and Refused count candidates by current operator acceptance.
	Accepted int `json:"accepted"`
	Refused  int `json:"refused"`
	// OverlapConflicts lists every nesting conflict between candidates.
	OverlapConflicts []OverlapConflict `json:"overlapConflicts,omitempty"`
	// ReadEdges is the repo's folder dependency graph, collected in one place so a consumer can
	// draw it without walking the candidates.
	//
	// Most edges end at a directory that is NOT a candidate, and nothing else identifies those
	// nodes: they are not all kustomize bases, since a referenced resource file or an
	// out-of-subtree patch makes its folder one too.
	ReadEdges []ReadEdge `json:"readEdges,omitempty"`
	// UnsupportedConstructs is the sorted, de-duplicated set of unsupported kustomize
	// features seen across refused-structural candidates, so a product can say "this repo
	// uses Helm inflation, which we don't manage".
	UnsupportedConstructs []string `json:"unsupportedConstructs,omitempty"`
	// ObsoleteFiles are the files of the repository the operator used to read and no longer does:
	// a leftover .gittargetignore, whose patterns belong in spec.ignoredFiles. Sorted.
	ObsoleteFiles []string `json:"obsoleteFiles,omitempty"`
}

// RepoReport is the whole-repo discovery report: the machine-readable contract the
// a tool built on top of the operator consumes.
type RepoReport struct {
	// Root is the scanned repository root as passed to ScanRepo. It is informational.
	Root string `json:"root,omitempty"`
	// Candidates are the enumerated subtrees, sorted by path.
	Candidates []RepoCandidate `json:"candidates"`
	// Summary is the repo-level roll-up.
	Summary RepoSummary `json:"summary"`
	// Charts are the Helm charts the repository holds, sorted by directory: each file's role,
	// which templates hold "{{" and so render other than as written, the keys values.yaml sets,
	// and whether a schema is present. The operator never writes a chart; this is what it read.
	Charts []ChartScan `json:"charts,omitempty"`
}

// ScanRepo is the whole-repo discovery pass (the library entry point; the CLI
// --mode scan-repo is a thin wrapper). It is read-only, writes nothing, needs no
// cluster, and never follows symlinks — the same posture as ScanDir, just over the
// whole tree rather than one subtree. It verifies root is a directory, then walks
// os.DirFS(root), asking graph, the dependency graph of the same checkout, what each build
// renders and reads and who applies each folder (internal/repograph draws it). checks are the
// GitTarget settings every candidate is checked with. They decide acceptance alone: the rest of the
// report is the folder as the repository holds it.
func ScanRepo(ctx context.Context, root string, graph RepoGraph, checks RepoChecks) (RepoReport, error) {
	info, err := os.Stat(root)
	if err != nil {
		return RepoReport{}, err
	}
	if !info.IsDir() {
		return RepoReport{}, fmt.Errorf("not a directory: %s", root)
	}
	rep := scanRepoFS(ctx, os.DirFS(root), graph, checks)
	rep.Root = root
	return rep, nil
}

// RepoChecks are the GitTarget settings a repository scan checks every candidate with, as if each
// were the folder of such a GitTarget.
type RepoChecks struct {
	// Ignored are spec.ignoredFiles lines, relative to the candidate as a GitTarget's are to its path.
	Ignored []string
	// NamespaceFree checks each candidate as the folder of a GitTarget with
	// spec.serializeNamespace: false. Such a folder has no source namespace yet, so a document that
	// names any namespace, or that a kustomization puts in one, refuses it.
	NamespaceFree bool
}

// scanRepoFS is ScanRepo over an fs.FS, so it is testable against an in-memory tree; graph must
// be the graph of the same tree.
func scanRepoFS(ctx context.Context, fsys fs.FS, graph RepoGraph, checks RepoChecks) RepoReport {
	scan := collectFiles(fsys)
	// The kustomizations are the build files the graph builds: a Flux Kustomization saved as
	// kustomization.yaml is a document of a plain folder, refused there by the gate as the writer
	// refuses it, never a render root of its own.
	kusts := parseKustomizations(buildFiles(scan.YAMLFiles))
	// Structure-only whole-repo store built with the live writer's allowlist (WriterAllowlist:
	// kustomization files + the operator's .sops.yaml bootstrap config), over the graph's builds,
	// so the document counts match what the operator would actually adopt. Acceptance is decided
	// per-candidate against its own subtree, not from this whole-repo store.
	store := buildStore(ctx, scan, nil, WriterAllowlist(), WithBuilds(graphBuilds("", graph)))
	kustContent := kustomizationContentByDir(scan)
	gate := candidateGate{
		fsys: fsys, scan: scan, graph: graph, ignored: checks.Ignored, namespaceFree: checks.NamespaceFree,
	}

	candidates := make([]RepoCandidate, 0)
	for _, rootDir := range graph.RenderRoots() {
		candidates = append(candidates, classifyRenderRoot(ctx, gate, rootDir, kusts, kustContent, store))
	}
	candidates = append(candidates, plainCandidates(ctx, gate, store, kusts)...)

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Path < candidates[j].Path })
	detectOverlaps(candidates)
	edges := buildReadGraph(candidates)

	summary := summarize(candidates, kusts)
	summary.ReadEdges = edges
	if len(store.Obsolete) > 0 {
		summary.ObsoleteFiles = append([]string(nil), store.Obsolete...)
		sort.Strings(summary.ObsoleteFiles)
	}

	return RepoReport{
		Candidates: candidates,
		Summary:    summary,
		Charts:     scan.Charts,
	}
}

// graphBuilds are the graph's builds for a scan anchored at base: the store renders what the
// writer renders.
func graphBuilds(base string, graph RepoGraph) Builds {
	return BuildsUnder(base, func(dir string) ([]RenderedEvidence, error) {
		b := graph.Build(dir)
		return b.Objects, b.Err
	})
}

// classifyRenderRoot classifies one kustomize render root into a candidate: refused
// (unsupported kustomization), an external-base kustomize-overlay, or a self-contained
// kustomize-single. An overlay is no longer refused merely for reaching an out-of-subtree
// base — render-root scoping shipped, so the operator adopts it — and instead runs the same
// adoption gate over its render scope.
func classifyRenderRoot(
	ctx context.Context,
	gate candidateGate,
	rootDir string,
	kusts map[string]*kustomizationDoc,
	kustContent map[string][]byte,
	store *ManifestStore,
) RepoCandidate {
	graph := gate.graph
	c := RepoCandidate{Path: rootDir, RenderRoot: true, InferredNamespace: renderRootNamespace(kusts, rootDir, store)}
	build := graph.Build(rootDir)
	// What the root actually renders to, from the graph's build. A root that failed to build has
	// none, which is honest: we cannot know what it renders.
	if build.Err == nil {
		c.RenderedTypes = inventoryOf(build.Objects)
	}
	// Every folder this root reads and does not own — reported for a refused root too, since
	// "what does it read" is the build's answer whether or not the operator would adopt it.
	c.ReadScope = readDirsOutside(rootDir, build.Reads)
	c.GeneratorInputs = graph.GeneratorInputs(rootDir)
	c.Resources = countBuild(store, rootDir, build)
	classifyRoot(ctx, gate, &c, kusts, kustContent, build)
	describeCandidate(&c, graph, store, build)
	return c
}

// classifyRoot decides a render root's layout and acceptance.
func classifyRoot(
	ctx context.Context,
	gate candidateGate,
	c *RepoCandidate,
	kusts map[string]*kustomizationDoc,
	kustContent map[string][]byte,
	build RepoBuild,
) {
	rootDir := c.Path
	if doc := kusts[rootDir]; doc == nil || doc.unsupported {
		c.Layout = LayoutRefusedStructural
		c.AcceptedByOperator = false
		reason := refusedStructuralReason(kusts[rootDir], kustContent[rootDir])
		if doc != nil {
			reason.Path = doc.path
		}
		c.RefusalReasons = []RefusalReason{reason}
		return
	}

	if readsBaseOutside(rootDir, build.Reads) {
		// External-base overlay: the operator now renders it through render-root scoping, so it
		// is adopted when the same gate the live writer runs accepts its render scope. The
		// editable count still shows how much the overlay owns — a pure passthrough overlay is
		// adoptable yet editable: 0, since every field is base-owned. A gate refusal (foreign
		// content in the overlay, an unbuildable base, an unsupported nested kustomization)
		// surfaces as its own reason rather than a blanket overlay refusal.
		c.Layout = LayoutKustomizeOverlay
		gate.decide(ctx, c, "", func(ctx context.Context, ignored []string) Acceptance {
			return gate.overlay(ctx, rootDir, build.Reads, ignored)
		})
		return
	}

	// Self-contained render root: run the same gate the operator runs, scoped to the
	// subtree. A within-subtree base is reachable, so acceptance is truthful here; a gate
	// refusal (duplicate, non-KRM, foreign, unsupported nested kustomization, …) is
	// surfaced as refusal reasons rather than a bare false.
	c.Layout = LayoutKustomizeSingle
	gate.decide(ctx, c, rootDir, func(ctx context.Context, ignored []string) Acceptance {
		return gate.selfContained(ctx, rootDir, ignored)
	})
}

// readsBaseOutside reports a build that reads a kustomization outside its own subtree: the
// escaping-subtree fact that makes a render root an overlay. A patch or a resource file read from
// elsewhere does not: the root stays kustomize-single, with the folder in its readScope.
func readsBaseOutside(rootDir string, reads []string) bool {
	for _, f := range reads {
		if isKustomizationFile(f) && !pathWithin(f, rootDir) {
			return true
		}
	}
	return false
}

// describeCandidate adds what the graph says of a candidate beyond its own scan: who applies it,
// what the repository does not tell, and whether it can be a full mirror. build is the candidate's
// own build, the zero value for a plain folder. Mirror fitness reads every build a writer of the
// folder makes, as check reads it, so the two answer one folder alike.
func describeCandidate(c *RepoCandidate, graph RepoGraph, store *ManifestStore, build RepoBuild) {
	c.AppliedBy = graph.AppliedBy(c.Path)
	if unknown := graph.Unknown(c.Path); len(unknown) > 0 {
		c.Unknown = unknown
	}
	evidence := MirrorEvidence{
		Accepted: c.AcceptedByOperator, Chart: holdsChart(store, c.Path), ReadsComplete: true,
		Appliers: c.AppliedBy.Appliers,
	}
	builds := graph.FolderBuilds(c.Path)
	evidence.Kustomize = len(builds) > 0
	var objects []RenderedEvidence
	var reads []string
	outside := map[string]struct{}{}
	for _, dir := range builds {
		b := build
		if dir != c.Path || !c.RenderRoot {
			b = graph.Build(dir)
		}
		objects = append(objects, b.Objects...)
		reads = append(reads, b.Reads...)
		for _, f := range b.Reads {
			if !pathWithin(f, c.Path) {
				outside[f] = struct{}{}
			}
		}
		if b.Err != nil && evidence.Failure == "" {
			evidence.Failure = fmt.Sprintf("the build of %s fails: %v", dir, b.Err)
		}
		evidence.ReadsComplete = evidence.ReadsComplete && b.ReadsComplete
	}
	evidence.Outside = sortedKeysOf(outside)
	evidence.Unrendered, evidence.Unlisted = unrenderedUnder(
		store,
		c.Path,
		objects,
		reads,
		KustomizationDirs(builds, reads),
	)
	c.Mirror = FullMirror(evidence)
}

// holdsChart reports a Helm chart at or under dir.
func holdsChart(store *ManifestStore, dir string) bool {
	for _, chart := range store.Charts {
		if pathWithin(chart.Dir, dir) {
			return true
		}
	}
	return false
}

// unrenderedUnder counts the managed documents under dir that the folder's builds read and render no
// object from, and those in a folder a build reads the kustomization of that the builds do not read.
// What a kustomization elsewhere in the repository lists says nothing of this folder's builds.
func unrenderedUnder(store *ManifestStore, dir string, objects []RenderedEvidence, reads []string,
	kustomizationDirs map[string]struct{},
) (int, int) {
	read := make(map[string]struct{}, len(reads))
	for _, f := range reads {
		read[f] = struct{}{}
	}
	rendered := map[string]struct{}{}
	for _, o := range objects {
		if o.OriginPath != "" {
			rendered[o.OriginPath] = struct{}{}
		}
	}
	unrendered, unlisted := 0, 0
	for filePath, fm := range store.FilesByPath {
		if !pathWithin(filePath, dir) || len(fm.Documents) == 0 {
			continue
		}
		if _, ok := rendered[filePath]; ok {
			continue
		}
		_, listed := read[filePath]
		switch {
		case listed:
			unrendered += len(fm.Documents)
		case UnderKustomization(filePath, kustomizationDirs):
			unlisted += len(fm.Documents)
		}
	}
	return unrendered, unlisted
}

// plainFolderInventory is the rendered-type map of a folder with no kustomization: the
// documents ARE the render, so the types and the namespaces come straight off them.
// Nothing transforms them on the way to the cluster, which is what makes a plain folder
// plain.
func plainFolderInventory(store *ManifestStore, dir string) RenderedTypes {
	byNamespace := map[string]map[string]struct{}{}
	undeclared := map[string]struct{}{}
	for filePath, fm := range store.FilesByPath {
		if !pathWithin(filePath, dir) {
			continue
		}
		for _, dm := range fm.Documents {
			id := dm.ManifestIdentity
			name := ParseGVK(id.APIVersion, id.Kind).String()
			if id.Namespace == "" {
				undeclared[name] = struct{}{}
				continue
			}
			if byNamespace[id.Namespace] == nil {
				byNamespace[id.Namespace] = map[string]struct{}{}
			}
			byNamespace[id.Namespace][name] = struct{}{}
		}
	}
	return RenderedTypes{
		ByNamespace:         sortedTypesByNamespace(byNamespace),
		NamespaceUndeclared: sortedKeysOfSet(undeclared),
	}
}

// plainCandidates enumerates plain KRM leaf folders: directories that directly hold a
// managed KRM document, carry no kustomization, and are not already owned by a
// kustomization's resources graph (so a base a kustomization renders is not also
// proposed as a bare folder).
func plainCandidates(
	ctx context.Context,
	gate candidateGate,
	store *ManifestStore,
	kusts map[string]*kustomizationDoc,
) []RepoCandidate {
	graph := gate.graph
	dirs := map[string]struct{}{}
	for filePath, fm := range store.FilesByPath {
		if len(fm.Documents) == 0 {
			continue
		}
		dir := slashDir(filePath)
		if _, isKust := kusts[dir]; isKust {
			continue // a kustomization directory is a render root, not a plain folder
		}
		if graph.ListedAsResource(filePath) {
			continue // a resource file some kustomization already renders
		}
		dirs[dir] = struct{}{}
	}

	out := make([]RepoCandidate, 0, len(dirs))
	for dir := range dirs {
		renderedTypes := plainFolderInventory(store, dir)
		cand := RepoCandidate{
			Path:              dir,
			Layout:            LayoutPlain,
			InferredNamespace: singleExplicitNamespace(store, dir),
			RenderedTypes:     renderedTypes,
			// A plain folder is applied directory-wise, so it renders its whole subtree; no
			// kustomization graph scopes it.
			Resources: countPlain(store, dir),
		}
		gate.decide(ctx, &cand, dir, func(ctx context.Context, ignored []string) Acceptance {
			return gate.selfContained(ctx, dir, ignored)
		})
		describeCandidate(&cand, graph, store, RepoBuild{})
		out = append(out, cand)
	}
	return out
}

// candidateGate decides whether the operator would adopt a candidate with the spec.ignoredFiles lines the
// scan was given.
type candidateGate struct {
	fsys fs.FS
	// scan is the whole repository's.
	scan  FolderScan
	graph RepoGraph
	// ignored are the lines, relative to each candidate.
	ignored []string
	// namespaceFree checks each candidate as a folder declared namespace-free: see RepoChecks.
	namespaceFree bool
}

// accept is the gate over a candidate's store.
func (g candidateGate) accept(store *ManifestStore) Acceptance {
	acc := Accept(store, AcceptancePolicy{Allowlist: WriterAllowlist()})
	if !g.namespaceFree {
		return acc
	}
	if issues := DocumentInOtherNamespaceRefusal(store, ""); len(issues) > 0 {
		acc.Accepted = false
		acc.Issues = append(acc.Issues, issues...)
		sortIssues(acc.Issues)
	}
	return acc
}

// decide fills a candidate's acceptance from accept, its gate under some ignore lines: the refusals under
// the scan's own lines, and, for a refused candidate, the lines that would clear them and whether they
// do. base is the directory the issues' paths are relative to, "" for the repository root.
func (g candidateGate) decide(
	ctx context.Context, c *RepoCandidate, base string, accept func(context.Context, []string) Acceptance,
) {
	acc := accept(ctx, g.ignored)
	c.AcceptedByOperator = acc.Accepted
	if acc.Accepted {
		return
	}
	c.RefusalReasons = issuesToReasons(acc.Issues, base)
	own := make([]AcceptanceIssue, 0, len(acc.Issues))
	for _, issue := range acc.Issues {
		if base != c.Path {
			rel, inside := relativeWithin(issue.Path, c.Path)
			if !inside {
				continue // a file of a base: no line of this folder reaches it
			}
			issue.Path = rel
		}
		own = append(own, issue)
	}
	suggestFor(ctx, g.fsys, c, g.graph, own, g.ignored, accept)
}

// builds are the graph's builds for a scan anchored at base, of the folder at dir with the matcher of its
// ignore lines: one that reads a file of the folder the lines leave out fails, as the writer fails it.
func (g candidateGate) builds(base, dir string, ignore *IgnoreMatcher) Builds {
	return BuildsUnder(base, func(build string) ([]RenderedEvidence, error) {
		b := g.graph.Build(build)
		if b.Err != nil {
			return b.Objects, b.Err
		}
		for _, f := range b.Reads {
			rel, inside := relativeWithin(f, dir)
			if !inside {
				continue
			}
			if by := LeftOut(rel, ignore); by != "" {
				return nil, ReadsLeftOut(f, by)
			}
		}
		return b.Objects, nil
	})
}

// overlay runs the adoption gate over an overlay's RENDER SCOPE: the subtree
// plus the exact files its build reads, matching the live writer's render-root scoping. Only read
// files enter the scope, never a whole base directory, so parked YAML a base does not reference
// can never refuse the overlay.
//
// The overlay's own folder is walked again with its lines: the repository's scan was made without them,
// and has no entry for a file a default pattern ignored and a line takes back.
//
// The scoped store keeps repo-relative paths, so `../../base` resolves exactly as kustomize
// resolves it, and it renders through the graph's builds as the writer does. This is folder
// adoption only; the write half is out of scope for a read-only report.
func (g candidateGate) overlay(ctx context.Context, rootDir string, reads, ignored []string) Acceptance {
	sub, err := fs.Sub(g.fsys, rootDir)
	if err != nil {
		return unreadableFolder(rootDir, err)
	}
	scoped := walkFolder(sub, ignored).under(rootDir)
	outside := map[string]struct{}{}
	for _, f := range reads {
		if !pathWithin(f, rootDir) {
			outside[f] = struct{}{}
		}
	}
	for _, f := range g.scan.YAMLFiles {
		if _, ok := outside[f.Path]; ok {
			scoped.YAMLFiles = append(scoped.YAMLFiles, f)
		}
	}
	for _, f := range g.scan.InputFiles {
		if _, ok := outside[f.Path]; ok {
			scoped.InputFiles = append(scoped.InputFiles, f)
		}
	}
	// Over the whole scope: a base outside the folder can read a generator input inside it.
	attachInputsFS(&scoped, g.fsys)
	// Only the overlay's OWN foreign content bears on its acceptance, just as at runtime.
	scoped.Foreign = slices.DeleteFunc(scoped.Foreign, func(f ForeignEntry) bool {
		return !pathWithin(f.Path, rootDir)
	})
	builds := g.builds("", rootDir, ignoreOf(ignored, rootDir, g.graph))
	return g.accept(buildStore(ctx, scoped, nil, WriterAllowlist(), WithBuilds(builds)))
}

// under is the walk of the folder at dir with its paths from the repository root. Its matcher stays
// behind: the lines are relative to the folder.
func (s FolderScan) under(dir string) FolderScan {
	out := FolderScan{RootChart: s.RootChart, IgnoreIssues: s.IgnoreIssues}
	for _, f := range s.YAMLFiles {
		f.Path = repoPath(dir, f.Path)
		out.YAMLFiles = append(out.YAMLFiles, f)
	}
	for _, p := range s.NonYAML {
		out.NonYAML = append(out.NonYAML, repoPath(dir, p))
	}
	for _, f := range s.Foreign {
		f.Path = repoPath(dir, f.Path)
		out.Foreign = append(out.Foreign, f)
	}
	for _, d := range s.Diagnostics {
		d.Path = repoPath(dir, d.Path)
		out.Diagnostics = append(out.Diagnostics, d)
	}
	return out
}

// unreadableFolder refuses a folder that cannot be opened.
func unreadableFolder(dir string, err error) Acceptance {
	return Acceptance{Issues: []AcceptanceIssue{{
		Kind: IssueForeignFile, Path: dir, Message: err.Error(),
		Solvable: true, Actor: ActorRepositoryAuthor,
	}}}
}

// selfContained runs the structure-only adoption gate over the candidate subtree —
// the exact gate the operator's live writer runs (WriterAllowlist, which retains the kustomize
// build directives and the operator's .sops.yaml bootstrap config, over the graph's builds). It
// returns the full acceptance so a refused candidate can carry the gate's issues as refusal
// reasons rather than collapsing them to a bare boolean.
func (g candidateGate) selfContained(ctx context.Context, dir string, ignored []string) Acceptance {
	sub, err := fs.Sub(g.fsys, dir)
	if err != nil {
		return unreadableFolder(dir, err)
	}
	scan := collectFilesIgnoring(sub, ignored)
	store := buildStore(ctx, scan, nil, WriterAllowlist(), WithBuilds(g.builds(dir, dir, scan.Ignore)))
	return g.accept(store)
}

// issuesToReasons projects acceptance-gate issues into refusal reasons, so a refused candidate
// reports WHY rather than just acceptedByOperator: false. It is the single choke point for that
// mapping, so a check that classifies itself reaches a consumer without a second table. The issue
// Kind is the machine code; the path-qualified message is the detail. base is the directory the
// issues' paths are relative to, "" for the repo root.
func issuesToReasons(issues []AcceptanceIssue, base string) []RefusalReason {
	out := make([]RefusalReason, 0, len(issues))
	for _, iss := range issues {
		detail := iss.Message
		if iss.Path != "" {
			detail = iss.Path + ": " + iss.Message
		}
		out = append(out, RefusalReason{
			Code:     string(iss.Kind),
			Detail:   detail,
			Path:     reasonPath(base, iss.Path),
			Fix:      issueHint(iss),
			Solvable: iss.Solvable,
			Actor:    iss.Actor,
		})
	}
	return out
}

// reasonPath is the file a refusal is about as a path from the repo root. A refusal of an ignore line is
// about the GitTarget's field, not a file.
func reasonPath(base, p string) string {
	if p == IgnoredFilesField {
		return p
	}
	return repoPath(base, p)
}

// repoPath is a path relative to base as a path from the repo root, "" for none.
func repoPath(base, p string) string {
	if p == "" {
		return ""
	}
	if base == "" || base == "." {
		return path.Clean(p)
	}
	return path.Join(base, p)
}

// readDirsOutside returns the sorted, MINIMAL set of directories of the files a render root's build
// reads that lie outside its own subtree — every folder whose content the root reads yet does not
// own. A base directory, a `resources: ../shared/x.yaml`, a component and a
// `patches: [{path: ../../shared/p.yaml}]` are the same fact, and only one of them is a kustomize
// base.
//
// Minimal: a directory nested under another in the set is dropped. This is the ONLY relation the
// read graph is built from, so its three projections cannot disagree.
func readDirsOutside(rootDir string, reads []string) []string {
	dirs := map[string]struct{}{}
	for _, file := range reads {
		if dir := slashDir(file); !pathWithin(dir, rootDir) {
			dirs[dir] = struct{}{}
		}
	}
	if len(dirs) == 0 {
		return nil // a self-contained root reads nothing outside itself; say so with an absent key
	}
	out := minimalDirs(sortedKeysOf(dirs))
	sort.Strings(out)
	return out
}

// buildReadGraph turns the per-candidate read scopes into the repo-level edge list and
// fills in the reverse direction on each candidate. The edges are the transpose source:
// ReadBy is derived here rather than recomputed from the kustomization graph, so a folder
// listed as read by X always has X listing it under readScope.
func buildReadGraph(candidates []RepoCandidate) []ReadEdge {
	edges := make([]ReadEdge, 0)
	readers := map[string][]string{}
	for _, c := range candidates {
		for _, dir := range c.ReadScope {
			edges = append(edges, ReadEdge{From: c.Path, To: dir})
			readers[dir] = append(readers[dir], c.Path)
		}
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	for i := range candidates {
		if from := readers[candidates[i].Path]; len(from) > 0 {
			sort.Strings(from)
			candidates[i].ReadBy = from
		}
	}
	return edges
}

// nonCandidateTargets returns the sorted directories the read edges point at that are not
// themselves candidates — the other half of the graph's nodes, offered to nobody while
// several candidates render from them. It is a set difference over the report's own two
// lists, computed here for the text view; the JSON contract publishes the edges and the
// candidates and lets a consumer do the same subtraction, rather than shipping an index
// that could fall out of step with either.
func nonCandidateTargets(candidates []RepoCandidate, edges []ReadEdge) []string {
	isCandidate := map[string]struct{}{}
	for _, c := range candidates {
		isCandidate[c.Path] = struct{}{}
	}
	bases := map[string]struct{}{}
	for _, e := range edges {
		if _, ok := isCandidate[e.To]; !ok {
			bases[e.To] = struct{}{}
		}
	}
	if len(bases) == 0 {
		return nil
	}
	return sortedKeysOf(bases)
}

// minimalDirs drops any directory nested under another directory in the set, leaving only
// the top-level roots. Used so readScope reports (and counts) a base and its own nested
// base once, through the parent, rather than twice.
func minimalDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		nested := false
		for _, other := range dirs {
			if other != d && pathWithin(d, other) {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, d)
		}
	}
	return out
}

// refusedStructuralReason builds the render-root refusal, classified by the constructs
// that caused it rather than by the code.
//
// The code MEANS "the writer cannot map this root back to editable source", so "no" is the answer
// when the constructs are unknown. But the gate judges the same folder construct by construct when
// refusing a NESTED kustomization, and the two surfaces must not give a consumer two answers about
// one directory: a root refused only because its kustomization does not parse is one commit from
// adoptable. Classifying both from the same feature set keeps them agreeing.
func refusedStructuralReason(doc *kustomizationDoc, content []byte) RefusalReason {
	var features []string
	if doc != nil {
		features = doc.features
	}
	// One classification, used twice: it sets Solvable and it picks the prose stem. The
	// detail cannot contradict the field when neither is computed independently of the other.
	class := classifyKustomizeFeatures(features)
	if doc == nil {
		class = Classification{}
	}
	return RefusalReason{
		Code:     ReasonRefusedStructural,
		Detail:   unsupportedKustomizeDetail(class, features, kustomizationDecodeError(content)),
		Solvable: class.Solvable,
		Actor:    class.Actor,
	}
}

// renderRootNamespace resolves the namespace a render root renders under: the
// kustomization's own namespace transformer, falling back to a single explicit
// namespace on its resources when the kustomization sets none.
func renderRootNamespace(kusts map[string]*kustomizationDoc, rootDir string, store *ManifestStore) string {
	if doc := kusts[rootDir]; doc != nil && doc.namespace != "" {
		return doc.namespace
	}
	return singleExplicitNamespace(store, rootDir)
}

// singleExplicitNamespace returns the one explicit metadata.namespace shared by every
// managed document under dir, or "" when there is none or they disagree.
func singleExplicitNamespace(store *ManifestStore, dir string) string {
	seen := map[string]struct{}{}
	for filePath, fm := range store.FilesByPath {
		if !pathWithin(filePath, dir) {
			continue
		}
		for _, dm := range fm.Documents {
			if ns := dm.ManifestIdentity.Namespace; ns != "" {
				seen[ns] = struct{}{}
			}
		}
	}
	if len(seen) != 1 {
		return ""
	}
	for ns := range seen {
		return ns
	}
	return ""
}

// countBuild counts what a render root's build renders and how much of it the candidate can edit:
// the objects whose source document is in its own subtree. A pure overlay renders its base but
// edits nothing locally (editable = 0); a build that fails renders nothing known. nonKRM counts
// non-KRM YAML documents and foreign entries under dir.
func countBuild(store *ManifestStore, dir string, build RepoBuild) ResourceCounts {
	counts := ResourceCounts{NonKRM: nonKRMUnder(store, dir)}
	if build.Err != nil {
		return counts
	}
	counts.Rendered = len(build.Objects)
	for _, o := range build.Objects {
		if o.OriginPath != "" && pathWithin(o.OriginPath, dir) {
			counts.Editable++
		}
	}
	return counts
}

// countPlain counts a plain folder: it is applied directory-wise, so every managed document in its
// own subtree is rendered as written, and editable.
func countPlain(store *ManifestStore, dir string) ResourceCounts {
	n := 0
	for filePath, fm := range store.FilesByPath {
		if pathWithin(filePath, dir) {
			n += len(fm.Documents)
		}
	}
	return ResourceCounts{Rendered: n, Editable: n, NonKRM: nonKRMUnder(store, dir)}
}

// nonKRMUnder counts non-KRM YAML documents and foreign entries under dir. Retained
// build directives, operator artifacts, accepted benign passengers, and values files a
// release names as read-only context are excluded (they are neither KRM nor noise).
func nonKRMUnder(store *ManifestStore, dir string) int {
	n := 0
	for _, d := range store.Diagnostics {
		if d.Reason == manifestedit.ReasonNotKRM && pathWithin(d.Path, dir) &&
			!store.isReferencedValuesFile(d.Path) {
			n++
		}
	}
	for _, f := range store.Foreign {
		if pathWithin(f.Path, dir) {
			n++
		}
	}
	return n
}

// detectOverlaps fills OverlapsWith on each candidate and returns nothing; the summary
// collects the conflicts separately. Two candidates overlap when one strictly contains
// the other — the one-owner-per-folder invariant mirrored from gittarget_path_overlap.
func detectOverlaps(candidates []RepoCandidate) {
	for i := range candidates {
		for j := i + 1; j < len(candidates); j++ {
			a, b := candidates[i].Path, candidates[j].Path
			if pathWithin(a, b) || pathWithin(b, a) {
				candidates[i].OverlapsWith = append(candidates[i].OverlapsWith, b)
				candidates[j].OverlapsWith = append(candidates[j].OverlapsWith, a)
			}
		}
	}
}

// summarize rolls the candidates up into the repo-level summary. Unsupported constructs
// are recomputed from each refused-structural candidate's kustomization bytes, so the
// summary shares one source of truth with the per-candidate detail.
func summarize(candidates []RepoCandidate, kusts map[string]*kustomizationDoc) RepoSummary {
	s := RepoSummary{CandidatesByLayout: make(map[Layout]int)}
	constructs := map[string]struct{}{}
	for _, c := range candidates {
		s.CandidatesByLayout[c.Layout]++
		if c.AcceptedByOperator {
			s.Accepted++
		} else {
			s.Refused++
		}
		if doc := kusts[c.Path]; c.Layout == LayoutRefusedStructural && doc != nil {
			for _, f := range doc.features {
				constructs[f] = struct{}{}
			}
		}
		for _, other := range c.OverlapsWith {
			if pathWithin(other, c.Path) { // c is the ancestor of other
				s.OverlapConflicts = append(s.OverlapConflicts, OverlapConflict{Ancestor: c.Path, Descendant: other})
			}
		}
	}
	if len(constructs) > 0 {
		s.UnsupportedConstructs = sortedKeysOf(constructs)
	}
	sort.Slice(s.OverlapConflicts, func(i, j int) bool {
		if s.OverlapConflicts[i].Ancestor != s.OverlapConflicts[j].Ancestor {
			return s.OverlapConflicts[i].Ancestor < s.OverlapConflicts[j].Ancestor
		}
		return s.OverlapConflicts[i].Descendant < s.OverlapConflicts[j].Descendant
	})
	return s
}

// kustomizationContentByDir maps each kustomization directory to its raw bytes, so the
// refused-structural detail can name the specific unsupported features.
func kustomizationContentByDir(scan FolderScan) map[string][]byte {
	out := map[string][]byte{}
	for _, f := range buildFiles(scan.YAMLFiles) {
		if isKustomizationFile(f.Path) {
			out[slashDir(f.Path)] = f.Content
		}
	}
	return out
}

// buildFiles are files without the kustomization.yaml files that hold a Flux Kustomization: the
// files a kustomization is parsed from, as the graph parses them.
func buildFiles(files []manifestedit.FileContent) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(files))
	for _, f := range files {
		if isKustomizationFile(f.Path) && IsFluxKustomizationResource(f.Content) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// pathWithin reports whether the slash path p is within dir: equal to it, or nested
// under it on a segment boundary ("a/b" is within "a" but "ab" is not).
func pathWithin(p, dir string) bool {
	p = path.Clean(p)
	dir = path.Clean(dir)
	if dir == "." {
		return true // the repo root contains every path
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// sortedKeysOf returns the sorted keys of a string-keyed map, so a walk over it emits
// in deterministic order.
func sortedKeysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readersOf returns the candidates that read dir, read off the edge list so the text view
// and the JSON contract answer from the same place.
func readersOf(edges []ReadEdge, dir string) []string {
	out := make([]string, 0, 1)
	for _, e := range edges {
		if e.To == dir {
			out = append(out, e.From)
		}
	}
	return out
}

// RenderRepoText writes a compact human summary of the repo report: one line per
// candidate, then the roll-up. It is a convenience view; JSON is the contract.
func RenderRepoText(w io.Writer, rep RepoReport) {
	fmt.Fprintf(w, "repo: %s\n", rep.Root)
	fmt.Fprintf(w, "candidates: %d\n", len(rep.Candidates))
	for _, c := range rep.Candidates {
		renderCandidateText(w, c)
	}
	// The other half of the graph never appears above: candidates render from these folders
	// and none of them is offered, so a reader who sees only the candidate list cannot tell
	// that adopting one of those readers buys a folder whose documents live elsewhere.
	if targets := nonCandidateTargets(rep.Candidates, rep.Summary.ReadEdges); len(targets) > 0 {
		fmt.Fprintf(w, "not a candidate: %d\n", len(targets))
		for _, dir := range targets {
			fmt.Fprintf(w, "  %-40s read by: %s\n", dir, strings.Join(readersOf(rep.Summary.ReadEdges, dir), ", "))
		}
	}
	renderChartsText(w, rep.Charts)
	if len(rep.Summary.ObsoleteFiles) > 0 {
		fmt.Fprintf(w, "no longer read: %d\n", len(rep.Summary.ObsoleteFiles))
		for _, f := range rep.Summary.ObsoleteFiles {
			fmt.Fprintf(w, "  %s: %s\n", f, ObsoleteFileWarning)
		}
	}
	fmt.Fprintf(w, "summary: accepted=%d refused=%d", rep.Summary.Accepted, rep.Summary.Refused)
	if len(rep.Summary.OverlapConflicts) > 0 {
		fmt.Fprintf(w, " overlap-conflicts=%d", len(rep.Summary.OverlapConflicts))
	}
	if len(rep.Summary.UnsupportedConstructs) > 0 {
		fmt.Fprintf(w, " unsupported=[%s]", strings.Join(rep.Summary.UnsupportedConstructs, ", "))
	}
	fmt.Fprintln(w)
}

// renderSuggestionsText writes the ignore lines that would clear a candidate's refusals.
func renderSuggestionsText(w io.Writer, c RepoCandidate) {
	for _, l := range c.SuggestedIgnoredFiles {
		fmt.Fprintf(w, "      suggested %s line: %s (%s)\n", IgnoredFilesField, l.Line, l.Reason)
	}
	for _, n := range c.NotSuggested {
		fmt.Fprintf(w, "      no line suggested for %s: %s\n", n.Path, n.Reason)
	}
	if len(c.SuggestedIgnoredFiles) > 0 {
		outcome := "the folder is still refused with them"
		if c.AcceptedWithSuggestions {
			outcome = "the folder is accepted with them"
		}
		fmt.Fprintf(w, "      suggested lines: %s\n", outcome)
	}
}

// renderCandidateText writes one candidate of the text report: its line, then what it reads, what
// reads it, its generator inputs, who applies it, whether it can be a mirror, every refusal by file,
// what the repository does not tell, and what it overlaps.
func renderCandidateText(w io.Writer, c RepoCandidate) {
	status := "accepted"
	if !c.AcceptedByOperator {
		status = "refused"
	}
	ns := c.InferredNamespace
	if ns == "" {
		ns = "-"
	}
	fmt.Fprintf(w, "  %-40s %-18s %-10s ns=%-16s rendered=%d editable=%d\n",
		c.Path, c.Layout, status, ns, c.Resources.Rendered, c.Resources.Editable)
	if len(c.ReadScope) > 0 {
		fmt.Fprintf(w, "      reads: %s\n", strings.Join(c.ReadScope, ", "))
	}
	if len(c.ReadBy) > 0 {
		fmt.Fprintf(w, "      read by: %s\n", strings.Join(c.ReadBy, ", "))
	}
	for _, in := range c.GeneratorInputs {
		source := in.Field
		if in.Key != "" {
			source += ": " + in.Key
		}
		fmt.Fprintf(w, "      input: %s, read by %s %s %s (%s)\n", in.File, in.Kustomization,
			generatorField(in.Kind), in.Entry, source)
	}
	renderAppliedByText(w, c.AppliedBy)
	fmt.Fprintf(w, "      mirror: %s", c.Mirror.Answer)
	if c.Mirror.Detail != "" {
		fmt.Fprintf(w, " (%s)", c.Mirror.Detail)
	}
	fmt.Fprintln(w)
	for _, r := range c.RefusalReasons {
		line := r.Detail
		if r.Fix != "" {
			line += "; " + r.Fix
		}
		fmt.Fprintf(w, "      refused [%s]: %s\n", r.Code, line)
	}
	renderSuggestionsText(w, c)
	for _, u := range c.Unknown {
		fmt.Fprintf(w, "      unknown: %s\n", u)
	}
	if len(c.OverlapsWith) > 0 {
		fmt.Fprintf(w, "      overlaps: %s\n", strings.Join(c.OverlapsWith, ", "))
	}
}

// generatorField is the kustomization field of a generator entry of the given kind.
func generatorField(kind string) string {
	if kind == "Secret" {
		return "secretGenerator"
	}
	return "configMapGenerator"
}

// renderAppliedByText says who applies a candidate. A candidate no object of the repository applies
// is marked, not dropped: its applier may be defined elsewhere.
func renderAppliedByText(w io.Writer, a AppliedBy) {
	if len(a.Appliers) == 0 {
		fmt.Fprintln(w, "      applied by: nothing in the repository; its applier may be defined elsewhere")
		return
	}
	for _, applier := range a.Appliers {
		line := applier.Name
		if len(applier.Transforms) > 0 {
			line += ", which sets " + strings.Join(applier.Transforms, ", ")
		}
		if applier.Applies == ApplierMayApply {
			fmt.Fprintf(w, "      may be applied by: %s: %s\n", line, applier.Reason)
			continue
		}
		fmt.Fprintf(w, "      applied by: %s\n", line)
	}
}

// renderChartsText lists the charts, with how many templates render as written.
func renderChartsText(w io.Writer, charts []ChartScan) {
	if len(charts) == 0 {
		return
	}
	fmt.Fprintf(w, "charts: %d\n", len(charts))
	for _, c := range charts {
		static, templated := 0, 0
		for _, f := range c.Files {
			switch {
			case f.Role == ChartRoleTemplate && f.Templated:
				templated++
			case f.Role == ChartRoleTemplate, f.Role == ChartRoleCRD:
				static++
			}
		}
		fmt.Fprintf(w, "  %-40s %s %s files=%d static=%d templated=%d schema=%t\n",
			c.Dir, c.Name, c.Version, len(c.Files), static, templated, c.HasSchema)
		for _, problem := range c.Problems {
			fmt.Fprintf(w, "      problem: %s\n", problem)
		}
	}
}
