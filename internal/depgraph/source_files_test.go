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
func folderApplier(t *testing.T, dir string) Applier {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"namespace": "team-a", "name": "web"},
		"spec": map[string]any{"path": dir, "prune": true,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": "web", "ignore": ""}},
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
		name, dir      string
		files, applied []string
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := sourceTree()
			a := folderApplier(t, tc.dir)
			g := New(fileContents(tree), Options{Appliers: []Applier{a}})
			files := g.SourceFiles(tc.dir)
			assert.Equal(t, tc.files, files)
			assert.Empty(t, g.Bind(a).Unknown, "what it applies is known")
			assert.Equal(t, tc.applied, appliedNames(g, a))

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
	files := New(fileContents(tree), Options{}).SourceFiles("apps/kustomized")
	assert.Equal(t, []string{"apps/kustomized/kustomization.yaml", "apps/kustomized/not-a-member.yml"}, files)

	tree["apps/web/db/kustomization.yaml"] = "resources: [missing.yaml]\n"
	files = New(fileContents(tree), Options{}).SourceFiles("apps/web")
	assert.Contains(t, files, "apps/web/README.md")
	assert.Contains(t, files, "apps/web/db/unused.yaml")
	assert.NotContains(t, files, "apps/web/.sops.yaml")
	assert.NotContains(t, files, "apps/web/logo.png")
}

// The graph cannot build with a patch SOPS encrypted as a whole: it cannot read which object it is for. folder-apply
// decrypts it first, and then needs what the rest of the build reads too. A kustomization that names the files says
// which those are: a base beside the folder, an image, which is left out by default, and the patches after that one.
func TestSourceFiles_OfABuildThatStopsAtAnEncryptedPatchHoldWhatComesAfterIt(t *testing.T) {
	const encrypted = "kind: ENC[AES256_GCM,data:a]\nmetadata: {name: 'ENC[AES256_GCM,data:b]'}\nsops: {version: 3.9.0}\n"
	tree := map[string]string{
		"apps/kustomization.yaml":        "resources: [secret, ../base]\ncomponents: [../logo]\n",
		"apps/secret/kustomization.yaml": "resources: [cm.yaml]\npatches: [{path: first.yaml}, {path: ../../patches/second.yaml}]\n",
		"apps/secret/cm.yaml":            sourceConfigMap("secret"),
		"apps/secret/first.yaml":         encrypted,
		"patches/second.yaml":            sourceConfigMap("secret"),
		"patches/unused.yaml":            sourceConfigMap("unused"),
		"base/kustomization.yaml":        "resources: [cm.yaml, deeper]\n",
		"base/cm.yaml":                   sourceConfigMap("base"),
		"base/unused.yaml":               sourceConfigMap("unused"),
		"base/deeper/kustomization.yaml": "resources: [cm.yaml]\n",
		"base/deeper/cm.yaml":            sourceConfigMap("deeper"),
		"logo/kustomization.yaml":        "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\nconfigMapGenerator: [{name: logo, files: [logo.png]}]\n",
		"logo/logo.png":                  "png",
		"other-team/kustomization.yaml":  "resources: [cm.yaml]\n",
		"other-team/cm.yaml":             sourceConfigMap("other-team"),
	}
	g := New(fileContents(tree), Options{})
	require.ErrorContains(t, g.Render("apps").Err, "ENC[", "the build stops at the patch")
	assert.Equal(t, []string{
		"apps/kustomization.yaml", "apps/secret/cm.yaml", "apps/secret/first.yaml", "apps/secret/kustomization.yaml",
		"base/cm.yaml", "base/deeper/cm.yaml", "base/deeper/kustomization.yaml", "base/kustomization.yaml",
		"logo/kustomization.yaml", "logo/logo.png", "patches/second.yaml",
	}, g.SourceFiles("apps"))
}

