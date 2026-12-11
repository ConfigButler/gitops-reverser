// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"fmt"
	"strings"
)

// What the repository scan asks the dependency graph (docs/spec/dependency-graph-on-the-write-path.md),
// and the answers it shares with the onboarding check. The graph is drawn by internal/repograph over
// internal/depgraph, which imports this package, so the scan takes the graph from its caller.

// RepoGraph is the dependency graph of a repository, as the repository scan asks it.
type RepoGraph interface {
	// RenderRoots are the directories of the kustomizations no other kustomization of the repository
	// includes, sorted: the builds a candidate folder is made of.
	RenderRoots() []string
	// Build is the kustomize build of a directory, as the writer builds it.
	Build(dir string) RepoBuild
	// GeneratorInputs are the files the generator entries of the build of dir read, sorted by file.
	GeneratorInputs(dir string) []GeneratorInputReport
	// ListedAsResource reports a file a kustomization of the repository names under resources:: a
	// folder holding it is part of that build, not a folder of its own.
	ListedAsResource(file string) bool
	// ReadersOf names what of the repository reads a file, for a person: a build, a generator, a release.
	ReadersOf(file string) []string
	// AppliedBy is who applies the folder at dir, as far as the repository says.
	AppliedBy(dir string) AppliedBy
	// Unknown is what the repository does not tell about the folder at dir, in words a team acts on:
	// a build that fails, a source the graph cannot read, a reference it cannot resolve.
	Unknown(dir string) []string
	// FolderBuilds are the kustomize builds a writer of the folder at dir makes, sorted: what keeping
	// it in sync reads.
	FolderBuilds(dir string) []string
}

// RepoBuild is one kustomize build of the repository.
type RepoBuild struct {
	// Objects are what it renders.
	Objects []RenderedEvidence
	// Reads are the files it read, slash paths from the repository root, sorted.
	Reads []string
	// ReadsComplete says Reads names every file the build reads: it is false when the build failed,
	// or reads a build that did, before kustomize read everything.
	ReadsComplete bool
	// Err is why it fails.
	Err error
}

// ApplierVerdict says whether an object applies a folder.
type ApplierVerdict string

const (
	// ApplierApplies is a Flux or Argo CD object the graph shows applying a file of the folder.
	ApplierApplies ApplierVerdict = "applies"
	// ApplierMayApply is one whose path holds the folder or lies in it, and whose source the graph
	// cannot tie to this repository: it applies the folder if its source is this repository.
	ApplierMayApply ApplierVerdict = "may apply"
)

// ApplierAnswer is one Flux or Argo CD object that applies a folder, or may.
type ApplierAnswer struct {
	// Name is the object as its cluster names it, with where the repository declares it.
	Name string `json:"name"`
	// Kind is its kind: "Kustomization", "Application", ...
	Kind string `json:"kind"`
	// Paths are the folders it applies, as it names them.
	Paths   []string       `json:"paths,omitempty"`
	Applies ApplierVerdict `json:"applies"`
	// Transforms are the fields it sets that change what it applies on the way to the cluster.
	Transforms []string `json:"transforms,omitempty"`
	// ChangesCoverage says a transform can change an object's namespace, name or labels, so which
	// rule covers the object in the cluster is unknown.
	ChangesCoverage bool `json:"changesCoverage,omitempty"`
	// Reason says why it only may apply the folder.
	Reason string `json:"reason,omitempty"`
}

// AppliedBy is who applies a folder, as far as the repository says.
type AppliedBy struct {
	Appliers []ApplierAnswer `json:"appliers"`
	// Complete says no object may apply the folder beyond those listed as applying it. An object the
	// repository does not declare, such as one created by hand, is the cluster's to say.
	Complete bool `json:"complete"`
}

// MirrorVerdict is whether a folder can be a full mirror of what its rules watch.
type MirrorVerdict string

const (
	// MirrorYes is a folder that can be a full mirror.
	MirrorYes MirrorVerdict = "yes"
	// MirrorNo is a folder that cannot, for the reason given.
	MirrorNo MirrorVerdict = "no"
	// MirrorUnknown is a folder the repository does not say enough about.
	MirrorUnknown MirrorVerdict = "unknown"
)

// MirrorAnswer says whether a folder can be a full mirror, and why.
type MirrorAnswer struct {
	Answer MirrorVerdict `json:"answer"`
	Detail string        `json:"detail,omitempty"`
}

// MirrorEvidence is what the full-mirror rule reads about a folder.
type MirrorEvidence struct {
	// Accepted says the folder checks pass.
	Accepted bool
	// Kustomize says the folder holds a kustomization; Chart that it holds a Helm chart.
	Kustomize, Chart bool
	// Unrendered counts the manifests the folder's builds read and do not render, such as one a
	// "$patch: delete" removes: the sweep leaves them alone.
	Unrendered int
	// Unlisted counts the manifests in a kustomization's folder that the folder's builds do not read:
	// none of them renders them, whatever a kustomization elsewhere lists.
	Unlisted int
	// Outside are the files its builds read outside the folder; ReadsComplete says that is all.
	Outside       []string
	ReadsComplete bool
	// Failure is why a build of the folder fails, "" when none does.
	Failure string
	// Appliers are who applies the folder, or may.
	Appliers []ApplierAnswer
}

