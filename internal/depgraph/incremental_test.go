// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// The graph is drawn by pieces and kept in persistent maps (drawing.go, pmap.go): an update shares
// what it leaves alone with the graph before. These tests hold what that sharing must not break.

// A map an update started from keeps every key and value it had, however many updates follow.
func TestPmap_EveryVersionKeepsWhatItHeld(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	type version struct {
		m    pmap[int]
		want map[string]int
	}
	var m pmap[int]
	want := map[string]int{}
	var versions []version
	for i := range 20000 {
		k := fmt.Sprintf("k%d", r.Intn(3000))
		if r.Intn(3) == 0 {
			m = m.del(k)
			delete(want, k)
		} else {
			m = m.set(k, i)
			want[k] = i
		}
		if i%500 == 0 {
			kept := make(map[string]int, len(want))
			for k, v := range want {
				kept[k] = v
			}
			versions = append(versions, version{m, kept})
		}
	}
	for i, v := range versions {
		require.Equal(t, len(v.want), v.m.len(), "version %d", i)
		got := map[string]int{}
		v.m.each(func(k string, val int) { got[k] = val })
		require.Equal(t, v.want, got, "version %d", i)
		for k, val := range v.want {
			at, ok := v.m.get(k)
			require.True(t, ok, "version %d: %s", i, k)
			require.Equal(t, val, at, "version %d: %s", i, k)
		}
	}
}

// Other options draw again only what the options decide, and give the graph New builds under them:
// a GitTarget added or moved, and the URLs that address the tree.
func TestWithOptions_IsTheGraphNewBuildsUnderThem(t *testing.T) {
	files := coverageFiles(queryTree())
	before := queryOptions()
	g := New(files, before)
	snapshot := graphDiff(g, New(files, before))
	require.Empty(t, snapshot)

	moved := queryOptions()
	moved.Targets = append(moved.Targets[:0:0], Target{Name: "web", Path: "apps/web/production"},
		Target{Name: "everything", Path: "."})
	unbound := queryOptions()
	unbound.SelfURLs = nil
	observed := queryOptions()
	observed.Appliers = []Applier{
		{Kind: "Kustomization", Namespace: "flux-system", Name: "api", Path: "./apps/api", Held: true},
		{Kind: "Kustomization", Namespace: "flux-system", Name: "by-hand"},
	}
	observedElsewhere := queryOptions()
	observedElsewhere.SelfURLs = nil
	observedElsewhere.Appliers = observed.Appliers
	undeclared := queryOptions()
	undeclared.Appliers = []Applier{
		observedKustomization(t, "by-hand", "./apps/web", ""), observedKustomization(t, "by-hand", "./apps/web", "x"),
		observedKustomization(t, "api", "./apps/api", "declared-in-the-tree"),
	}
	for name, opts := range map[string]Options{
		"targets": moved, "self URLs": unbound, "observed appliers": observed,
		"observed appliers without self URLs": observedElsewhere, "undeclared appliers": undeclared,
	} {
		t.Run(name, func(t *testing.T) {
			after := g.WithOptions(opts)
			assert.Empty(t, graphDiff(after, New(files, opts)))
			assert.Zero(t, after.Work().FilesParsed, "no file is parsed again")
			assert.Empty(t, graphDiff(g, New(files, before)), "the graph before is as it was")
		})
	}
	assert.Same(t, g, g.WithOptions(queryOptions()), "the same options change nothing")
	assert.Empty(t, graphDiff(g.WithOptions(observed).WithOptions(before), New(files, before)),
		"an applier no longer observed binds nothing")
	assert.Empty(t, graphDiff(g.WithOptions(undeclared).WithOptions(before), New(files, before)),
		"an applier drawn from its cluster leaves with the observation")
	assert.Empty(t, graphDiff(g.WithOptions(undeclared).WithOptions(observed), New(files, observed)))
}

// observedKustomization is a held Flux Kustomization as a claim read it on its cluster.
func observedKustomization(t *testing.T, name, path, targetNamespace string) Applier {
	t.Helper()
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(queryDeployer(name, path, "")), &obj.Object))
	if targetNamespace != "" {
		require.NoError(t, unstructured.SetNestedField(obj.Object, targetNamespace, "spec", "targetNamespace"))
	}
	return Applier{Kind: "Kustomization", Namespace: "flux-system", Name: name, Path: path,
		Declaration: DeclarationOf(obj), Held: true}
}

