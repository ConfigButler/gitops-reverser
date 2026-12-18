// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"io"

	internalanalyzer "github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/repograph"
)

// Layout is the structural shape of a candidate folder.
type Layout string

const (
	// LayoutPlain is a directory of raw KRM documents with explicit namespaces and no
	// kustomization. Accepted.
	LayoutPlain Layout = "plain"
	// LayoutKustomizeSingle is a self-contained render root: one kustomization whose
	// resources graph stays within its own subtree. Accepted.
	LayoutKustomizeSingle Layout = "kustomize-single"
	// LayoutKustomizeOverlay is a render root reaching a base outside its own subtree
	// (the classic base/ + overlays/{env} shape). Accepted: render-root scoping shipped,
	// so the base is read as read-only context and writes stay in the overlay. The
	// candidate's editable count shows how much of what it renders it can own. An overlay
	// refused for a real fault carries that fault's own code, never a forward-looking one.
	LayoutKustomizeOverlay Layout = "kustomize-overlay"
	// LayoutRefusedStructural is a render root whose kustomization uses a construct the
	// writer cannot map back to editable source. This is the support boundary; each
	// refusal it carries says whether anyone can solve it.
	LayoutRefusedStructural Layout = "refused-structural"
)

// Refusal reason codes that are NOT [IssueKind] values. This block is not the
// enumeration of what [RefusalReason.Code] can hold — it is the two codes that come from
// somewhere other than the acceptance gate. Every other code a candidate carries is an
// [IssueKind], because that is where it came from: the gate raised an issue, and
// RefusalReason is that issue projected one level up.
const (
	// ReasonOverlayFanOutUnsupported was the forward-looking refusal for an external-base
	// overlay. Render-root scoping shipped, so the scanner now ADOPTS such an overlay and no
	// longer emits this code; it is retained only so a consumer pinning the string still
	// compiles. A kustomize-overlay candidate is accepted (its editable count shows how much
	// it owns); an overlay refused for a real fault carries that fault's own code.
	//
	// Deprecated: no longer emitted; kept for source compatibility.
	ReasonOverlayFanOutUnsupported IssueKind = "overlay-fan-out-unsupported"
	// ReasonRefusedStructural is the support boundary at a render root: a kustomization
	// using a construct the writer cannot map back to editable source.
	//
	// READ [RefusalReason.Solvable], NOT THIS CODE, to decide whether the refusal can be
	// cleared. This code answers both ways and is right to: a root refused for a
	// configMapGenerator is nobody's to solve, while one refused because its
	// kustomization.yaml does not parse is one commit from adoptable, and both arrive here.
	// A consumer that reads the code as permanent tells the second author "this can never
	// be synced" when the truth is "not yet", which is the worse of the two lies.
	ReasonRefusedStructural IssueKind = "refused-structural"
)

// RefusalReason is one machine-readable reason a candidate is not accepted.
type RefusalReason struct {
	// Code is an [IssueKind] value, or [ReasonRefusedStructural]. The type makes that
	// relationship compile-checked rather than merely stated: a candidate's refusal is
	// the acceptance gate's own issue, projected up.
	Code IssueKind `json:"code"`
	// Detail is human-readable and not a stable string.
	Detail string `json:"detail"`
	// Solvable says whether anyone can make this candidate acceptable with this release.
	// A report produced before this field shipped carries no `solvable` key at all; read
	// that as "nobody said", not as false.
	Solvable bool `json:"solvable"`
	// Actor names who can solve it. Empty unless Solvable.
	Actor Actor `json:"actor,omitempty"`
	// Path is the file or folder the refusal is about, slash and relative to the repository
	// root. Empty when it is about the candidate as a whole.
	Path string `json:"path,omitempty"`
	// Fix says what clears the refusal, when Detail does not say so itself. Human-readable and
	// not a stable string.
	Fix string `json:"fix,omitempty"`
}

// ResourceCounts splits the KRM a candidate covers into what it renders versus what it
// could actually edit. The two are equal for a plain or self-contained candidate, but for
// the objects its generators make, and diverge for an overlay, which renders objects it
// cannot own.
//
// For a render root, Rendered counts the objects its kustomize build produces, generated
// ones included, and Editable those whose source document is in the candidate's own
// subtree; both are 0 when the build fails, which [Candidate.Unknown] then says. For a
// plain folder both count the managed documents it holds.
type ResourceCounts struct {
	Rendered int `json:"rendered"`
	Editable int `json:"editable"`
	NonKRM   int `json:"nonKrm"`
}

