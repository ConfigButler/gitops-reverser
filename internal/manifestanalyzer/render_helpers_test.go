// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import "github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"

// renderRoot builds one render root of files through a renderer made for the call: what a fresh
// TreeRenderer renders, the reference a reused one must equal.
func renderRoot(files []manifestedit.FileContent, rootDir string) ([]renderedObject, error) {
	return renderRootWith(files, rootDir, nil)
}

// renderRootWith is renderRoot over a counterfactual tree: replace layers in-memory content over
// paths the tree holds, as attribution's dye and a planned write do.
func renderRootWith(
	files []manifestedit.FileContent, rootDir string, replace map[string][]byte,
) ([]renderedObject, error) {
	return NewTreeRenderer(files, TreeRenderOptions{}).render(rootDir, replace)
}
