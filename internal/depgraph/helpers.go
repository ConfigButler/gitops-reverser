// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"path"
	"sort"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Small path and YAML helpers. They are copies of the analyzer's, kept here so that the graph
// reaches the analyzer only through its exported renderer.

func contentByPath(files []manifestedit.FileContent) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for _, f := range files {
		out[filepathToSlash(f.Path)] = f.Content
	}
	return out
}

func filepathToSlash(p string) string { return strings.ReplaceAll(p, "\\", "/") }

// slashDir is the directory of a slash path, "." at the root.
func slashDir(p string) string {
	dir := path.Dir(filepathToSlash(p))
	if dir == "/" || dir == "" {
		return "."
	}
	return dir
}

func isYAMLPath(p string) bool {
	ext := path.Ext(p)
	return ext == ".yaml" || ext == ".yml"
}

func isKustomizationFile(p string) bool {
	base := path.Base(filepathToSlash(p))
	return base == "kustomization.yaml" || base == "kustomization.yml"
}

// groupOf is the API group of an apiVersion: "" for the core group ("v1").
func groupOf(apiVersion string) string {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		return ""
	}
	return group
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