// RenderedTypes says which type a folder renders into which namespace. It is expressed as
// a map rather than two lists because the PAIRING is the answer: a set of types beside a
// set of namespaces reads as every combination of the two, and a folder rendering a
// Deployment into frontend and a Service into backend would then describe two pairs that
// exist in no repository — enough to authorize a watch that matches nothing.
//
// Every type is a canonical GVK string: "group/version/kind", or "version/kind" for the
// core group. Split on "/" and count the segments; a group never contains one.
//
//	apps/v1/Deployment
//	v1/ConfigMap
//	rbac.authorization.k8s.io/v1/ClusterRole
type RenderedTypes struct {
	// ByNamespace lists the types that land in each namespace, sorted, keyed by namespace.
	// These are the exact (type, namespace) pairs, and the only ones.
	ByNamespace map[string][]string `json:"byNamespace,omitempty"`

	// NamespaceUndeclared lists the types that render WITHOUT a namespace, sorted.
	//
	// It is NOT a list of cluster-scoped types, and must not be read as one. It holds two
	// facts this scan cannot tell apart: a genuinely cluster-scoped type, and a namespaced
	// type relying on whatever namespace the applier defaults to. Separating them needs API
	// discovery, and a structure-only scan has none — so the honest reading is "we do not
	// know where these land". A scan that does have discovery can split them, in a field
	// added then rather than a name reserved now.
	//
	// A type can appear here AND under ByNamespace. Two ConfigMaps, one carrying a
	// namespace and one not, is an ordinary folder rather than a contradiction.
	NamespaceUndeclared []string `json:"namespaceUndeclared,omitempty"`
}

// Candidate is one folder that could become a GitTarget.
type Candidate struct {
	// Path is slash-separated and relative to the repository root.
	Path   string `json:"path"`
	Layout Layout `json:"layout"`
	// AcceptedByOperator reports whether the operator would adopt this folder today.
	AcceptedByOperator bool            `json:"acceptedByOperator"`
	RefusalReasons     []RefusalReason `json:"refusalReasons,omitempty"`
	// SuggestedIgnoredFiles are the spec.ignoredFiles lines that would clear refusals of this
	// folder: one for each refused file that is no manifest and that nothing in the repository is
	// shown to read, or one for a whole folder of them. They are the lines `manifest-analyzer
	// new-target` writes into the GitTarget it generates. They come after the lines the scan was
	// given ([WithIgnoredFiles]). A person decides: a reader outside the repository is not seen.
	SuggestedIgnoredFiles []SuggestedLine `json:"suggestedIgnoredFiles,omitempty"`
	// NotSuggested are the refused files a line could clear and that get none, each with why.
	NotSuggested []NotSuggested `json:"notSuggested,omitempty"`
	// AcceptedWithSuggestions reports whether the operator would adopt this folder with
	// SuggestedIgnoredFiles in its GitTarget. False when nothing is suggested.
	AcceptedWithSuggestions bool `json:"acceptedWithSuggestions,omitempty"`
	// RenderRoot reports whether the candidate is a kustomize render root.
	RenderRoot bool `json:"renderRoot"`
	// ReadScope lists the directories outside this candidate's subtree whose files its
	// build reads, as kustomize records the build: base kustomizations, components, patches,
	// generator inputs, and the directories holding individual resource files it renders
	// from elsewhere. Empty for plain and self-contained candidates.
	//
	// It is the field that explains the most confusing accept the scan produces: a folder
	// reported acceptedByOperator with resources.editable 0 is an overlay whose documents
	// live in a base it does not own. Read with [Candidate.ReadBy] and
	// [RepoSummary.ReadEdges], it is one direction of the repository's folder graph.
	ReadScope []string `json:"readScope,omitempty"`
	// ReadBy names the candidates whose build renders THIS directory's content — the edge
	// that decides whether adopting a folder is merely wrong or actively disruptive.
	//
	// It is usually empty, and structurally so: a directory another kustomization
	// references is never a render root, so it is never offered as a candidate at all, and
	// those edges end at a directory no candidate list mentions instead. The exception is a
	// plain folder holding a file some distant kustomization lists under resources: — a
	// candidate that another folder genuinely depends on.
	ReadBy []string `json:"readBy,omitempty"`
	// InferredNamespace is the namespace the candidate resolves to, when unambiguous.
	InferredNamespace string         `json:"inferredNamespace,omitempty"`
	Resources         ResourceCounts `json:"resources"`
	// RenderedTypes says which type this folder renders into which namespace. For a render
	// root it is read off a real kustomize build, so it covers what the folder pulls from a
	// base outside its own subtree and has the namespace transformer already applied; for a
	// plain folder the documents are the render.
	//
	// It answers the two questions that gate provisioning from a folder scan, and both gate
	// a step that is not cheap to undo. The schemas have to be served wherever this is
	// applied — a type the destination does not serve does not degrade, the apply fails
	// with "no matches for kind" and waits for the next resync. And naming a GitTarget's
	// allowed source namespaces, or one watch rule per (type, namespace), needs the exact
	// pairs: [Candidate.InferredNamespace] is one name, and a folder can render into
	// several.
	//
	// Everything is empty for a render root kustomize could not build. What it renders is
	// not knowable, and saying nothing is the honest answer.
	RenderedTypes RenderedTypes `json:"renderedTypes"`
	// GeneratorInputs are the files a configMapGenerator of the candidate's build reads, each
	// with the kustomization and entry that read it, sorted by file. The operator reads them
	// whatever spec.ignoredFiles says, so a Markdown file or one under an ignored folder needs no
	// entry, and it writes a live edit of the generated ConfigMap back into them. A file a
	// kustomization also lists under resources: is a resource, and is not among them.
	GeneratorInputs []GeneratorInput `json:"generatorInputs,omitempty"`
	// OverlapsWith lists candidate paths this one nests with. Two overlapping candidates
	// can never both become GitTargets — a folder has exactly one owner.
	OverlapsWith []string `json:"overlapsWith,omitempty"`
	// AppliedBy are the Flux Kustomizations and Argo CD Applications the repository declares
	// that apply this folder, or may. An empty list is an answer, not a gap: the folder's
	// applier may be defined elsewhere, such as an object created by hand.
	AppliedBy AppliedBy `json:"appliedBy"`
	// Mirror says whether the folder can be a full mirror of what its rules watch, which
	// keeping it in sync (spec.prune.mode "Always") needs first.
	Mirror Mirror `json:"mirror"`
	// Unknown is what the repository does not tell about this folder, in words a person acts
	// on: a build that fails, an applier whose source the scan cannot tie to this repository,
	// output the graph does not model. Empty when the repository answers all it is asked.
	Unknown []string `json:"unknown,omitempty"`
}

