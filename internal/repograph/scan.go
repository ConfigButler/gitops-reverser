// SPDX-License-Identifier: Apache-2.0

package repograph

import (
	"context"
	"fmt"
	"os"
	"path"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// ScanRepo is the repository scan over the dependency graph of the checkout at root: one graph per
// run, whose builds, generator inputs and appliers the scanner reports. selfURLs are the Git URLs
// that address the repository, so a Flux or Argo CD object whose source names one applies it. ignored
// are the spec.ignoredFiles lines each candidate is checked with, relative to the candidate.
func ScanRepo(
	ctx context.Context, root string, selfURLs, ignored []string,
) (manifestanalyzer.RepoReport, error) {
	info, err := os.Stat(root)
	if err != nil {
		return manifestanalyzer.RepoReport{}, err
	}
	if !info.IsDir() {
		return manifestanalyzer.RepoReport{}, fmt.Errorf("not a directory: %s", root)
	}
	repo, err := Open(root, selfURLs, nil)
	if err != nil {
		return manifestanalyzer.RepoReport{}, err
	}
	return manifestanalyzer.ScanRepo(ctx, root, repo.ForScan(), ignored)
}

// ForScan is the graph as the repository scan asks it.
func (r *Repo) ForScan() manifestanalyzer.RepoGraph {
	return &scanGraph{r: r, applied: map[string]manifestanalyzer.AppliedBy{}}
}

// scanGraph answers the repository scan from the graph.
type scanGraph struct {
	r *Repo
	// applied memoizes AppliedBy: the scan asks it of a folder twice, for the candidate and for what
	// the repository does not tell about it.
	applied map[string]manifestanalyzer.AppliedBy
}

func (s *scanGraph) RenderRoots() []string { return s.r.g.RenderRoots() }

// FolderBuilds are the builds a writer of the folder at dir makes.
func (s *scanGraph) FolderBuilds(dir string) []string { return s.r.g.TargetBuilds(dir) }

// Build is the graph's build of dir. Its objects are copies: the scanner's store may change them,
// and the graph's own must not change.
func (s *scanGraph) Build(dir string) manifestanalyzer.RepoBuild {
	rendering := s.r.g.Render(dir)
	objects := make([]manifestanalyzer.RenderedEvidence, len(rendering.Objects))
	for i, o := range rendering.Objects {
		if o.Object != nil {
			o.Object = o.Object.DeepCopy()
		}
		objects[i] = o
	}
	return manifestanalyzer.RepoBuild{
		Objects:       objects,
		Reads:         rendering.Reads.Files,
		ReadsComplete: rendering.Err == nil && len(s.r.g.BuildGaps(dir)) == 0,
		Err:           rendering.Err,
	}
}

// GeneratorInputs are the inputs of the generator entries the build of dir runs: its kustomization's,
// and those of every kustomization it includes, inside dir or outside it. A file a kustomization also
// lists under resources: is a resource, and is not among them.
func (s *scanGraph) GeneratorInputs(dir string) []manifestanalyzer.GeneratorInputReport {
	dir = CleanSlash(dir)
	ins := s.r.g.GeneratorInputsRun(dir, func(kustomization string) bool { return path.Dir(kustomization) == dir })
	var out []manifestanalyzer.GeneratorInputReport
	for _, in := range ins {
		if s.ListedAsResource(in.File) {
			continue
		}
		out = append(out, manifestanalyzer.GeneratorInputReport{
			File: in.File, Kustomization: in.Kustomization, Kind: in.Kind, Entry: in.Name, Field: in.Field, Key: in.Key,
		})
	}
	return out
}

// ListedAsResource reports a file a kustomization of the repository names under resources:.
func (s *scanGraph) ListedAsResource(file string) bool {
	for _, reader := range s.r.g.ReadersOf(file) {
		if s.r.g.Kind(reader.Node) == depgraph.KindBuild && reader.How == "resources" {
			return true
		}
	}
	return false
}

// ReadersOf names what reads a file.
func (s *scanGraph) ReadersOf(file string) []string { return s.r.ReadersOf(file) }

func (s *scanGraph) AppliedBy(dir string) manifestanalyzer.AppliedBy {
	if a, ok := s.applied[dir]; ok {
		return a
	}
	a := s.r.AppliedBy(dir)
	s.applied[dir] = a
	return a
}

// Unknown is what the repository does not tell about the folder: the builds a writer of it makes
// that fail, their gaps, and the gaps at what its files become.
func (s *scanGraph) Unknown(dir string) []string {
	var failures []BuildFailure
	var gaps []depgraph.Gap
	for _, build := range s.r.g.TargetBuilds(dir) {
		if err := s.r.g.Render(build).Err; err != nil {
			failures = append(failures, BuildFailure{Dir: build, Err: err.Error()})
		}
		gaps = append(gaps, s.r.g.BuildGaps(build)...)
	}
	return s.r.Unknown(dir, failures, gaps, s.AppliedBy(dir))
}