// A graph is read on other goroutines (the GUI queries) while the worker builds the next one from
// it. The reads see the graph as it was, and so does every later read.
func TestApply_ReadingWhileTheNextGraphIsBuilt(t *testing.T) {
	tree := queryTree()
	files := coverageFiles(tree)
	g := New(files, queryOptions())
	want := New(files, queryOptions())

	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				Reach([]string{"doc:apps/web/base/config.yaml#ConfigMap/web-config"}, g)
				g.ReadScope("staging")
				g.RenderRootsReading("apps/web/base/config.yaml")
				_ = g.Edges()
			}
		}()
	}
	for i := range 20 {
		next := g.Apply([]FileChange{{
			Path:    "apps/web/base/config.yaml",
			Content: []byte(coverageConfigMap("web-config", "", fmt.Sprintf("color-%d", i))),
		}})
		require.NotSame(t, g, next)
	}
	close(stop)
	readers.Wait()
	assert.Empty(t, graphDiff(g, want), "the graph the updates started from changed")
}

// A caller over a Git object store names each file's blob instead of carrying its content. The
// graph reads only the files a change adds or edits, a blob the file already holds is no change,
// and a blob it cannot read is a gap at the file, until a change naming it again reads it.
func TestApply_ChangesThatNameABlob(t *testing.T) {
	tree := queryTree()
	store := map[string][]byte{}
	var read []string
	opts := queryOptions()
	opts.Read = func(blob string, _ int64) ([]byte, error) {
		read = append(read, blob)
		content, ok := store[blob]
		if !ok {
			return nil, fmt.Errorf("blob %s is not in the store", blob)
		}
		return content, nil
	}
	var changes []FileChange
	for _, p := range sortedKeys(tree) {
		store["blob-"+p] = []byte(tree[p])
		changes = append(changes, FileChange{Path: p, Blob: "blob-" + p})
	}
	g := Empty(opts).Apply(changes)
	assert.Empty(t, graphDiff(g, New(coverageFiles(tree), queryOptions())))
	assert.Len(t, read, len(tree), "every file read once")

	read = nil
	assert.Same(
		t,
		g,
		g.Apply([]FileChange{{Path: "apps/web/base/config.yaml", Blob: "blob-apps/web/base/config.yaml"}}),
		"the blob the file holds is no change",
	)
	assert.Empty(t, read)

	edited := coverageConfigMap("web-config", "", "green")
	store["blob-edited"] = []byte(edited)
	after := g.Apply([]FileChange{{Path: "apps/web/base/config.yaml", Blob: "blob-edited"}})
	tree["apps/web/base/config.yaml"] = edited
	assert.Empty(t, graphDiff(after, New(coverageFiles(tree), queryOptions())))
	assert.Equal(t, []string{"blob-edited"}, read, "only the edited file is read")

	retry := []FileChange{{Path: "apps/api/extra.yaml", Blob: "blob-missing"}}
	missing := after.Apply(retry)
	unreadGap := Gap{Node: "file:apps/api/extra.yaml",
		Reason: "apps/api/extra.yaml: its content could not be read: blob blob-missing is not in the store"}
	assert.Contains(t, missing.GapsReached([]string{"file:apps/api/extra.yaml"}), unreadGap)

	read = nil
	still := missing.Apply(retry)
	assert.Equal(t, []string{"blob-missing"}, read, "a blob that could not be read is read again")
	assert.Contains(t, still.GapsReached([]string{"file:apps/api/extra.yaml"}), unreadGap)

	extra := coverageConfigMap("api-extra", "", "red")
	store["blob-missing"] = []byte(extra)
	recovered := still.Apply(retry)
	tree["apps/api/extra.yaml"] = extra
	assert.Empty(t, graphDiff(recovered, New(coverageFiles(tree), queryOptions())),
		"once the blob reads, the graph is the one New builds over its content")
}

