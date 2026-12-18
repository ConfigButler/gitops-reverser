// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"io/fs"
)

// treeGraph is a RepoGraph for this package's own tests, which cannot import internal/depgraph:
// it imports this package. It builds with the renderer the graph builds with, enumerates the
// render targets as the graph does, and declares no appliers and no generator inputs. The scan
// over the real graph is tested in scan_repo_test.go, an external test package.
type treeGraph struct {
	r         *TreeRenderer
	kusts     map[string]*kustomizationDoc
	resources map[string]struct{}
}

func newTreeGraph(fsys fs.FS) *treeGraph {
	scan := collectFiles(fsys)
	kusts := parseKustomizations(buildFiles(scan.YAMLFiles))
	return &treeGraph{
		r: NewTreeRenderer(scan.RenderFiles(), TreeRenderOptions{
			NotABuild: func(_ string, content []byte) bool { return IsFluxKustomizationResource(content) },
		}),
		kusts:     kusts,
		resources: reachedResourceFiles(kusts),
	}
}

func (g *treeGraph) RenderRoots() []string { return renderTargets(g.kusts) }

func (g *treeGraph) Build(dir string) RepoBuild {
	objects, reads, err := g.r.RenderRecorded(dir)
	return RepoBuild{Objects: objects, Reads: reads.Files, ReadsComplete: err == nil, Err: err}
}

func (g *treeGraph) GeneratorInputs(string) []GeneratorInputReport { return nil }

func (g *treeGraph) ListedAsResource(file string) bool {
	_, ok := g.resources[file]
	return ok
}

func (g *treeGraph) AppliedBy(string) AppliedBy {
	return AppliedBy{Appliers: []ApplierAnswer{}, Complete: true}
}

func (g *treeGraph) ReadersOf(string) []string { return nil }

func (g *treeGraph) Unknown(string) []string { return nil }

func (g *treeGraph) FolderBuilds(dir string) []string {
	var out []string
	for _, root := range g.RenderRoots() {
		if pathWithin(root, dir) {
			out = append(out, root)
		}
	}
	return out
}

// scanTree is the repository scan of fsys over its treeGraph.
func scanTree(fsys fs.FS) RepoReport {
	return scanRepoFS(context.Background(), fsys, newTreeGraph(fsys), RepoChecks{})
}
