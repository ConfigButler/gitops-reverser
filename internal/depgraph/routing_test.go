// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

func TestCrossObjectFeatures(t *testing.T) {
	for _, c := range []struct {
		name, kustomization string
		want                []string
	}{
		{"per-object only", "resources: [a.yaml]\nnamespace: x\nnamePrefix: p-\nimages: []\npatches: []\n", nil},
		{"merging generator", "configMapGenerator:\n- name: a\n  behavior: merge\n", nil},
		{"replacements", "resources: [a.yaml]\nreplacements: []\n", []string{"replacements"}},
		{"plugins and vars", "transformers: [t.yaml]\nvars: []\n", []string{"transformers", "vars"}},
		{"unknown field", "somethingNew: true\n", []string{"somethingNew"}},
		{"unparseable", ":\n- [", []string{"unparseable kustomization"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, crossObjectFeatures([]byte(coverageKustomization+c.kustomization)))
		})
	}
}

func TestStaticDir(t *testing.T) {
	assert.Equal(t, "apps", staticDir("apps/*"))
	assert.Equal(t, "deployments", staticDir("deployments/**/*.yaml"))
	assert.Equal(t, "apps", staticDir("apps/frontend"))
	assert.Equal(t, ".", staticDir("*"))
	assert.Equal(t, "clusters/a", staticDir("clusters/a/{x,y}/config.json"))
}

// targetTree is two GitTarget folders of plain files.
func targetTree(extra map[string]string) []manifestedit.FileContent {
	tree := map[string]string{
		"teams/a/settings.yaml": coverageConfigMap("settings", "team-a", "blue"),
		"teams/b/settings.yaml": coverageConfigMap("settings", "team-b", "blue"),
	}
	for p, s := range extra {
		tree[p] = s
	}
	return coverageFiles(tree)
}

func reach(g *Graph, changed []string) []string {
	set := map[string]struct{}{}
	for _, n := range changed {
		set[n] = struct{}{}
		for _, d := range g.Dependents(n) {
			set[d] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// A GitTarget is reached by what changes how the writer reads its folder: its root .gittargetignore,
// and a kustomization coming or going under it. A plain file coming, and a value change of a
// document, are not such changes, so two windows that each add a file, or edit a document, of one
// folder stay apart.
func TestTargets(t *testing.T) {
	opts := Options{Targets: []Target{{Name: "a", Path: "teams/a"}, {Name: "b", Path: "teams/b"}}}
	before := targetTree(nil)
	g := New(before, opts)
	assert.Empty(t, g.Gaps(), "every file is under a target")

	for _, c := range []struct {
		name  string
		after []manifestedit.FileContent
		want  []string
	}{
		{"ignore file added", targetTree(map[string]string{"teams/a/.gittargetignore": "settings.yaml\n"}),
			[]string{"target:a"}},
		{"new file in b", targetTree(map[string]string{"teams/b/extra.yaml": coverageConfigMap("x", "team-b", "red")}),
			nil},
		{"kustomization added in b", targetTree(map[string]string{"teams/b/kustomization.yaml": coverageKustomization +
			"resources: [settings.yaml]\n"}), []string{"target:b"}},
		{"value change in a", coverageFiles(map[string]string{
			"teams/a/settings.yaml": coverageConfigMap("settings", "team-a", "green"),
			"teams/b/settings.yaml": coverageConfigMap("settings", "team-b", "blue"),
		}), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var targets []string
			reached, _ := Reach(changedNodes(before, c.after), g, New(c.after, opts))
			for _, n := range reached {
				if strings.HasPrefix(n, string(KindTarget)+":") {
					targets = append(targets, n)
				}
			}
			assert.Equal(t, c.want, targets)
		})
	}
}

// A file no build, deployer or GitTarget reads is a gap at the file and at its documents, so a
// change to it reaches a gap and its caller falls back to a full check.
func TestUnconsumedFileIsAGap(t *testing.T) {
	before := targetTree(nil)
	g := New(before, Options{Targets: []Target{{Name: "a", Path: "teams/a"}}})
	doc := "doc:teams/b/settings.yaml#ConfigMap/team-b/settings"
	gaps := g.GapsReached([]string{doc})
	require.Len(t, gaps, 1)
	assert.Contains(t, gaps[0].Reason, "teams/b/settings.yaml: no build, deployer or GitTarget")
	assert.Empty(t, g.GapsReached([]string{"doc:teams/a/settings.yaml#ConfigMap/team-a/settings"}))
}

// A new file under a Flux Kustomization's path without a kustomization.yaml is applied by it.
func TestFluxGeneratedPathDiscovery(t *testing.T) {
	g := depGraphOf(t, "3-expanded/flux-helmrelease")
	before := mustTree(t, "3-expanded/flux-helmrelease")
	after := append(append([]manifestedit.FileContent(nil), before...), manifestedit.FileContent{
		Path: "infrastructure/controllers/new/extra.yaml", Content: []byte(coverageConfigMap("x", "y", "z")),
	})
	deployer := nodeEndingWith(
		t,
		g,
		KindDeployer,
		"Kustomization.kustomize.toolkit.fluxcd.io/flux-system/infra-controllers",
	)
	assert.Contains(t, reach(g, changedNodes(before, after)), deployer)
}

// A new directory matching an ApplicationSet's directories generator creates an Application.
func TestDirectoryGeneratorNewDirectory(t *testing.T) {
	g := depGraphOf(t, "3-expanded/argocd-applicationset-directories")
	before := mustTree(t, "3-expanded/argocd-applicationset-directories")
	after := append(append([]manifestedit.FileContent(nil), before...), manifestedit.FileContent{
		Path: "apps/newapp/deployment.yaml", Content: []byte(coverageConfigMap("x", "y", "z")),
	})
	assert.Contains(t, reach(g, changedNodes(before, after)),
		"expanded:bootstrap/applicationset.yaml#ApplicationSet.argoproj.io/argocd/apps")
}

// When the dyed render cannot settle which candidate an object came from, every candidate is
// linked, never one guess.
func TestOriginFallbackLinksEveryCandidate(t *testing.T) {
	files := coverageFiles(map[string]string{
		"app/kustomization.yaml": coverageKustomization + "resources: [all.yaml]\n",
		"app/all.yaml": coverageConfigMap("settings", "alpha", "blue") + "---\n" +
			coverageConfigMap("settings", "beta", "blue"),
	})
	bl := &builder{
		s:        New(files, Options{}).st,
		g:        newDrawing(),
		renderer: manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{}),
	}
	objects, err := bl.renderer.Render("app")
	require.NoError(t, err)
	// Trace in a directory that does not build: the dye cannot settle anything.
	got := bl.origins("missing", objects)
	for _, o := range got {
		assert.Equal(t, "origin (ambiguous: every candidate)", o.evidence)
		assert.Len(t, o.docs, 2)
	}
}

func mustTree(t *testing.T, fixture string) []manifestedit.FileContent {
	t.Helper()
	files, err := ReadTreeFiles(os.DirFS(filepath.Join("..", "..", "test", "fixtures", "gitops-layouts", fixture)))
	require.NoError(t, err)
	return files
}
