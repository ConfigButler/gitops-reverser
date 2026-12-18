// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"io"
	"io/fs"

	internalanalyzer "github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// IssueKind classifies why a folder was not accepted. The values are the operator's own
// refusal codes. They are the part of an [Issue] worth matching on, and they change less
// often than the surrounding shape — but pre-1.0 they can still change.
//
// The set below is complete: every kind the operator can raise is declared here, including
// the three that only a live write path emits (they reach a consumer through GitTarget
// status rather than through [ScanFolder] or [ScanRepo], which are structure-only). A
// consumer matching on these constants can recognise every code it will ever be handed.
type IssueKind string

const (
	// IssueDuplicate marks a document that duplicates an earlier manifest identity.
	IssueDuplicate IssueKind = "duplicate-identity"
	// IssueNonKRM marks YAML that does not parse as a Kubernetes manifest.
	IssueNonKRM IssueKind = "non-krm-yaml"
	// IssueInvalidYAML marks a document that does not parse as YAML.
	IssueInvalidYAML IssueKind = "invalid-yaml"
	// IssueImpureManagedFile marks a file holding managed resources that also holds a
	// non-managed document. A managed file may contain only valid KRM documents.
	IssueImpureManagedFile IssueKind = "impure-managed-file"
	// IssueMixedFile marks a managed file that also holds an allowlisted non-API KRM
	// document (a kustomization). Allowlisted KRM must be retained in its own file.
	IssueMixedFile IssueKind = "mixed-managed-allowlisted"
	// IssueUnresolvedKRM marks recognized KRM that cannot be tied to a single served,
	// followable resource. Only a cluster-aware scan reports this.
	IssueUnresolvedKRM IssueKind = "unresolved-krm"
	// IssueOutOfScope marks a watched kind whose resource falls outside the GitTarget's
	// scope (right kind, wrong namespace). Only a cluster-aware scan reports this.
	IssueOutOfScope IssueKind = "out-of-scope"
	// IssueUnsupportedKustomize marks a kustomization.yaml using a feature the writer
	// cannot map back to editable source documents (generators, patches, components,
	// Helm inflation, replacements, transformers, name prefixes, remote bases).
	IssueUnsupportedKustomize IssueKind = "unsupported-kustomize"
	// IssueForeignFile marks a non-YAML regular file the operator cannot manage.
	IssueForeignFile IssueKind = "foreign-file"
	// IssueFileTooLarge marks a file larger than the operator reads: 10 MiB of YAML or JSON, or
	// 1 MiB of any other file a generator reads. The file may hold manifests, or be what a build
	// needs, so ask its author to make it smaller before offering to ignore it.
	IssueFileTooLarge IssueKind = "file-too-large"
	// IssueForeignSymlink marks a symlink, which a writer could follow out of the subtree.
	IssueForeignSymlink IssueKind = "foreign-symlink"
	// IssueForeignSubmodule marks a nested Git submodule.
	IssueForeignSubmodule IssueKind = "foreign-submodule"
	// IssueIgnoreShadowsManaged marks a spec.ignoredFiles pattern that matches a path the
	// operator writes, which would blind it to its own file.
	IssueIgnoreShadowsManaged IssueKind = "ignore-shadows-managed"
	// IssueWriteEscapesScope marks a planned write that would leave the GitTarget's path.
	IssueWriteEscapesScope IssueKind = "write-escapes-scope"
	// IssueChartAtRoot marks a GitTarget path that is a Helm chart, or inside one: Argo CD renders
	// a chart's path as Helm, so manifests the operator wrote there would never be applied.
	IssueChartAtRoot IssueKind = "chart-at-root"
	// IssueWriteIntoChart marks a planned write into a Helm chart's directory, which the operator
	// never writes.
	IssueWriteIntoChart IssueKind = "write-into-chart"
	// IssueSecondCopy marks a write that would create an object a file named in spec.ignoredFiles
	// already declares, which would put two copies of it in the folder's build.
	IssueSecondCopy IssueKind = "second-copy"
	// IssueAmbiguousLayout marks a GitTarget path covering more than one kustomize render root,
	// so a new document has no single root to be placed into. It is a property of the observed
	// folder rather than of the spec, so nothing can reject it before the folder is read; the
	// fix is to point the GitTarget at one of the roots it covers.
	IssueAmbiguousLayout IssueKind = "ambiguous-layout"
	// IssueMultipleSourceNamespaces marks a GitTarget that declared its folder namespace-free
	// (spec.serializeNamespace: false) and that more than one source namespace reaches. With the
	// namespace stripped, two live objects of the same name produce one indistinguishable
	// document, so the write is refused. It is the one kind here that is a property of the
	// CONFIGURATION rather than of the folder: no repository content can cause it or clear it.
	IssueMultipleSourceNamespaces IssueKind = "multiple-source-namespaces"
	// IssueDocumentInOtherNamespace marks a document of a folder checked as namespace-free
	// ([WithSerializeNamespace] with false, or a GitTarget with spec.serializeNamespace: false) that belongs to a
	// namespace: its own metadata.namespace, or the namespace field of a kustomization that lists
	// it. The GitTarget's source namespace is the one exception, and a scan has none. An applier
	// that sets the namespace for the whole folder would build such a document and the one the
	// operator writes for its live object as two objects with one identity.
	IssueDocumentInOtherNamespace IssueKind = "document-in-other-namespace"
	// IssueUnrenderedPlacement marks a new document a kustomize folder would hold but never
	// render: spec.placement.useKustomize declares the operator maintains the folder's root, and
	// the path the document resolved to is governed by no resources: list. Like the kind above it
	// is a property of the configuration rather than of the folder's content.
	IssueUnrenderedPlacement IssueKind = "unrendered-placement"
	// IssueWriteFanIn marks an in-place edit of a source file that more than one kustomize
	// render root reaches.
	IssueWriteFanIn IssueKind = "write-fan-in"
	// IssueRenderRefused marks a planned write kustomize itself will not vouch for: the
	// flush was re-rendered with the write applied, and the result was not the live
	// object. Only a live write raises it; a structure-only scan never can.
	IssueRenderRefused IssueKind = "kustomize-render-refused"
	// IssueRenderDoesNotMatchLive marks a rendered ${...} value whose corresponding live
	// field is absent or different. Only a live write raises it.
	IssueRenderDoesNotMatchLive IssueKind = "render-does-not-match-live"
	// IssueUnplaceableEdit marks a live change the writer could not place in any source
	// document. Only a live write raises it.
	IssueUnplaceableEdit IssueKind = "unplaceable-edit"
	// IssueUnownedDeletePatch marks the path of an operator-owned `$patch: delete` holding content
	// the operator did not write, or a document a `$patch: delete` the operator did not write keeps
	// out of the render while its object is live. Only a live write raises it.
	IssueUnownedDeletePatch IssueKind = "unowned-delete-patch"
)