// SuggestedLine is one suggested spec.ignoredFiles line.
type SuggestedLine struct {
	// Line is the line as the GitTarget lists it, relative to the candidate: "/notes.txt".
	Line string `json:"line"`
	// Reason says why, human-readable and not a stable string.
	Reason string `json:"reason"`
	// Folder says the line names a folder: it also matches files added there later.
	Folder bool `json:"folder,omitempty"`
}

// NotSuggested is a refused file that gets no suggested line.
type NotSuggested struct {
	// Path is the file, relative to the candidate.
	Path string `json:"path"`
	// Reason says why, human-readable and not a stable string.
	Reason string `json:"reason"`
}

// ApplierVerdict says whether an object applies a folder.
type ApplierVerdict string

const (
	// ApplierApplies is an object shown to apply a file of the folder.
	ApplierApplies ApplierVerdict = "applies"
	// ApplierMayApply is one whose path holds the folder or lies in it, and whose source the
	// scan cannot tie to this repository: it applies the folder if its source is this
	// repository. Pass the URLs that address the repository ([WithSelfURLs]) to decide.
	ApplierMayApply ApplierVerdict = "may apply"
)

// Applier is one Flux or Argo CD object that applies a folder, or may.
type Applier struct {
	// Name is the object as its cluster names it, "<Kind> <namespace>/<name>", with the
	// file that declares it. Human-readable.
	Name string `json:"name"`
	// Kind is its kind: "Kustomization", "Application", ...
	Kind string `json:"kind"`
	// Paths are the folders it applies, as it names them.
	Paths   []string       `json:"paths,omitempty"`
	Applies ApplierVerdict `json:"applies"`
	// Transforms are the fields it sets that change what it applies on the way to the
	// cluster: a Flux targetNamespace or postBuild, an Argo CD source's kustomize options.
	Transforms []string `json:"transforms,omitempty"`
	// ChangesCoverage says a transform can change an object's namespace, name or labels,
	// so which rule watches the object in the cluster is unknown.
	ChangesCoverage bool `json:"changesCoverage,omitempty"`
	// Reason says why it only may apply the folder.
	Reason string `json:"reason,omitempty"`
}

