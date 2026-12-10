// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// blobStore is a Git object store in memory: what the operator's graph reads its tree from. It notes
// the content of every blob it was asked to read.
type blobStore struct {
	blobs map[string][]byte
	read  []string
	// failing is a content whose read fails, as one from a disk that is gone does, once it was read
	// passes times.
	failing string
	passes  int
}

func newBlobStore() *blobStore { return &blobStore{blobs: map[string][]byte{}} }

func (s *blobStore) blob(content []byte) string {
	sum := sha256.Sum256(content)
	id := hex.EncodeToString(sum[:])
	s.blobs[id] = content
	return id
}

func (s *blobStore) reader(blob string, limit int64) ([]byte, error) {
	content, ok := s.blobs[blob]
	if !ok {
		return nil, errors.New("no such blob")
	}
	if s.failing != "" && string(content) == s.failing {
		if s.passes == 0 {
			return nil, errors.New("input/output error")
		}
		s.passes--
	}
	if size := int64(len(content)); size > limit {
		return nil, &manifestanalyzer.FileTooLargeError{Size: size, Limit: limit}
	}
	s.read = append(s.read, string(content))
	return content, nil
}

// named is changes as the operator makes them: each names its file's blob, and carries no content.
func (s *blobStore) named(changes []FileChange) []FileChange {
	out := make([]FileChange, len(changes))
	for i, c := range changes {
		out[i] = FileChange{Path: c.Path, Removed: c.Removed}
		if !c.Removed {
			out[i].Blob = s.blob(append([]byte{}, c.Content...))
		}
	}
	return out
}

// graph is the graph of a tree whose files are named by their blobs.
func (s *blobStore) graph(files []manifestedit.FileContent, opts Options) *Graph {
	opts.Read = s.reader
	return Empty(opts).Apply(s.named(Diff(nil, files)))
}

// A graph of a tree read from Git holds the content of manifests only, and is the same graph as one
// given every file's content: on every layout of the corpus. (Every scenario checks it commit by
// commit, in runScenario.)
func TestGraphOfBlobs_IsTheGraphOfTheContents(t *testing.T) {
	for _, f := range CorpusFixtures(t) {
		files := f.Graph.Files()
		g := newBlobStore().graph(files, Options{SelfURLs: corpusSelfURLs})
		assert.Empty(t, graphDiff(g, f.Graph), f.Name)
		assert.Equal(t, files, g.Files(), "%s: a file the graph does not hold is read when it is asked for", f.Name)
	}
}

const (
	webKustomization = coverageKustomization + "resources: [cm.yaml]\npatches:\n- path: color.patch\n" +
		"configMapGenerator:\n- name: site\n  files: [guide.md]\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	webPatch = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\ndata:\n  color: patched\n"
)

// webTree is an app with one ConfigMap, a patch and a generator input that are no YAML by name, and
// files that nothing of Kubernetes reads.
func webTree() map[string]string {
	return map[string]string{
		"app/kustomization.yaml": webKustomization,
		"app/cm.yaml":            coverageConfigMap("settings", "", "blue"),
		"app/color.patch":        webPatch,
		"app/guide.md":           "# Guide\n",
		"README.md":              "# Read me\n",
		"media/intro.mp4":        "the video",
	}
}

// Only a file with a reason to be read is read: a manifest, and a file a build opens, whichever field
// of the kustomization names it. A video is never read, until a kustomization names it.
func TestGraphOfBlobs_ReadsAFileOnlyWhenSomethingNeedsIt(t *testing.T) {
	store := newBlobStore()
	tree := webTree()
	g := store.graph(coverageFiles(tree), Options{})
	require.Empty(t, g.Gaps())
	assert.NotContains(t, store.read, tree["README.md"])
	assert.NotContains(t, store.read, tree["media/intro.mp4"])
	assert.Equal(t, map[string]string{"settings": "patched", "site": "# Guide\n"}, appValues(t, g))
	for _, p := range []string{"app/color.patch", "app/guide.md", "README.md", "media/intro.mp4"} {
		assert.Nil(t, g.st.files.at(p).content, "%s is not held", p)
	}

	store.read = nil
	video := []FileChange{{Path: "media/intro.mp4", Blob: store.blob([]byte("another video"))}}
	assert.Contains(t, g.ChangedNodes(video), "file:media/intro.mp4")
	next := g.Apply(video)
	assert.Empty(t, store.read, "a new video changes the tree, and is not read")

	tree["app/kustomization.yaml"] = strings.ReplaceAll(webKustomization, "guide.md", "../media/intro.mp4")
	tree["media/intro.mp4"] = "another video"
	names := store.blob([]byte(tree["app/kustomization.yaml"]))
	next = next.Apply([]FileChange{{Path: "app/kustomization.yaml", Blob: names}})
	assert.Contains(t, store.read, "another video", "a build names it now")
	assert.Empty(t, graphDiff(next, New(coverageFiles(tree), Options{})))
}

