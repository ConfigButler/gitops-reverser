// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// renderedByName builds dir of files and returns its objects by "<kind> <namespace>/<name>".
func renderedByName(t *testing.T, files map[string]string, dir string) map[string]RenderedEvidence {
	t.Helper()
	var tree []manifestedit.FileContent
	for p, c := range files {
		tree = append(tree, manifestedit.FileContent{Path: p, Content: []byte(c)})
	}
	objects, err := NewTreeRenderer(tree, TreeRenderOptions{}).Render(dir)
	require.NoError(t, err)
	out := map[string]RenderedEvidence{}
	for _, o := range objects {
		out[o.Object.GetKind()+" "+o.Object.GetNamespace()+"/"+o.Object.GetName()] = o
	}
	return out
}

// A configurations: file can make an images: entry rewrite metadata/name: kustomize renames the
// ConfigMap site to prod-site, and the renderer says the object may have been renamed, whether the
// configuration is the kustomization's own or a base's, which kustomize merges into the overlay.
// A build that declares none, beside it in the tree, is not marked.
func TestRender_AConfigurationMarksEveryObjectOfTheBuildAsMayBeRenamed(t *testing.T) {
	gen := "configMapGenerator:\n- name: site\n  literals: [a=1]\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	images := "images:\n- name: site\n  newName: prod-site\n"
	files := map[string]string{
		"base/kustomization.yaml":    "configurations: [names.yaml]\n" + gen,
		"base/names.yaml":            "images:\n- path: metadata/name\n  kind: ConfigMap\n",
		"overlay/kustomization.yaml": "resources: [../base]\n" + images,
		"plain/kustomization.yaml":   images + gen,
	}
	got := renderedByName(t, files, "overlay")["ConfigMap /prod-site"]
	assert.True(t, got.NamesConfigured, "kustomize renamed site through the base's configuration")

	got = renderedByName(t, files, "plain")["ConfigMap /site"]
	assert.False(t, got.NamesConfigured, "no configuration: the images: entry keeps the name")
}

// A nameReference configuration that points a Secret's name at ConfigMap metadata/name renames the
// ConfigMap site in namespace a to the hashed name of the Secret site there, and kustomize records
// no transformation on it. The mark is on the object, so the entry that made it is not taken from
// its name: by name alone it would be the hashed entry of namespace b.
func TestRender_ANameReferenceRenamesWithNoTransformationRecorded(t *testing.T) {
	files := map[string]string{
		"app/kustomization.yaml": `configurations: [names.yaml]
configMapGenerator:
- name: site
  namespace: a
  literals: [x=1]
  options: {disableNameSuffixHash: true}
- name: site
  namespace: b
  literals: [x=2]
secretGenerator:
- name: site
  namespace: a
  literals: [s=1]
`,
		"app/names.yaml": "nameReference:\n- kind: Secret\n  fieldSpecs:\n  - kind: ConfigMap\n    path: metadata/name\n",
	}
	var renamed RenderedEvidence
	for key, o := range renderedByName(t, files, "app") {
		if o.Object.GetKind() == "ConfigMap" && o.Object.GetNamespace() == "a" {
			renamed = o
			assert.NotEqual(t, "ConfigMap a/site", key, "kustomize renamed the ConfigMap")
		}
	}
	require.NotNil(t, renamed.Object)
	assert.Empty(t, renamed.TransformedBy, "kustomize records no transformation for the rename")
	assert.True(t, renamed.NamesConfigured)

	candidates := []GeneratorCandidate{
		{Name: "site", Namespace: "a", Creates: true},
		{Name: "site", Namespace: "b", Hashed: true, Creates: true},
	}
	_, proven := GeneratorEntryOf(candidates, renamed)
	assert.False(t, proven, "the name of a renamed object proves no entry")
}
