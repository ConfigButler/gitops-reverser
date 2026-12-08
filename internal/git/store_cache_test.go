// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// storeCacheTree is a folder app whose overlay reads a base outside it, and an unrelated folder.
func storeCacheTree(edit func(map[string]string)) []manifestedit.FileContent {
	tree := map[string]string{
		"app/kustomization.yaml":  "resources: [../base, cm.yaml]\n",
		"app/cm.yaml":             configMapDoc("app", "cm", map[string]string{"color": "blue"}),
		"base/kustomization.yaml": "resources: [shared.yaml]\n",
		"base/shared.yaml":        configMapDoc("app", "shared", nil),
		"other/cm.yaml":           configMapDoc("other", "cm", nil),
	}
	if edit != nil {
		edit(tree)
	}
	files := make([]manifestedit.FileContent, 0, len(tree))
	for p, content := range tree {
		files = append(files, manifestedit.FileContent{Path: p, Content: []byte(content)})
	}
	return files
}

// storeOf is the store a batch of the folder app builds over files, in a view sharing stores.
func storeOf(t *testing.T, stores *storeCache, files []manifestedit.FileContent, mapper typeset.Lookup,
) *manifestanalyzer.ManifestStore {
	t.Helper()
	view := viewOfFiles(files)
	view.stores = stores
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	return folderStore(context.Background(), scoped, mapper, namespacePolicy{})
}

// revisionedLookup is a type mapping that knows no type and says when its answers change.
type revisionedLookup struct{ revision uint64 }

func (l *revisionedLookup) Ready() bool { return true }
func (l *revisionedLookup) ByGVK(schema.GroupVersionKind) (typeset.TypeRecord, bool) {
	return typeset.TypeRecord{}, false
}
func (l *revisionedLookup) Revision() uint64 { return l.revision }

// A batch whose folder reads what it read before takes the store the last batch built: a write in
// another folder leaves it alone. An edit in the folder, in a base it renders, or a new answer from
// the type mapping builds a new one.
func TestFolderStore_KeptWhileTheScopeIsUnchanged(t *testing.T) {
	stores := newStoreCache()
	mapper := &revisionedLookup{revision: 1}
	first := storeOf(t, stores, storeCacheTree(nil), mapper)

	assert.Same(t, first, storeOf(t, stores, storeCacheTree(nil), mapper), "nothing changed")
	elsewhere := storeOf(t, stores, storeCacheTree(func(tree map[string]string) {
		tree["other/cm.yaml"] = configMapDoc("other", "cm", map[string]string{"color": "red"})
	}), mapper)
	assert.Same(t, first, elsewhere, "a write in another folder")

	baseEdit := func(tree map[string]string) {
		tree["base/shared.yaml"] = configMapDoc("app", "shared", map[string]string{"color": "red"})
	}
	inBase := storeOf(t, stores, storeCacheTree(baseEdit), mapper)
	assert.NotSame(t, first, inBase, "an edit in a base the folder renders")

	folderEdit := func(tree map[string]string) {
		baseEdit(tree)
		tree["app/cm.yaml"] = configMapDoc("app", "cm", map[string]string{"color": "red"})
	}
	inFolder := storeOf(t, stores, storeCacheTree(folderEdit), mapper)
	assert.NotSame(t, inBase, inFolder, "an edit in the folder")

	mapper.revision = 2
	assert.NotSame(t, inFolder, storeOf(t, stores, storeCacheTree(folderEdit), mapper),
		"a new answer from the type mapping")
}

// A build that fails stopped reading at its error, so what the store reads is not known: the
// store is built for every batch.
func TestFolderStore_AFailingBuildBuildsEveryTime(t *testing.T) {
	stores := newStoreCache()
	broken := storeCacheTree(func(tree map[string]string) {
		tree["base/kustomization.yaml"] = "resources: [shared.yaml, missing.yaml]\n"
	})
	first := storeOf(t, stores, broken, nil)
	assert.NotSame(t, first, storeOf(t, stores, broken, nil))
}

// A type mapping that cannot say when its answers change is never cached.
func TestFolderStore_AMappingWithoutARevisionBuildsEveryTime(t *testing.T) {
	stores := newStoreCache()
	var mapper typeset.Lookup = typeset.NewRegistry()
	_, revisioned := mapper.(interface{ Revision() uint64 })
	require.True(t, revisioned, "the registry production uses says when its answers change")

	plain := struct{ typeset.Lookup }{mapper}
	first := storeOf(t, stores, storeCacheTree(nil), plain)
	assert.NotSame(t, first, storeOf(t, stores, storeCacheTree(nil), plain))
}

// storeOfFolder is the store a batch of the folder at base builds over files with the GitTarget's
// spec.ignoredFiles, in a view sharing stores, and whether the folder is refused.
func storeOfFolder(t *testing.T, stores *storeCache, files []manifestedit.FileContent, base string,
	ignored []string,
) (*manifestanalyzer.ManifestStore, bool) {
	t.Helper()
	view := viewOfFiles(files)
	view.stores = stores
	scoped, err := scanRenderScope(view, base, ignored)
	require.NoError(t, err)
	store := folderStore(context.Background(), scoped, nil, namespacePolicy{})
	return store, !manifestanalyzer.AcceptStructureOnly(store).Accepted
}