// Actor names who can solve a refusal. It is empty unless the refusal is solvable —
// naming someone for a refusal they cannot act on is worse than naming nobody.
//
// It matters because some refusals are solvable ONLY by the person who owns the GitTarget,
// who is often not the person reading the message: rendering an out-of-scope refusal as
// "fix your repository" to a repository author who cannot is the failure this half
// prevents.
//
// # Which scan can report which value
//
// [ScanFolder] and [ScanRepo] are STRUCTURE-ONLY: they read files and never a cluster. They
// report [ActorUnknown] or [ActorRepositoryAuthor], and never [ActorPlatformOperator] —
// not as an accident of the current code, but because the two refusals that name the
// platform operator both need something only a cluster can supply. [IssueOutOfScope] needs
// a GitTarget's declared scope, and an unfollowable-type refusal needs a type registry that
// has seen the API server. A structure-only scan has neither, and a scan that cannot see the
// cluster has no business claiming a CRD is missing.
//
// So a consumer's platform-operator branch is unreachable for these two entry points. That
// is a guarantee rather than a gap: it is what makes it safe to render a refusal from a repo
// scan as "the repository author can fix this, or nobody can". Only the operator's own live
// write path names the platform operator.
type Actor string

const (
	// ActorUnknown is the zero value: nobody can solve this refusal, or the check did not
	// say who.
	ActorUnknown Actor = ""
	// ActorRepositoryAuthor is the person who owns the files in the repository.
	ActorRepositoryAuthor Actor = "repository-author"
	// ActorPlatformOperator is the person who owns the GitTarget — its scope, its path,
	// and the CRDs installed in the cluster it mirrors.
	ActorPlatformOperator Actor = "platform-operator"
)

