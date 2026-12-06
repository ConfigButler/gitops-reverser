// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Small trees the tests compose: the building blocks of the generator and the unit tests.

func coverageConfigMap(name, namespace, color string) string {
	ns := ""
	if namespace != "" {
		ns = "\n  namespace: " + namespace
	}
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + ns + "\ndata:\n  color: " + color + "\n"
}

// coverageDeployment is a Deployment reading the ConfigMap named ref.
func coverageDeployment(name, ref string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n" +
		"      containers:\n      - name: app\n        image: app:1\n        envFrom:\n        - configMapRef:\n" +
		"            name: " + ref + "\n"
}

const coverageKustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"

// coverageReplacement copies the source ConfigMap's color into the target's.
const coverageReplacement = "replacements:\n- source:\n    kind: ConfigMap\n    name: source\n" +
	"    fieldPath: data.color\n  targets:\n  - select:\n      kind: ConfigMap\n      name: target\n" +
	"    fieldPaths: [data.color]\n"

func coverageFiles(tree map[string]string) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(tree))
	for _, p := range sortedKeys(tree) {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(tree[p])})
	}
	return out
}

// changedNodes is Graph.ChangedNodes between two lists of files, for a test that holds no graph of
// the tree before: ChangedNodes reads nothing of the graph but its tree.
func changedNodes(before, after []manifestedit.FileContent) []string {
	s := emptyState()
	for _, f := range before {
		s.files = s.files.set(filepathToSlash(f.Path), newFileEntry(f.Content))
	}
	return (&Graph{st: s}).ChangedNodes(Diff(before, after))
}

// ReadTreeFiles reads every regular file under root as slash, root-relative FileContent,
// skipping README files: they are prose, and no deployer reads them.
func ReadTreeFiles(fsys fs.FS) ([]manifestedit.FileContent, error) {
	var out []manifestedit.FileContent
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || strings.EqualFold(path.Base(p), "README.md") {
			return nil
		}
		content, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		out = append(out, manifestedit.FileContent{Path: p, Content: content})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading tree: %w", err)
	}
	return out, nil
}

// incomplete is the sorted, distinct reasons of a graph's gaps: what the exports summarize.
func incomplete(g *Graph) []string {
	out := make([]string, 0, len(g.Gaps()))
	for _, gap := range g.Gaps() {
		out = append(out, gap.Reason)
	}
	sort.Strings(out)
	return dedupeSorted(out)
}