// What a generator or a transformer is configured with is in a file of its own, or in the kustomization, and names
// more files. Once an encrypted patch has stopped the build, those are sent too, wherever the patch is. The build of
// the same tree with the patch decrypted says which they are.
func TestSourceFiles_OfABuildThatStopsAtAnEncryptedPatchHoldWhatAGeneratorReads(t *testing.T) {
	const (
		patches   = "patches: [{path: patch.yaml}]\n"
		encrypted = "kind: ENC[AES256_GCM,data:a]\nmetadata: {name: 'ENC[AES256_GCM,data:b]'}\nsops: {version: 3.9.0}\n"
		logo      = "apiVersion: builtin\nkind: ConfigMapGenerator\nmetadata: {name: logo}\n" +
			"files: [logo.png, page=../shared/page.html]\nenvs: [web.env]\n"
		patcher = "apiVersion: builtin\nkind: PatchTransformer\nmetadata: {name: p}\npath: ../shared/by-transformer.yaml\n"
	)
	inline := func(config string) string {
		return "- |\n  " + strings.ReplaceAll(strings.TrimSpace(config), "\n", "\n  ") + "\n"
	}
	for name, change := range map[string]map[string]string{
		"a base after the one with the patch": {
			"apps/kustomization.yaml": "resources: [../secret, ../web]\n",
			"web/kustomization.yaml":  "generators: [gen.yaml]\n", "web/gen.yaml": logo,
		},
		"the kustomization that includes the one with the patch": {
			"apps/kustomization.yaml": "resources: [../web]\n",
			"web/kustomization.yaml":  "resources: [../secret]\ngenerators: [conf/gen.yaml]\n", "web/conf/gen.yaml": logo,
		},
		"a configuration in the kustomization itself": {
			"apps/kustomization.yaml": "resources: [../secret, ../web]\n",
			"web/kustomization.yaml":  "generators:\n" + inline(logo),
		},
		"a transformer": {
			"apps/kustomization.yaml": "resources: [../secret, ../web]\n",
			"web/kustomization.yaml":  "resources: [cm.yaml]\ntransformers: [transform.yaml]\n",
			"web/cm.yaml":             sourceConfigMap("web"), "web/transform.yaml": patcher,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tree := map[string]string{
				"secret/kustomization.yaml":  "resources: [cm.yaml]\n" + patches,
				"secret/cm.yaml":             sourceConfigMap("secret"),
				"web/logo.png":               "png",
				"web/web.env":                "a=b\n",
				"web/unused.txt":             "unused",
				"shared/page.html":           "<p>",
				"shared/unused.yaml":         sourceConfigMap("unused"),
				"shared/by-transformer.yaml": sourceConfigMap("web") + "data: {a: b}\n",
			}
			for p, content := range change {
				tree[p] = content
			}
			tree["secret/patch.yaml"] = sourceConfigMap("secret") + "data: {a: b}\n"
			decrypted := New(fileContents(tree), Options{}).Render("apps")
			require.NoError(t, decrypted.Err)
			want := map[string]struct{}{}
			for _, f := range decrypted.Reads.Files {
				want[f] = struct{}{}
			}

			tree["secret/patch.yaml"] = encrypted
			g := New(fileContents(tree), Options{})
			require.Error(t, g.Render("apps").Err)
			assert.Equal(t, sortedKeys(want), g.SourceFiles("apps"))
		})
	}
}

// Two kustomizations that include each other fail the build, and the list of their files ends.
func TestSourceFiles_OfABuildThatIncludesItselfEnd(t *testing.T) {
	tree := map[string]string{
		"a/kustomization.yaml": "resources: [../b, cm.yaml]\n", "a/cm.yaml": sourceConfigMap("a"),
		"b/kustomization.yaml": "resources: [../a, cm.yaml]\n", "b/cm.yaml": sourceConfigMap("b"),
	}
	assert.Equal(t, []string{"a/cm.yaml", "a/kustomization.yaml", "b/cm.yaml", "b/kustomization.yaml"},
		New(fileContents(tree), Options{}).SourceFiles("a"))
}

// kustomize builds a folder from a file named Kustomization too.
func TestSourceFiles_OfAFileNamedKustomizationAreWhatItsBuildReads(t *testing.T) {
	tree := map[string]string{
		"web/Kustomization": "resources: [cm.yaml]\n", "web/cm.yaml": sourceConfigMap("web"),
		"web/unused.yaml": sourceConfigMap("unused"),
	}
	assert.Equal(t, []string{"web/Kustomization", "web/cm.yaml"}, New(fileContents(tree), Options{}).SourceFiles("web"))
}