// AppliedBy is who applies a folder, as far as the repository says.
type AppliedBy struct {
	Appliers []Applier `json:"appliers"`
	// Complete says no object of the repository may apply the folder beyond those listed as
	// applying it.
	Complete bool `json:"complete"`
}

// MirrorVerdict is whether a folder can be a full mirror.
type MirrorVerdict string

const (
	// MirrorYes is a plain folder, or a kustomize folder whose build renders every manifest
	// it holds, reads nothing outside it, and that no applier transforms.
	MirrorYes MirrorVerdict = "yes"
	// MirrorNo is a folder that cannot be one, for the reason in [Mirror.Detail].
	MirrorNo MirrorVerdict = "no"
	// MirrorUnknown is a folder the repository does not say enough about.
	MirrorUnknown MirrorVerdict = "unknown"
)

// Mirror says whether a folder can be a full mirror, and why. Objects another applier owns
// in the cluster are not read by a scan of the repository.
type Mirror struct {
	Answer MirrorVerdict `json:"answer"`
	Detail string        `json:"detail,omitempty"`
}

// GeneratorInput is one file a configMapGenerator or secretGenerator entry reads.
type GeneratorInput struct {
	// File is the input, slash and relative to the repository root.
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

// OverlapConflict records that Ancestor strictly contains Descendant.
type OverlapConflict struct {
	Ancestor   string `json:"ancestor"`
	Descendant string `json:"descendant"`
}

// ReadEdge is one folder-to-folder read: From's build renders documents that live in To,
// a directory outside From's own subtree.
//
// The edges come from the same render rules the writer uses — which bases a kustomization
// actually reaches through resources: and relative paths — so a consumer draws the graph
// the operator would act on rather than one reconstructed from directory names. From is
// always a candidate. To is a directory offered to nobody unless it is the file-reference
// case on [Candidate.ReadBy], in which case it is a candidate too.
//
// An edge is REACH, not a direct reference: a root that reaches a base through another
// base gets one edge to each, not a chain, and a directory nested under another directory
// the same root reads is folded into its parent (reading the parent already reaches it).
// So the edges answer "which folders does this build depend on" exactly, and "who
// references whom, in what order" not at all — that is kustomize's business, and asking it
// is what produced these edges.
type ReadEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// RepoSummary is the repository-level roll-up.
type RepoSummary struct {
	CandidatesByLayout map[Layout]int    `json:"candidatesByLayout"`
	Accepted           int               `json:"accepted"`
	Refused            int               `json:"refused"`
	OverlapConflicts   []OverlapConflict `json:"overlapConflicts,omitempty"`
	// ReadEdges is the repository's folder dependency graph, sorted: one edge per
	// (candidate, directory it renders from outside its own subtree). It is the same
	// relation [Candidate.ReadScope] and [Candidate.ReadBy] report per folder, collected so
	// a consumer can draw the graph without walking the candidate list.
	//
	// Most edges end at a directory that is not a candidate: a folder some kustomization
	// references is never a render root, so it is offered to nobody, and a consumer that
	// draws only candidates draws no edges at all. Those nodes are exactly the edge targets
	// absent from [RepoReportStatus.Candidates] — the report does not also publish them as a
	// list, because a second copy of a set difference is a second thing to keep true.
	ReadEdges []ReadEdge `json:"readEdges,omitempty"`
	// UnsupportedConstructs is the sorted, de-duplicated set of unsupported kustomize
	// features seen across refused candidates, so a tool can say "this repository uses
	// Helm inflation, which the operator does not manage".
	UnsupportedConstructs []string `json:"unsupportedConstructs,omitempty"`
	// ObsoleteFiles are the files of the repository the operator used to read and no longer
	// does, sorted: a leftover .gittargetignore, whose patterns belong in spec.ignoredFiles.
	ObsoleteFiles []string `json:"obsoleteFiles,omitempty"`
}

// RepoReport answers "which folders in this repository could become GitTargets?". It is a
// KRM document: the scan REQUEST is the spec, what was FOUND is the status. See
// [TypeMeta] for why the envelope, and why the document is never served or applyable.
type RepoReport struct {
	TypeMeta `json:",inline"`

	Spec   RepoReportSpec   `json:"spec"`
	Status RepoReportStatus `json:"status"`
}

// RepoReportSpec is the scan that was asked for.
type RepoReportSpec struct {
	// Root is the scanned repository root as passed to ScanRepo.
	Root string `json:"root,omitempty"`
	// Mode is always [ModeScanRepo].
	Mode string `json:"mode"`
	// SelfURLs are the Git URLs given as addressing this repository ([WithSelfURLs]).
	SelfURLs []string `json:"selfURLs,omitempty"`
	// IgnoredFiles are the spec.ignoredFiles lines given ([WithIgnoredFiles]).
	IgnoredFiles []string `json:"ignoredFiles,omitempty"`
	// SerializeNamespace is the spec.serializeNamespace the candidates were checked with
	// ([WithSerializeNamespace]); absent when none was given.
	SerializeNamespace *bool `json:"serializeNamespace,omitempty"`
}

// RepoReportStatus is what the scan found.
type RepoReportStatus struct {
	// Generator names the build that produced this report. Never empty.
	Generator  Generator   `json:"generator"`
	Candidates []Candidate `json:"candidates"`
	Summary    RepoSummary `json:"summary"`
	// Charts are the Helm charts the repository holds, sorted by directory. The operator never
	// writes a chart's files; this is what it read from them.
	Charts []Chart `json:"charts,omitempty"`
}

// Chart is one Helm chart: a directory holding a Chart.yaml that parses with apiVersion, name and
// version. A subchart is a chart of its own.
type Chart struct {
	// Dir is the chart's directory, relative to the scanned root.
	Dir     string `json:"dir"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// Files are the chart's files, sorted, a subchart's excluded.
	Files []ChartFile `json:"files"`
	// ValuesKeys are the top-level keys the chart's values.yaml sets, sorted.
	ValuesKeys []string `json:"valuesKeys,omitempty"`
	// HasSchema says whether the chart has a values.schema.json that parses.
	HasSchema bool `json:"hasSchema"`
	// Problems are the chart files that did not parse, each with why. They are reported, never
	// refused: the operator does not use these files.
	Problems []string `json:"problems,omitempty"`
}

// ChartFile is one file of a chart.
type ChartFile struct {
	// Path is the file's path relative to the scanned root.
	Path string `json:"path"`
	// Role is what the file is to Helm, by its path.
	Role ChartFileRole `json:"role"`
	// Templated says whether a template holds "{{". Helm interprets every "{{", so a template
	// without one renders as written. Set only for a template.
	Templated bool `json:"templated,omitempty"`
}

// ChartFileRole is what one file of a chart is, by its path.
type ChartFileRole string

const (
	// ChartRoleMetadata is Chart.yaml or Chart.lock.
	ChartRoleMetadata ChartFileRole = "metadata"
	// ChartRoleValues is the chart's values.yaml.
	ChartRoleValues ChartFileRole = "values"
	// ChartRoleSchema is values.schema.json.
	ChartRoleSchema ChartFileRole = "schema"
	// ChartRoleCRD is a file under crds/, which Helm installs without rendering.
	ChartRoleCRD ChartFileRole = "crd"
	// ChartRoleTemplate is a file under templates/ that Helm renders.
	ChartRoleTemplate ChartFileRole = "template"
	// ChartRoleHelper is a templates/_*.tpl helper or templates/NOTES.txt.
	ChartRoleHelper ChartFileRole = "helper"
	// ChartRolePackagedSubchart is a charts/*.tgz archive.
	ChartRolePackagedSubchart ChartFileRole = "packaged-subchart"
	// ChartRoleOther is any other file of the chart.
	ChartRoleOther ChartFileRole = "other"
)

// RepoOption configures [ScanRepo].
type RepoOption func(*repoOptions)

type repoOptions struct {
	selfURLs           []string
	ignored            []string
	serializeNamespace *bool
}

// WithSelfURLs names the Git URLs that address the scanned repository, so a Flux or Argo CD
// object whose source names one of them is known to apply it. Without them, such an object
// only may apply the folders its path meets ([ApplierMayApply]).
func WithSelfURLs(urls ...string) RepoOption {
	return func(o *repoOptions) { o.selfURLs = append(o.selfURLs, urls...) }
}

// WithIgnoredFiles checks every candidate as if its GitTarget had these spec.ignoredFiles lines,
// which are relative to the candidate, as a GitTarget's are to its spec.path. To check one folder
// with the lines a person chose for it, scan with them and read that folder's candidate.
//
// The lines decide whether a candidate is accepted, its refusals and what is suggested after them.
// The rest of the report is the folder as the repository holds it: its counts, its rendered types
// and which folders are candidates. A line the GitTarget schema refuses, such as "*", refuses every
// candidate.
func WithIgnoredFiles(lines ...string) RepoOption {
	return func(o *repoOptions) { o.ignored = append(o.ignored, lines...) }
}

// WithSerializeNamespace checks every candidate as the folder of a GitTarget with this
// spec.serializeNamespace. Only false changes the verdict: it says the folder's documents name no
// namespace, because whatever applies it supplies one (folder-apply's or Flux's targetNamespace,
// Argo CD's destination.namespace). A candidate holding a document that names a namespace, or that a
// kustomization's namespace field puts in one, is then refused with [IssueDocumentInOtherNamespace]
// and the file's path. A connected GitTarget accepts a document of its own source namespace; a scan
// knows no source namespace, so here any namespace counts. true checks nothing more than no option
// does, and is echoed in the report all the same.
//
// Like [WithIgnoredFiles] it decides acceptance alone, and a cluster-scoped document that names a
// namespace counts too: a scan reads no cluster, so nothing tells it the type is cluster-scoped.
func WithSerializeNamespace(serialize bool) RepoOption {
	return func(o *repoOptions) { o.serializeNamespace = &serialize }
}

// ScanRepo walks a whole repository and enumerates the folders that could become
// GitTargets, classifying each one's layout and reporting why a folder is refused, who
// applies it, and whether it can be a full mirror. It reads the repository's dependency
// graph, the one the operator's writer builds. It is read-only, needs no cluster, and never
// follows symlinks.
func ScanRepo(ctx context.Context, root string, opts ...RepoOption) (RepoReport, error) {
	var o repoOptions
	for _, opt := range opts {
		opt(&o)
	}
	rep, err := repograph.ScanRepo(ctx, root, o.selfURLs, internalanalyzer.RepoChecks{
		Ignored: o.ignored, NamespaceFree: o.serializeNamespace != nil && !*o.serializeNamespace,
	})
	if err != nil {
		return RepoReport{}, err
	}
	out := repoReportFrom(rep)
	out.Spec.SelfURLs, out.Spec.IgnoredFiles = o.selfURLs, o.ignored
	out.Spec.SerializeNamespace = o.serializeNamespace
	return out, nil
}

// WriteJSON writes the report as indented JSON — byte-for-byte what
// `manifest-analyzer --mode scan-repo --format json` prints.
func (r RepoReport) WriteJSON(w io.Writer) error {
	return writeJSON(w, r.withNonNilCandidates())
}

// WriteYAML writes the report as YAML — byte-for-byte what
// `manifest-analyzer --mode scan-repo --format yaml` prints. The report is a KRM document,
// so this is the serialization it reads best in, and the one a human can commit beside the
// manifests it describes.
func (r RepoReport) WriteYAML(w io.Writer) error {
	return writeYAML(w, r.withNonNilCandidates())
}

// withNonNilCandidates returns a copy whose Candidates marshals as [] rather than null, so
// a consumer can iterate it unconditionally.
func (r RepoReport) withNonNilCandidates() RepoReport {
	if r.Status.Candidates == nil {
		r.Status.Candidates = []Candidate{}
	}
	return r
}

// repoReportFrom projects the internal discovery report onto the public contract.
func repoReportFrom(rep internalanalyzer.RepoReport) RepoReport {
	out := RepoReport{
		TypeMeta: TypeMeta{APIVersion: APIVersion, Kind: KindRepoReport},
		Spec:     RepoReportSpec{Root: rep.Root, Mode: ModeScanRepo},
		Status: RepoReportStatus{
			Generator:  generator(),
			Candidates: make([]Candidate, 0, len(rep.Candidates)),
			Summary: RepoSummary{
				CandidatesByLayout:    make(map[Layout]int, len(rep.Summary.CandidatesByLayout)),
				Accepted:              rep.Summary.Accepted,
				Refused:               rep.Summary.Refused,
				UnsupportedConstructs: rep.Summary.UnsupportedConstructs,
				ObsoleteFiles:         rep.Summary.ObsoleteFiles,
			},
		},
	}
	for layout, n := range rep.Summary.CandidatesByLayout {
		out.Status.Summary.CandidatesByLayout[Layout(layout)] = n
	}
	for _, conflict := range rep.Summary.OverlapConflicts {
		out.Status.Summary.OverlapConflicts = append(out.Status.Summary.OverlapConflicts, OverlapConflict{
			Ancestor: conflict.Ancestor, Descendant: conflict.Descendant,
		})
	}
	for _, edge := range rep.Summary.ReadEdges {
		out.Status.Summary.ReadEdges = append(out.Status.Summary.ReadEdges, ReadEdge{From: edge.From, To: edge.To})
	}
	for _, cand := range rep.Candidates {
		out.Status.Candidates = append(out.Status.Candidates, candidateFrom(cand))
	}
	for _, chart := range rep.Charts {
		out.Status.Charts = append(out.Status.Charts, chartFrom(chart))
	}
	return out
}

func chartFrom(chart internalanalyzer.ChartScan) Chart {
	out := Chart{
		Dir: chart.Dir, Name: chart.Name, Version: chart.Version,
		Files:      make([]ChartFile, 0, len(chart.Files)),
		ValuesKeys: chart.ValuesKeys, HasSchema: chart.HasSchema, Problems: chart.Problems,
	}
	for _, f := range chart.Files {
		out.Files = append(out.Files, ChartFile{Path: f.Path, Role: ChartFileRole(f.Role), Templated: f.Templated})
	}
	return out
}

func candidateFrom(cand internalanalyzer.RepoCandidate) Candidate {
	out := Candidate{
		Path:               cand.Path,
		Layout:             Layout(cand.Layout),
		AcceptedByOperator: cand.AcceptedByOperator,
		RenderRoot:         cand.RenderRoot,
		ReadScope:          cand.ReadScope,
		ReadBy:             cand.ReadBy,
		InferredNamespace:  cand.InferredNamespace,
		Resources: ResourceCounts{
			Rendered: cand.Resources.Rendered,
			Editable: cand.Resources.Editable,
			NonKRM:   cand.Resources.NonKRM,
		},
		OverlapsWith: cand.OverlapsWith,
		RenderedTypes: RenderedTypes{
			ByNamespace:         cand.RenderedTypes.ByNamespace,
			NamespaceUndeclared: cand.RenderedTypes.NamespaceUndeclared,
		},
	}
	for _, in := range cand.GeneratorInputs {
		out.GeneratorInputs = append(out.GeneratorInputs, GeneratorInput{
			File: in.File, Kustomization: in.Kustomization, Kind: in.Kind, Entry: in.Entry, Field: in.Field,
			Key: in.Key,
		})
	}
	for _, reason := range cand.RefusalReasons {
		out.RefusalReasons = append(out.RefusalReasons, RefusalReason{
			Code:     IssueKind(reason.Code),
			Detail:   reason.Detail,
			Solvable: reason.Solvable,
			Actor:    Actor(reason.Actor),
			Path:     reason.Path,
			Fix:      reason.Fix,
		})
	}
	for _, l := range cand.SuggestedIgnoredFiles {
		out.SuggestedIgnoredFiles = append(out.SuggestedIgnoredFiles, SuggestedLine(l))
	}
	for _, n := range cand.NotSuggested {
		out.NotSuggested = append(out.NotSuggested, NotSuggested(n))
	}
	out.AcceptedWithSuggestions = cand.AcceptedWithSuggestions
	out.AppliedBy = AppliedBy{Appliers: make([]Applier, 0, len(cand.AppliedBy.Appliers)),
		Complete: cand.AppliedBy.Complete}
	for _, a := range cand.AppliedBy.Appliers {
		out.AppliedBy.Appliers = append(out.AppliedBy.Appliers, Applier{
			Name: a.Name, Kind: a.Kind, Paths: a.Paths, Applies: ApplierVerdict(a.Applies), Transforms: a.Transforms,
			ChangesCoverage: a.ChangesCoverage, Reason: a.Reason,
		})
	}
	out.Mirror = Mirror{Answer: MirrorVerdict(cand.Mirror.Answer), Detail: cand.Mirror.Detail}
	out.Unknown = cand.Unknown
	return out
}
