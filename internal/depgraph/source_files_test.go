// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

func sourceConfigMap(name string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: " + name + ", namespace: team-a}\n"
}

// sourceTree is a repository as a team may have one: a folder to apply, and what lies in and beside it.
func sourceTree() map[string]string {
	return map[string]string{
		"apps/web/cm.yaml":               sourceConfigMap("web"),
		"apps/web/.sops.yaml":            "creation_rules: []\n",
		"apps/web/README.md":             "# Web\n",
		"apps/web/logo.png":              "png",
		"apps/web/deep/cm.yml":           sourceConfigMap("deep"),
		"apps/web/db/kustomization.yaml": "resources: [cm.yaml, ../../../base]\n",
		"apps/web/db/cm.yaml":            sourceConfigMap("db"),
		"apps/web/db/unused.yaml":        sourceConfigMap("unused"),
		"base/kustomization.yaml":        "resources: [cm.yaml]\n",
		"base/cm.yaml":                   sourceConfigMap("base"),
		"base/notes.yaml":                sourceConfigMap("notes"),
		".gitops-api/crd.yaml":           sourceConfigMap("copy-of-a-crd"),
		".gitops-api/more/crd.yaml":      sourceConfigMap("another-copy"),
		"apps/kustomized/kustomization.yaml": "namespace: team-a\ngeneratorOptions: {disableNameSuffixHash: true}\n" +
			"configMapGenerator: [{name: g, files: [logo.png]}]\n",
		"apps/kustomized/logo.png":         "png",
		"apps/kustomized/not-a-member.yml": sourceConfigMap("not-a-member"),
	}
}

func fileContents(files map[string]string) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(files))
	for _, p := range sortedKeys(files) {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(files[p])})
	}
	return out
}

// folderApplier is a FolderApplier as its claim observes it (internal/applier, folderApplyDeclaration).
func folderApplier(t *testing.T, dir, ignore, targetNamespace string) Applier {
	t.Helper()
	spec := map[string]any{"path": dir, "prune": true,
		"sourceRef": map[string]any{"kind": "GitRepository", "name": "web", "ignore": ignore}}
	if targetNamespace != "" {
		spec["targetNamespace"] = targetNamespace
	}
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"namespace": "team-a", "name": "web"}, "spec": spec,
	})
	require.NoError(t, err)
	if dir == "" {
		dir = "."
	}
	return Applier{Kind: "Kustomization", Namespace: "team-a", Name: "web", Path: dir, Held: true,
		Declaration: string(raw)}
}

// appliedNames are the names of the ConfigMaps an applier applies, as "namespace/name", sorted.
func appliedNames(g *Graph, a Applier) []string {
	names := map[string]struct{}{}
	for id := range g.ApplyScope(g.Bind(a)).Objects {
		_, name, _ := strings.Cut(id, "|") // "<Kind>|<namespace>|<name>"
		names[strings.ReplaceAll(name, "|", "/")] = struct{}{}
	}
	return sortedKeys(names)
}

// The list of files a request carries holds what the folder is built from, and what the graph draws as applied
// comes from those files and no other.
func TestSourceFiles_AreWhatTheFolderIsBuiltFrom(t *testing.T) {
	for _, tc := range []struct {
		name, dir, ignore string
		change            map[string]string
		files, applied    []string
	}{
		{
			name: "a folder without a kustomization: its manifests, and what the builds below it read", dir: "apps/web",
			files: []string{
				"apps/web/cm.yaml", "apps/web/db/cm.yaml", "apps/web/db/kustomization.yaml", "apps/web/deep/cm.yml",
				"base/cm.yaml", "base/kustomization.yaml",
			},
			applied: []string{"team-a/base", "team-a/db", "team-a/deep", "team-a/web"},
		},
		{
			name: "a folder with a kustomization: what its build reads, an image included", dir: "apps/kustomized",
			files:   []string{"apps/kustomized/kustomization.yaml", "apps/kustomized/logo.png"},
			applied: []string{"team-a/g"},
		},
		{
			name: "the root, with spec.ignore leaving a folder out", dir: "", ignore: "# ours\n/.gitops-api/\n/base/\n/apps/\n",
			change: map[string]string{"cm.yaml": sourceConfigMap("root")},
			files:  []string{"cm.yaml"}, applied: []string{"team-a/root"},
		},
		{
			name: "a folder below that spec.ignore leaves out is not built", dir: "apps/web", ignore: "/apps/web/db/",
			files: []string{"apps/web/cm.yaml", "apps/web/deep/cm.yml"}, applied: []string{"team-a/deep", "team-a/web"},
		},
		{
			name: "the repository's .sourceignore, above the folder and in it, for the folder each is in",
			dir:  "apps/web", change: map[string]string{
				".sourceignore": "/apps/web/db\n", "apps/web/.sourceignore": "/deep/\n/base/\n",
			},
			files: []string{"apps/web/cm.yaml"}, applied: []string{"team-a/web"},
		},
		{
			name: "spec.ignore takes back what a .sourceignore leaves out", dir: "apps/web", ignore: "!/apps/web/deep/",
			change: map[string]string{".sourceignore": "/apps/web/d*\n"},
			files:  []string{"apps/web/cm.yaml", "apps/web/deep/cm.yml"}, applied: []string{"team-a/deep", "team-a/web"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := sourceTree()
			for p, content := range tc.change {
				tree[p] = content
			}
			a := folderApplier(t, tc.dir, tc.ignore, "")
			g := New(fileContents(tree), Options{Appliers: []Applier{a}})
			files, err := g.SourceFiles(tc.dir, tc.ignore)
			require.NoError(t, err)
			assert.Equal(t, tc.files, files)
			if tc.applied != nil {
				assert.Empty(t, g.Bind(a).Unknown, "what it applies is known")
				assert.Equal(t, tc.applied, appliedNames(g, a))
			}

			// A graph built over the files of the request alone applies the same.
			sent := map[string]string{}
			for _, p := range files {
				sent[p] = tree[p]
			}
			alone := New(fileContents(sent), Options{Appliers: []Applier{a}})
			assert.Equal(t, appliedNames(g, a), appliedNames(alone, a))
		})
	}
}