// Issue is one reason a folder is not accepted, or one fact a stricter policy may treat
// as blocking.
type Issue struct {
	Kind IssueKind `json:"kind"`
	// Path is the offending file, slash-separated and relative to the scan root. Empty
	// when the issue is about the folder as a whole.
	Path string `json:"path"`
	// DocumentIndex is the zero-based index of the offending document within Path.
	DocumentIndex int `json:"documentIndex"`
	// Message is a human-readable explanation. It is not a stable string.
	Message string `json:"message"`
	// Solvable says whether anyone can make this folder acceptable with this release. It
	// is set by the check that raised the issue, because only that check knows: one code
	// answers differently depending on which branch emitted it, which is why this is a
	// field on the emitted value rather than a table beside the constants.
	//
	// It describes THIS RELEASE and promises nothing about the future, so read it on every
	// scan rather than caching a mapping from it.
	Solvable bool `json:"solvable"`
	// Actor names who can solve it. Empty unless Solvable — a code alone cannot tell "fix
	// your YAML" from "this folder cannot be adopted", and rendering an out-of-scope
	// refusal as "fix your repository" to someone who cannot is what this half prevents.
	Actor Actor `json:"actor,omitempty"`
}

// Identity names one Kubernetes document as it appears in the file.
type Identity struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
}

// RetainedDocument is content the operator keeps but never writes: build directives such
// as a kustomization.yaml. They are read as context, never edited as resources.
type RetainedDocument struct {
	Path          string `json:"path"`
	DocumentIndex int    `json:"documentIndex"`
	// Identity is set only when a named Kubernetes resource is hiding inside an
	// allowlisted build-directive file — the mixed-file case, which is refused. It is nil
	// for the ordinary whole-file retention of a kustomization.yaml, which names no
	// resource.
	Identity *Identity `json:"identity,omitempty"`
	// Unsupported reports that this retained file uses a construct the writer cannot map
	// back to editable source. It is the cause of an IssueUnsupportedKustomize.
	Unsupported bool `json:"unsupported,omitempty"`
}

// FolderReport answers "may this folder become a GitTarget?". It is a KRM document: the
// scan REQUEST is the spec, what was FOUND is the status. See [TypeMeta] for why the
// envelope, and why the document is never served or applyable.
type FolderReport struct {
	TypeMeta `json:",inline"`

	Spec   FolderReportSpec   `json:"spec"`
	Status FolderReportStatus `json:"status"`
}

// FolderReportSpec is the scan that was asked for.
type FolderReportSpec struct {
	// Root is the scanned folder as passed to ScanFolder. Empty for ScanFolderFS.
	Root string `json:"root,omitempty"`
	// Mode is always [ModeScanFolder].
	Mode string `json:"mode"`
}

// FolderReportStatus is what the scan found.
type FolderReportStatus struct {
	// Generator names the build that produced this report. Never empty.
	Generator Generator `json:"generator"`
	// Accepted is the gate decision. When false, Issues says why.
	Accepted bool `json:"accepted"`
	// Issues is empty when Accepted, and never nil in the marshaled JSON.
	Issues []Issue `json:"issues"`
	// Retained lists the build directives read as context.
	Retained []RetainedDocument `json:"retained,omitempty"`
}