// An edit of a file the graph does not hold draws the builds that read it again, whether the change
// names a blob (a push) or carries the content (a write the operator plans). A change that leaves the
// content as it is changes nothing, and emptying the file is a change.
func TestGraphOfBlobs_AnEditOfAFileItDoesNotHold(t *testing.T) {
	store := newBlobStore()
	g := store.graph(coverageFiles(webTree()), Options{})

	same := []FileChange{{Path: "app/guide.md", Content: []byte("# Guide\n")}}
	assert.Same(t, g, g.Apply(same))
	assert.Empty(t, g.ChangedNodes(same))

	for name, change := range map[string]FileChange{
		"a blob":      {Path: "app/guide.md", Blob: store.blob([]byte("# New\n"))},
		"its content": {Path: "app/guide.md", Content: []byte("# New\n")},
	} {
		planned := g.Candidate([]FileChange{change})
		assert.Equal(t, "# New\n", appValues(t, planned)["site"], name)
		assert.Equal(t, "# Guide\n", appValues(t, g)["site"], "%s: the graph before is as it was", name)
		assert.Equal(t, "# New\n", appValues(t, g.Apply([]FileChange{change}))["site"], name)
	}
	emptied := g.Apply([]FileChange{{Path: "app/guide.md", Content: []byte{}}})
	assert.Empty(t, appValues(t, emptied)["site"])
}

// A large JSON or YAML file that declares no object, such as a package lock, is read once to know
// that, and not held. A piece that needs it reads it again.
func TestGraphOfBlobs_ALargeFileWithoutObjectsIsNotHeld(t *testing.T) {
	store := newBlobStore()
	tree := webTree()
	lock := `{"name": "site", "packages": "` + strings.Repeat("x", maxIdleBytes) + `"}`
	tree["package-lock.json"] = lock
	tree["app/kustomization.yaml"] = strings.ReplaceAll(webKustomization, "guide.md", "../package-lock.json")
	tree["many.yaml"] = coverageConfigMap("many", "", strings.Repeat("x", maxIdleBytes))
	g := store.graph(coverageFiles(tree), Options{})

	assert.Nil(t, g.st.files.at("package-lock.json").content)
	assert.NotNil(t, g.st.files.at("many.yaml").content, "a file of objects is held whatever its size")
	assert.Equal(t, lock, appValues(t, g)["site"])
	assert.Empty(t, graphDiff(g, New(coverageFiles(tree), Options{})))
}

// Whether a file can declare an object is decided before it is parsed, and never wrongly says no: a
// quoted key can spell "kind" with an escape.
func TestParseDocuments_AFileThatCannotDeclareAnObjectIsNotParsed(t *testing.T) {
	const named = `"apiVersion": "v1", "metadata": {"name": "a"}}`
	assert.True(t, declaresNothing([]byte(`[{"id": 1, "name": "item"}]`)))
	assert.Len(t, parseDocuments("a.json", []byte(`{"kind": "ConfigMap", `+named)), 1)
	assert.Len(t, parseDocuments("a.json", []byte(`{"\u006bind": "ConfigMap", `+named)), 1)
}

// A file over the limit is never read. A build that needs it fails and says why; a manifest over its
// limit is a gap at the file. Naming it again does not draw anything again, until it changes.
func TestGraphOfBlobs_AFileOverTheLimit(t *testing.T) {
	store := newBlobStore()
	tree := webTree()
	tree["media/intro.mp4"] = strings.Repeat("v", manifestanalyzer.MaxInputBytes+1)
	g := store.graph(coverageFiles(tree), Options{})
	assert.Empty(t, g.Gaps(), "a video nothing reads is nobody's problem")

	tree["app/guide.md"] = strings.Repeat("g", 3<<20)
	g = store.graph(coverageFiles(tree), Options{})
	build := g.Render("app")
	require.Error(t, build.Err)
	assert.Contains(t, build.Err.Error(), "app/guide.md: the file is 3 MiB, more than the 1 MiB")
	assert.NotEmpty(t, g.GapsReached([]string{"build:app"}))
	assert.False(t, g.Unread("app/guide.md"), "reading it again gives the same answer")

	tree = webTree()
	tree["app/cm.yaml"] = coverageConfigMap("settings", "", strings.Repeat("x", manifestanalyzer.MaxManifestBytes))
	g = store.graph(coverageFiles(tree), Options{})
	assert.False(t, g.Unread("app/cm.yaml"))
	_, held, err := g.File("app/cm.yaml")
	assert.True(t, held)
	assert.True(t, manifestanalyzer.IsFileTooLarge(err), "%v", err)
	assert.NotEmpty(t, g.GapsReached([]string{"file:app/cm.yaml"}))
	require.Error(t, g.Render("app").Err, "a build does not take a manifest it cannot read as an empty one")
	assert.Same(t, g, g.Apply([]FileChange{{Path: "app/cm.yaml", Blob: store.blob([]byte(tree["app/cm.yaml"]))}}))

	fixed := g.Apply([]FileChange{{Path: "app/cm.yaml", Blob: store.blob([]byte(webTree()["app/cm.yaml"]))}})
	assert.Empty(t, graphDiff(fixed, New(coverageFiles(webTree()), Options{})))
}

