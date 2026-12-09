// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A checkout on disk is read as the tree a commit holds: its regular files by slash path, without
// the .git directory or a symlink, which no commit tree of the graph holds either.
func TestReadDir_ReadsACheckoutAsATree(t *testing.T) {
	dir := t.TempDir()
	for p, content := range map[string]string{
		"apps/shop/cm.yaml": "kind: ConfigMap\n",
		".git/HEAD":         "ref: refs/heads/main\n",
		"README.md":         "x\n",
	} {
		full := filepath.Join(dir, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	require.NoError(t, os.Symlink("cm.yaml", filepath.Join(dir, "apps", "shop", "link.yaml")))

	files, err := ReadDir(dir)
	require.NoError(t, err)
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	assert.Equal(t, []string{"README.md", "apps/shop/cm.yaml"}, paths)

	empty, err := ReadDir(t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, empty, "an empty tree is a tree")
	_, err = ReadDir(filepath.Join(dir, "missing"))
	require.Error(t, err)
}

// The queries a tool asks about one folder: the builds the writer makes of it, the deployers that
// apply it with the object each runs, and the nodes of what it renders from which document.
func TestFolderQueries_BuildsDeployersAndNodes(t *testing.T) {
	g := New(coverageFiles(map[string]string{
		"apps/shop/kustomization.yaml": coverageKustomization + "namespace: team-a\nresources: [cm.yaml]\n",
		"apps/shop/cm.yaml":            coverageConfigMap("settings", "", "blue"),
		"clusters/prod/sync.yaml": "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n" +
			"  name: flux-system\n  namespace: flux-system\nspec:\n  url: " + measureSelfURL + "\n---\n" +
			fluxKustomizationYAML("shop", "./apps/shop", "team-b"),
	}), Options{SelfURLs: []string{measureSelfURL}, Targets: []Target{{Name: "shop", Path: "apps/shop"}}})

	assert.Equal(t, []string{"apps/shop"}, g.TargetBuilds("apps/shop/"))
	objects := g.Render("apps/shop").Objects
	require.Len(t, objects, 1)
	rendered := RenderedNode("apps/shop", objects[0].Object)
	assert.Equal(t, []string{rendered}, g.TargetBuildObjects("apps/shop"))

	doc := &unstructured.Unstructured{}
	doc.SetAPIVersion("v1")
	doc.SetKind("ConfigMap")
	doc.SetName("settings")
	assert.Contains(t, g.Sources(rendered, EdgeProduces), DocumentNode("apps/shop/cm.yaml", doc, 0))

	deployers := g.DeployersApplying("apps/shop")
	require.Len(t, deployers, 1)
	obj := g.DeployerObject(deployers[0])
	require.NotNil(t, obj)
	assert.Equal(t, "Kustomization", obj.GetKind())
	targetNamespace, _, _ := unstructured.NestedString(obj.Object, "spec", "targetNamespace")
	assert.Equal(t, "team-b", targetNamespace)
	assert.Nil(t, g.DeployerObject(rendered), "not a deployer")
	assert.Empty(t, g.DeployersApplying("clusters"), "declaring a deployer is not applying the folder")
}