// When a build fails here, every file of the folder that is left is sent: folder-apply may build what the graph cannot,
// and otherwise says why not.
func TestSourceFiles_OfABuildThatFailsAreEveryFileLeft(t *testing.T) {
	tree := sourceTree()
	tree["apps/kustomized/kustomization.yaml"] = "resources: [missing.yaml]\n"
	files, err := New(fileContents(tree), Options{}).SourceFiles("apps/kustomized", "*.yml")
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/kustomized/kustomization.yaml"}, files)

	tree["apps/web/db/kustomization.yaml"] = "resources: [missing.yaml]\n"
	files, err = New(fileContents(tree), Options{}).SourceFiles("apps/web", "")
	require.NoError(t, err)
	assert.Contains(t, files, "apps/web/README.md")
	assert.Contains(t, files, "apps/web/db/unused.yaml")
	assert.NotContains(t, files, "apps/web/.sops.yaml")
	assert.NotContains(t, files, "apps/web/logo.png")
}

// kustomize builds a folder from a file named Kustomization too.
func TestSourceFiles_OfAFileNamedKustomizationAreWhatItsBuildReads(t *testing.T) {
	tree := map[string]string{
		"web/Kustomization": "resources: [cm.yaml]\n", "web/cm.yaml": sourceConfigMap("web"),
		"web/unused.yaml": sourceConfigMap("unused"),
	}
	files, err := New(fileContents(tree), Options{}).SourceFiles("web", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"web/Kustomization", "web/cm.yaml"}, files)
}

// The graph puts the objects of the folder where the FolderApplier's spec.targetNamespace does.
func TestFolderApplier_ATargetNamespaceMovesWhatIsApplied(t *testing.T) {
	a := folderApplier(t, "apps/web", "/apps/web/db/", "shop")
	g := New(fileContents(sourceTree()), Options{Appliers: []Applier{a}})
	assert.Equal(t, []string{"shop/deep", "shop/web"}, appliedNames(g, a))
}

// A change of a .sourceignore, also one above the folder, changes what is drawn as a graph built anew would be.
func TestFolderApplier_AChangedSourceIgnoreIsDrawnAgain(t *testing.T) {
	a := folderApplier(t, "apps/web", "", "")
	opts := Options{Appliers: []Applier{a}}
	before := sourceTree()
	for _, change := range []struct{ path, content string }{
		{".sourceignore", "/apps/web/db/\n"}, {"apps/.sourceignore", "deep/\n"}, {"apps/web/deep/.sourceignore", "*.yml\n"},
	} {
		after := sourceTree()
		after[change.path] = change.content
		was, now := fileContents(before), fileContents(after)
		updated := New(was, opts).Apply(Diff(was, now))
		assert.Empty(t, graphDiff(updated, New(now, opts)), change.path)
		assert.NotEqual(t, appliedNames(New(was, opts), a), appliedNames(updated, a), change.path)
		assert.Empty(t, graphDiff(updated.Apply(Diff(now, was)), New(was, opts)), "%s taken away", change.path)
	}
}

// Only a FolderApplier's declaration names the files to leave out; a Flux source's spec.ignore stays a gap.
func TestDeclaredIgnore(t *testing.T) {
	a := folderApplier(t, "apps/web", "/docs/\n", "")
	assert.Equal(t, "/docs/\n", DeclaredIgnore(a.Declaration))
	assert.Empty(t, DeclaredIgnore(`{"spec":{"sourceRef":{"name":"web"}}}`))
	assert.Empty(t, DeclaredIgnore("no declaration"))
}