// A folder refused for YAML that holds no object is accepted once spec.ignoredFiles names the file:
// the patterns are part of what the store is built from, so the cached refusal is not handed back.
// The pattern also reaches the shadow check the store carries.
func TestFolderStore_AChangedIgnoreListBuildsANewStore(t *testing.T) {
	stores := newStoreCache()
	files := []manifestedit.FileContent{
		{Path: "app/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
		{Path: "app/notes.yaml", Content: []byte("just: data\n")},
	}
	_, refused := storeOfFolder(t, stores, files, "app", nil)
	require.True(t, refused, "notes.yaml holds no object")

	store, refused := storeOfFolder(t, stores, files, "app", []string{"notes.yaml"})
	assert.False(t, refused, "the folder is accepted once the file is ignored")
	assert.Equal(t, "notes.yaml", store.Ignore.MatchingPattern("notes.yaml", false))
}

// A Chart.yaml added above a folder makes the folder part of a chart, which is refused, even when the
// folder's own files did not change and its store was cached.
func TestFolderStore_AChartAddedAboveTheFolderRefusesIt(t *testing.T) {
	stores := newStoreCache()
	files := []manifestedit.FileContent{
		{Path: "chart/templates/cm.yaml", Content: []byte(configMapDoc("app", "cm", nil))},
	}
	_, refused := storeOfFolder(t, stores, files, "chart/templates", nil)
	require.False(t, refused, "no chart yet")

	files = append(files, manifestedit.FileContent{
		Path: "chart/Chart.yaml", Content: []byte("apiVersion: v2\nname: shop\nversion: 0.1.0\n"),
	})
	_, refused = storeOfFolder(t, stores, files, "chart/templates", nil)
	assert.True(t, refused, "the folder is inside a chart now")
}

// chartReadTree is a folder whose kustomization lists a static template of a chart in the folder: a
// chart's file is never managed, so the scan holds only what it reports about it, but the build
// reads the file's bytes.
func chartReadTree(namespace string) []manifestedit.FileContent {
	return []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [chart/templates/cm.yaml]\n")},
		{Path: "app/chart/Chart.yaml", Content: []byte("apiVersion: v2\nname: shop\nversion: 0.1.0\n")},
		{Path: "app/chart/templates/cm.yaml", Content: []byte(configMapDoc(namespace, "cm", nil))},
	}
}

// A build reads a chart's static template: an edit of that file changes what the folder renders, so
// the folder gets a new store, not the cached render of the old bytes.
func TestFolderStore_AnEditOfAChartFileABuildReadsBuildsANewStore(t *testing.T) {
	stores := newStoreCache()
	mapper := &revisionedLookup{revision: 1}
	before := storeOfFolderWith(t, stores, chartReadTree("app"), mapper)
	after := storeOfFolderWith(t, stores, chartReadTree("other"), mapper)
	assert.NotSame(t, before, after, "the build reads the edited file")
}

// Every file the folder's builds read is part of the key: changing the bytes of any one of them, in
// the folder or outside it, chart files included, builds a new store. A build input the key leaves
// out would hand the folder the render of bytes it no longer has.
func TestFolderStore_EveryFileABuildReadsIsInTheKey(t *testing.T) {
	trees := map[string][]manifestedit.FileContent{
		"a chart file in the folder": chartReadTree("app"),
		"a base outside the folder":  storeCacheTree(nil),
	}
	for name, files := range trees {
		t.Run(name, func(t *testing.T) {
			view := viewOfFiles(files)
			scoped, err := scanRenderScope(view, "app", nil)
			require.NoError(t, err)
			spec, err := view.scanSubtree("app", nil)
			require.NoError(t, err)
			reads := view.readScope("app", spec.YAMLFiles)
			require.NotEmpty(t, reads.all, "the builds read files")
			for _, read := range reads.all {
				edited := make([]manifestedit.FileContent, 0, len(files))
				for _, f := range files {
					if f.Path == read {
						f.Content = append(append([]byte(nil), f.Content...), []byte("# edited\n")...)
					}
					edited = append(edited, f)
				}
				editedScope, err := scanRenderScope(viewOfFiles(edited), "app", nil)
				require.NoError(t, err)
				assert.NotEqual(t, scoped.storeKey, editedScope.storeKey, "an edit of %s, which a build reads", read)
			}
		})
	}
}

// storeOfFolderWith is the store a batch of the folder app builds over files with mapper, in a view
// sharing stores.
func storeOfFolderWith(t *testing.T, stores *storeCache, files []manifestedit.FileContent, mapper typeset.Lookup,
) *manifestanalyzer.ManifestStore {
	t.Helper()
	view := viewOfFiles(files)
	view.stores = stores
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	return folderStore(context.Background(), scoped, mapper, namespacePolicy{})
}

// A file a configMapGenerator of the folder reads is a generator input, which no pattern ignores,
// unless a build also lists it as a resource: then it keeps that role, the spec.ignoredFiles entry
// excludes it, and the folder's build reads an ignored file. When the build outside the folder stops
// listing it, nothing the folder holds or its builds read changed, and the scan is the same, but the
// file is an input again and the folder is accepted: the inputs are part of what the store is built
// from, so the cached refusal is not handed back.
func TestFolderStore_AnInputTakenBackFromAResourceBuildsANewStore(t *testing.T) {
	stores := newStoreCache()
	files := func(external string) []manifestedit.FileContent {
		return []manifestedit.FileContent{
			{Path: "app/kustomization.yaml", Content: []byte("configMapGenerator:\n- name: settings\n" +
				"  files: [settings.yaml]\ngeneratorOptions:\n  disableNameSuffixHash: true\n")},
			{Path: "app/settings.yaml", Content: []byte("color: blue\n")},
			{Path: "elsewhere/kustomization.yaml", Content: []byte(external)},
		}
	}
	ignored := []string{"settings.yaml"}
	_, refused := storeOfFolder(t, stores, files("resources: [../app/settings.yaml]\n"), "app", ignored)
	require.True(t, refused, "a build lists settings.yaml as a resource, so the entry excludes it")

	_, refused = storeOfFolder(t, stores, files("resources: []\n"), "app", ignored)
	assert.False(t, refused, "settings.yaml is only the generator's input now")
}