// A kustomization over the limit fails every build that reads it, as its own root or as a base of
// another: it is never taken as one that declares nothing.
func TestGraphOfBlobs_AKustomizationOverTheLimitFailsItsBuilds(t *testing.T) {
	store := newBlobStore()
	tree := webTree()
	tree["app/kustomization.yaml"] = webKustomization + "# " + strings.Repeat("x", manifestanalyzer.MaxManifestBytes)
	tree["overlay/kustomization.yaml"] = coverageKustomization + "resources: [../app]\n"
	g := store.graph(coverageFiles(tree), Options{})
	for _, dir := range []string{"app", "overlay"} {
		err := g.Render(dir).Err
		require.Error(t, err, dir)
		assert.Contains(t, err.Error(), "app/kustomization.yaml", dir)
		assert.Contains(t, err.Error(), "more than the 10 MiB", dir)
	}

	tree["app/kustomization.yaml"] = webKustomization
	fixed := g.Apply([]FileChange{{Path: "app/kustomization.yaml", Blob: store.blob([]byte(webKustomization))}})
	assert.Empty(t, graphDiff(fixed, New(coverageFiles(tree), Options{})))
}

// A deployer's components are appended to the kustomization of the folder it applies. One over the limit
// fails that build as it fails the folder's own: it is never replaced by one that lists the components
// and nothing else, which would render no object and report no problem.
func TestGraphOfBlobs_AKustomizationOverTheLimitFailsItsBuildWithComponents(t *testing.T) {
	store := newBlobStore()
	tree := webTree()
	tree["app/kustomization.yaml"] = webKustomization + "# " + strings.Repeat("x", manifestanalyzer.MaxManifestBytes)
	tree["component/kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n" +
		"commonAnnotations:\n  owner: team\n"
	tree["sync.yaml"] = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: self\n" +
		"  namespace: flux-system\nspec:\n  url: " + measureSelfURL + "\n---\n" +
		"apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: app\n" +
		"  namespace: flux-system\nspec:\n  path: ./app\n  components: [../component]\n" +
		"  sourceRef:\n    kind: GitRepository\n    name: self\n"
	opts := Options{SelfURLs: []string{measureSelfURL}}
	spec := renderSpec{dir: "app", components: []string{"../component"}, appended: true}
	buildWithComponents := func(g *Graph) *renderResult {
		f, ok := g.st.frags.get(fragRender + spec.key())
		require.True(t, ok, "the Kustomization applies the build with its components")
		return f.res
	}

	g := store.graph(coverageFiles(tree), opts)
	build := "build:" + spec.key()
	require.Error(t, buildWithComponents(g).err)
	gaps := fmt.Sprint(g.GapsReached([]string{build}))
	assert.Contains(t, gaps, "read app/kustomization.yaml: the file is 10.1 MiB, more than the 10 MiB")
	assert.Contains(t, g.Dependents("file:app/kustomization.yaml"), build)

	tree["app/kustomization.yaml"] = webKustomization
	fixed := g.Apply([]FileChange{{Path: "app/kustomization.yaml", Blob: store.blob([]byte(webKustomization))}})
	require.NoError(t, buildWithComponents(fixed).err)
	assert.Len(t, buildWithComponents(fixed).objects, 2)
	assert.Empty(t, graphDiff(fixed, New(coverageFiles(tree), opts)))
}

// A read on demand that fails is tried again once the file is named again, although its blob is the
// same: the builds that needed it are drawn again, and so is what was decided from a patch that could
// not be read.
func TestGraphOfBlobs_AFailedReadIsTriedAgain(t *testing.T) {
	for p, content := range map[string]string{"app/guide.md": "# Guide\n", "app/color.patch": webPatch} {
		t.Run(p, func(t *testing.T) {
			store := newBlobStore()
			store.failing = content
			g := store.graph(coverageFiles(webTree()), Options{})
			require.Error(t, g.Render("app").Err)
			assert.True(t, g.Unread(p))
			assert.False(t, g.Unread("media/intro.mp4"), "a file nothing read did not fail")

			again := []FileChange{{Path: p, Blob: store.blob([]byte(content))}}
			still := g.Apply(again)
			require.Error(t, still.Render("app").Err)
			assert.True(t, still.Unread(p), "it failed again")

			store.failing = ""
			read := still.Apply(again)
			assert.False(t, read.Unread(p))
			assert.Empty(t, graphDiff(read, New(coverageFiles(webTree()), Options{})))
			assert.Same(t, read, read.Apply(again), "once read, the blob it holds is no change")
		})
	}
}

// A caller that names the blob again may give its content with it. The read is then not needed, and what
// was drawn without the content is drawn again all the same.
func TestGraphOfBlobs_AFailedReadIsTriedAgainWithTheContentGiven(t *testing.T) {
	store := newBlobStore()
	store.failing = webPatch
	g := store.graph(coverageFiles(webTree()), Options{})
	require.Error(t, g.Render("app").Err)

	given := []FileChange{{Path: "app/color.patch", Blob: store.blob([]byte(webPatch)), Content: []byte(webPatch)}}
	read := g.Apply(given)
	assert.False(t, read.Unread("app/color.patch"))
	assert.Empty(t, graphDiff(read, New(coverageFiles(webTree()), Options{})))
}

// The graph lets go of a large values file once it knows the file declares no object, and reads it again
// to look for image policy markers. When that read fails, whether the policy writes the file is unknown,
// and a gap says so until the file reads again.
func TestGraphOfBlobs_AValuesFileThatStopsReadingLeavesItsMarkersUnknown(t *testing.T) {
	values := "tag: v1 # {\"$imagepolicy\": \"flux-system:web\"}\npadding: " + strings.Repeat("x", maxIdleBytes) + "\n"
	tree := map[string]string{
		"chart/values.yaml": values,
		"images.yaml": "apiVersion: image.toolkit.fluxcd.io/v1beta2\nkind: ImagePolicy\nmetadata:\n  name: web\n" +
			"  namespace: flux-system\nspec:\n  imageRepositoryRef:\n    name: web\n---\n" +
			"apiVersion: image.toolkit.fluxcd.io/v1beta2\nkind: ImageUpdateAutomation\nmetadata:\n  name: all\n" +
			"  namespace: flux-system\nspec:\n  update:\n    path: ./chart\n",
	}
	const unread = "chart/values.yaml: its content could not be read"
	intact := New(coverageFiles(tree), Options{})
	assert.NotContains(t, fmt.Sprint(intact.Gaps()), unread)

	store := newBlobStore()
	store.failing, store.passes = values, 1
	g := store.graph(coverageFiles(tree), Options{})
	assert.Equal(
		t,
		2,
		strings.Count(fmt.Sprint(g.Gaps()), unread),
		"the policy and the automation both look: %v",
		g.Gaps(),
	)
	require.True(t, g.Unread("chart/values.yaml"))

	store.failing = ""
	read := g.Apply([]FileChange{{Path: "chart/values.yaml", Blob: store.blob([]byte(values))}})
	assert.False(t, read.Unread("chart/values.yaml"))
	assert.Empty(t, graphDiff(read, intact))
	assert.NotEqual(t, g.st.files.at("chart/values.yaml").sum, read.st.files.at("chart/values.yaml").sum,
		"what read the file before is drawn again")
}

// A chart's template the graph cannot read may read cluster state: a gap says so.
func TestGraphOfBlobs_AChartTemplateOverTheLimitIsAGap(t *testing.T) {
	files := coverageFiles(map[string]string{
		"chart/Chart.yaml":         "apiVersion: v2\nname: web\nversion: 1.0.0\n",
		"chart/templates/_big.tpl": "{{ lookup }}" + strings.Repeat("x", manifestanalyzer.MaxInputBytes),
		"release.yaml": "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: web\n" +
			"spec:\n  chart:\n    spec:\n      chart: ./chart\n      sourceRef:\n        kind: GitRepository\n" +
			"        name: repo\n---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n" +
			"  name: repo\nspec:\n  url: " + measureSelfURL + "\n",
	})
	g := newBlobStore().graph(files, Options{SelfURLs: []string{measureSelfURL}})
	gaps := fmt.Sprint(g.GapsReached([]string{"chart:chart"}))
	assert.Contains(t, gaps, "chart/templates/_big.tpl: its content could not be read")
}

// appValues is the one data value of every ConfigMap the build of app renders, by name.
func appValues(t *testing.T, g *Graph) map[string]string {
	t.Helper()
	build := g.Render("app")
	require.NoError(t, build.Err)
	out := map[string]string{}
	for _, o := range build.Objects {
		data, _ := o.Object.Object["data"].(map[string]any)
		for _, v := range data {
			out[o.Object.GetName()] = fmt.Sprint(v)
		}
	}
	return out
}