// ChangedNodes reads a change that names only a blob as Apply does: an edit of one document of a
// file holding two names that document, not the file and its other document. A blob it cannot
// read leaves nothing to compare, so the file and both documents change.
func TestChangedNodes_ChangesThatNameABlob(t *testing.T) {
	tree := queryTree()
	const apps = "clusters/staging/apps.yaml"
	edited := queryDeployer("web-staging", "./apps/web/staging", "") + "---\n" +
		queryDeployer("api", "./apps/api", "      region: eu\n")
	opts := queryOptions()
	opts.Read = func(blob string, _ int64) ([]byte, error) {
		if blob != "blob-edited" {
			return nil, fmt.Errorf("blob %s is not in the store", blob)
		}
		return []byte(edited), nil
	}
	g := New(coverageFiles(tree), opts)

	byContent := g.ChangedNodes([]FileChange{{Path: apps, Content: []byte(edited)}})
	assert.Equal(t, byContent, g.ChangedNodes([]FileChange{{Path: apps, Blob: "blob-edited"}}))
	assert.NotContains(t, byContent, "file:"+apps, "the documents changed, not the file")
	var docs []string
	for _, id := range byContent {
		if strings.HasPrefix(id, "doc:"+apps+"#") {
			docs = append(docs, id)
		}
	}
	require.Len(t, docs, 1, "only the api deployer changed")
	assert.Contains(t, docs[0], "/api")

	unread := g.ChangedNodes([]FileChange{{Path: apps, Blob: "blob-missing"}})
	assert.Contains(t, unread, "file:"+apps)
	assert.Subset(t, unread, byContent)
	for _, id := range g.ChangedNodes([]FileChange{{Path: apps, Removed: true}}) {
		if strings.HasPrefix(id, "doc:") {
			assert.Contains(t, unread, id, "every document the file held")
		}
	}
}

// The reader is an option like the others: a graph given one by WithOptions reads the blobs of the
// changes that follow, and is otherwise the graph it was.
func TestWithOptions_ANewReader(t *testing.T) {
	tree := queryTree()
	opts := queryOptions()
	opts.Read = func(blob string, _ int64) ([]byte, error) {
		return []byte(tree[strings.TrimPrefix(blob, "blob-")]), nil
	}
	var changes []FileChange
	for _, p := range sortedKeys(tree) {
		changes = append(changes, FileChange{Path: p, Blob: "blob-" + p})
	}
	unread := queryOptions()
	g := Empty(unread).WithOptions(opts).Apply(changes)
	assert.Empty(t, graphDiff(g, New(coverageFiles(tree), unread)))

	half := New(coverageFiles(tree), unread)
	withReader := half.WithOptions(opts)
	assert.Zero(t, withReader.Work(), "a new reader draws nothing")
	assert.Empty(t, graphDiff(withReader, half))
	tree["apps/web/base/config.yaml"] = coverageConfigMap("web-config", "", "green")
	edited := withReader.Apply(
		[]FileChange{{Path: "apps/web/base/config.yaml", Blob: "blob-apps/web/base/config.yaml"}},
	)
	assert.Empty(t, graphDiff(edited, New(coverageFiles(tree), unread)))
	assert.Empty(t, graphDiff(half.Apply([]FileChange{{Path: "apps/web/base/config.yaml",
		Content: []byte(tree["apps/web/base/config.yaml"])}}), edited),
		"the graph WithOptions started from still updates")
}

// A piece that applies an object is taken over when its transform's signature is the same, so every
// setting of the transform must enter the signature: a field added to transform must be added to
// transform.signature, and counted here.
func TestTransformSignatureCoversEveryField(t *testing.T) {
	assert.Equal(t, 15, reflect.TypeOf(transform{}).NumField(),
		"a field was added to transform: add it to transform.signature, then count it here")
	base := transform{field: "spec.path"}
	for name, changed := range map[string]transform{
		"namespace": {field: "spec.path", namespace: "ns"}, "fillOnly": {field: "spec.path", fillOnly: true},
		"vars":   {field: "spec.path", vars: map[string]string{"a": "b"}},
		"source": {field: "spec.path", source: "doc:x"}, "params": {field: "spec.path", params: "p"},
		"childSpecUnknown": {field: "spec.path", childSpecUnknown: "spec.patches"},
	} {
		assert.NotEqual(t, base.signature(), changed.signature(), name)
	}
}