// FullMirror says whether a folder can be a full mirror: what keeping it in sync
// (spec.prune.mode "Always") needs first. A plain folder can; a kustomize folder can when its builds
// render every manifest it holds, read nothing outside it, and no applier transforms what they
// render. Objects another applier owns are the cluster's to say.
func FullMirror(m MirrorEvidence) MirrorAnswer {
	var missing, unknown []string
	if !m.Accepted {
		missing = append(missing, "the folder checks fail")
	}
	transforms, mayTransform := transformingAppliers(m.Appliers)
	if len(transforms) > 0 {
		missing = append(missing, strings.Join(transforms, "; ")+": the cluster holds what that makes, not "+
			"what Git holds")
	}
	if len(mayTransform) > 0 {
		unknown = append(unknown, strings.Join(mayTransform, "; ")+", if it applies the folder")
	}
	switch {
	case m.Chart:
		unknown = append(unknown, "a Helm chart: whether what it renders can be mirrored is not read by this check")
	case m.Kustomize:
		missing, unknown = kustomizeMirror(m, missing, unknown)
	}
	switch {
	case len(missing) > 0:
		return MirrorAnswer{Answer: MirrorNo, Detail: strings.Join(missing, "; ")}
	case len(unknown) > 0:
		return MirrorAnswer{Answer: MirrorUnknown, Detail: strings.Join(unknown, "; ")}
	case m.Kustomize:
		return MirrorAnswer{Answer: MirrorYes, Detail: "a kustomize folder whose builds render every manifest it " +
			"holds, with no base outside it and no applier transform; objects another applier owns are the " +
			"cluster's to say"}
	default:
		return MirrorAnswer{Answer: MirrorYes, Detail: "a plain folder of manifests"}
	}
}

// transformingAppliers names the appliers that transform what they apply: those that apply the
// folder, and those that may.
func transformingAppliers(appliers []ApplierAnswer) ([]string, []string) {
	var applies, may []string
	for _, a := range appliers {
		if len(a.Transforms) == 0 {
			continue
		}
		named := fmt.Sprintf("%s sets %s", a.Name, strings.Join(a.Transforms, ", "))
		if a.Applies == ApplierApplies {
			applies = append(applies, named)
		} else {
			may = append(may, named)
		}
	}
	return applies, may
}

// kustomizeMirror adds what a kustomize folder misses, or leaves unknown, for a full mirror.
func kustomizeMirror(m MirrorEvidence, missing, unknown []string) ([]string, []string) {
	if m.Failure != "" {
		return missing, append(unknown, m.Failure)
	}
	switch m.Unrendered {
	case 0:
	case 1:
		missing = append(missing, "1 manifest the folder's builds read is not rendered by them: the sweep "+
			"leaves it alone")
	default:
		missing = append(missing, fmt.Sprintf("%d manifests the folder's builds read are not rendered by them: "+
			"the sweep leaves them alone", m.Unrendered))
	}
	switch m.Unlisted {
	case 0:
	case 1:
		missing = append(missing, "1 manifest in a kustomization's folder is not read by the folder's builds: "+
			"none of them renders it")
	default:
		missing = append(missing, fmt.Sprintf("%d manifests in a kustomization's folder are not read by the "+
			"folder's builds: none of them renders them", m.Unlisted))
	}
	if len(m.Outside) > 0 {
		files := "1 file"
		if len(m.Outside) != 1 {
			files = fmt.Sprintf("%d files", len(m.Outside))
		}
		missing = append(missing, fmt.Sprintf("its build reads %s outside the folder (%s): a base the sync "+
			"cannot mirror", files, strings.Join(m.Outside, ", ")))
	}
	if !m.ReadsComplete {
		unknown = append(unknown, "what its build reads is not complete")
	}
	return missing, unknown
}

// KustomizationDirs are the directories whose kustomization a build reads: each build's own, and
// every base it includes, from the builds' directories and the files they read. A Flux
// Kustomization saved as kustomization.yaml is read by no build, so its folder is not one.
func KustomizationDirs(builds, reads []string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, b := range builds {
		out[b] = struct{}{}
	}
	for _, f := range reads {
		if isKustomizationFile(f) {
			out[slashDir(f)] = struct{}{}
		}
	}
	return out
}

// UnderKustomization reports a file whose folder, or a folder above it, is one of dirs.
func UnderKustomization(file string, dirs map[string]struct{}) bool {
	for dir := slashDir(file); ; dir = slashDir(dir) {
		if _, ok := dirs[dir]; ok {
			return true
		}
		if dir == "." || dir == "" {
			return false
		}
	}
}