// ScanFolder runs the adoption gate over a folder on disk. It is read-only, needs no
// cluster, and never follows symlinks.
//
// The returned error covers only I/O: a folder that cannot be adopted is a successful
// scan with Accepted=false, not an error.
func ScanFolder(ctx context.Context, root string) (FolderReport, error) {
	result, err := internalanalyzer.ScanDir(ctx, root, nil, nil, folderScanPolicy())
	if err != nil {
		return FolderReport{}, err
	}
	report := folderReportFrom(result.Acceptance)
	report.Spec.Root = root
	return report, nil
}

// ScanFolderFS is ScanFolder over an arbitrary [io/fs.FS] — an in-memory tree, a tarball,
// or a Git tree exposed as a filesystem. It cannot fail: an unreadable file becomes an
// issue, not an error.
func ScanFolderFS(ctx context.Context, fsys fs.FS) FolderReport {
	return folderReportFrom(internalanalyzer.Scan(ctx, fsys, nil, nil, folderScanPolicy()).Acceptance)
}

// WriteJSON writes the report as indented JSON — byte-for-byte what
// `manifest-analyzer --mode scan-folder --format json` prints.
func (r FolderReport) WriteJSON(w io.Writer) error {
	return writeJSON(w, r.withNonNilIssues())
}

// WriteYAML writes the report as YAML — byte-for-byte what
// `manifest-analyzer --mode scan-folder --format yaml` prints. The report is a KRM
// document, so this is the serialization it reads best in, and the one a human can commit
// beside the manifests it describes.
func (r FolderReport) WriteYAML(w io.Writer) error {
	return writeYAML(w, r.withNonNilIssues())
}

// withNonNilIssues returns a copy whose Issues marshals as [] rather than null, so a
// consumer can iterate it unconditionally.
func (r FolderReport) withNonNilIssues() FolderReport {
	if r.Status.Issues == nil {
		r.Status.Issues = []Issue{}
	}
	return r
}

// folderScanPolicy is the structure-only adoption gate the CLI's scan-folder mode also applies:
// internalanalyzer.FolderScanPolicy, kept in one place so the two can never disagree.
func folderScanPolicy() internalanalyzer.ScanPolicy {
	return internalanalyzer.FolderScanPolicy()
}

// folderReportFrom projects the internal acceptance decision onto the public contract.
// It is deliberately a copy rather than a type alias: the public shape must be free to
// stay still while the internal one moves.
func folderReportFrom(acc internalanalyzer.Acceptance) FolderReport {
	report := FolderReport{
		TypeMeta: TypeMeta{APIVersion: APIVersion, Kind: KindFolderReport},
		Spec:     FolderReportSpec{Mode: ModeScanFolder},
		Status: FolderReportStatus{
			Generator: generator(),
			Accepted:  acc.Accepted,
			Issues:    make([]Issue, 0, len(acc.Issues)),
		},
	}
	for _, issue := range acc.Issues {
		report.Status.Issues = append(report.Status.Issues, Issue{
			Kind:          IssueKind(issue.Kind),
			Path:          issue.Path,
			DocumentIndex: issue.DocumentIndex,
			Message:       issue.Message,
			Solvable:      issue.Solvable,
			Actor:         Actor(issue.Actor),
		})
	}
	for _, rd := range acc.Retained {
		doc := RetainedDocument{
			Path:          rd.Location.Path,
			DocumentIndex: rd.Location.DocumentIndex,
			Unsupported:   rd.Unsupported,
		}
		if rd.Identity.Kind != "" {
			doc.Identity = &Identity{
				APIVersion: rd.Identity.APIVersion,
				Kind:       rd.Identity.Kind,
				Namespace:  rd.Identity.Namespace,
				Name:       rd.Identity.Name,
			}
		}
		report.Status.Retained = append(report.Status.Retained, doc)
	}
	return report
}
