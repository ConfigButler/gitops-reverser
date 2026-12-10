// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"sort"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// What the writer reads through a graph: the files of the tree, and the builds of the directories
// it renders. The writer plans over these instead of over a checkout on disk, so the graph's
// renderer is the only one that runs kustomize on the write path.

// File is the content of one file of the tree, whether the tree holds it, and why a file the tree
// holds could not be read: its blob is missing, or it is too large (manifestanalyzer.IsFileTooLarge).
// A file that holds no manifest is read now (BlobReader). The content is the graph's own: a caller
// must not change it.
func (g *Graph) File(p string) ([]byte, bool, error) {
	e, ok := g.st.files.get(filepathToSlash(p))
	if !ok {
		return nil, false, nil
	}
	content, err := g.st.bytesOf(filepathToSlash(p), e)
	return content, true, err
}

// Unread reports a file whose blob could not be read when the graph was drawn, where reading it again
// may succeed: a caller names the blob again (Apply) to do so, and what needed it is drawn again.
func (g *Graph) Unread(p string) bool {
	e := g.st.files.at(filepathToSlash(p))
	return e.retry || (e.unread != nil && !e.tooLarge)
}

// FilesUnder lists the files of the tree at or under dir, sorted. "" and "." are the whole tree.
func (g *Graph) FilesUnder(dir string) []string {
	var out []string
	g.st.files.each(func(p string, _ fileEntry) {
		if pathWithin(p, dir) {
			out = append(out, p)
		}
	})
	sort.Strings(out)
	return out
}

// Rendering is one build of a directory: what it produced, what kustomize read while building it,
// and why it failed. The objects are the graph's own: a caller must not change them.
type Rendering struct {
	Objects []manifestanalyzer.RenderedEvidence
	Reads   manifestanalyzer.BuildReads
	Err     error
}

// Render is the build of one kustomization directory of the tree, as the graph's renderer builds
// it, with the images: and replicas: values it attributes. The build of a render target, or of a
// directory a deployer applies, is the one the graph drew; any other directory is built now.
//
// Building one now uses the renderer of the graph's lineage while it renders this tree, and a new
// one otherwise, as Apply does. Call it only on the goroutine that builds the lineage's graphs.
func (g *Graph) Render(dir string) Rendering {
	dir = cleanPath(dir)
	if f := g.st.frags.at(fragRender + dir); f != nil && f.res != nil {
		return Rendering{Objects: f.res.objects, Reads: f.res.reads, Err: f.res.err}
	}
	var r Rendering
	r.Objects, r.Reads, r.Err = g.renderer().RenderRecorded(dir)
	return r
}

// renderer is a renderer of the graph's tree: the lineage's while it renders this tree, a new one
// otherwise. The new one is not kept: the lineage's renderer goes on with the graph built last.
func (g *Graph) renderer() *manifestanalyzer.TreeRenderer {
	if slot := g.st.rend; slot != nil && slot.at == g.st {
		return slot.r
	}
	return g.st.newRenderer(&failedReads{})
}

// treeRenderOptions are the options every renderer of the graph is built with: a Flux
// Kustomization saved as kustomization.yaml is not a build, and a file the graph does not hold is read
// when a build opens it. A read that fails is noted in failed, unless the file is too large to read.
func treeRenderOptions(read BlobReader, failed *failedReads) manifestanalyzer.TreeRenderOptions {
	return manifestanalyzer.TreeRenderOptions{
		NotABuild: func(_ string, content []byte) bool { return isFluxKustomizationCR(content) },
		Read: func(p, blob string) ([]byte, error) {
			content, err := readBlob(read, p, blob)
			if err != nil && !manifestanalyzer.IsFileTooLarge(err) {
				failed.note(p)
			}
			return content, err
		},
	}
}

// Digest is an opaque digest of one file's content, and whether the tree holds the file: two
// files with the same digest hold the same bytes. A file whose blob could not be read has none.
func (g *Graph) Digest(p string) (string, bool) {
	e, ok := g.st.files.get(filepathToSlash(p))
	if !ok || e.unread != nil {
		return "", ok
	}
	return e.sum, true
}

// Blob is the blob a file of the tree was read from, when the change that wrote it named one, and
// whether the tree holds the file.
func (g *Graph) Blob(p string) (string, bool) {
	e, ok := g.st.files.get(filepathToSlash(p))
	return e.blob, ok
}
