// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/openapi/openapitest"
	sigsyaml "sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// In a folder that folder-apply applies, an edit changes in its file only the fields it changed in the cluster, also
// beside a push that the cluster does not have: one whose apply failed. Each test is one kind of file
// (docs/spec/merge-edits-by-field.md). applier_push_test.go has the order of edits, pushes and applies.

// editFixture is team-a's folder, applied by folder-apply, on a real Git server. The test plays the cluster.
type editFixture struct {
	*echoFixture

	requester *recordingRequester
	version   int
}

// mergeKinds are the kinds of these tests, with the resource each is served as.
func mergeKinds() map[schema.GroupVersionKind]string {
	return map[schema.GroupVersionKind]string{
		{Version: "v1", Kind: "ConfigMap"}:                           "configmaps",
		{Group: "apps", Version: "v1", Kind: "Deployment"}:           "deployments",
		{Group: "shop.example.com", Version: "v1", Kind: "Order"}:    "orders",
		{Group: "apps", Version: "v1beta1", Kind: "Deployment"}:      "deployments",
		{Group: "other.example.com", Version: "v1", Kind: "Unknown"}: "unknowns",
	}
}

func mergeMapper() typeset.Lookup {
	var snapshot typeset.Snapshot
	for gvk, resource := range mergeKinds() {
		snapshot.Entries = append(snapshot.Entries, typeset.Entry{
			GVK: gvk, GVR: gvk.GroupVersion().WithResource(resource), Namespaced: true, Allowed: true,
		})
	}
	return typeset.NewSnapshotRegistry(snapshot)
}

// mergeDeclared is what an API server declares for the kinds of these tests: its own document for apps/v1, and an Order
// whose lines are keyed by sku while they also have a name.
func mergeDeclared(t *testing.T) MergeDeclarations {
	t.Helper()
	paths, err := openapitest.NewEmbeddedFileClient().Paths()
	require.NoError(t, err)
	document, err := paths["apis/apps/v1"].Schema("application/json")
	require.NoError(t, err)
	declared, err := fieldmerge.FromOpenAPI(document)
	require.NoError(t, err)
	declared[schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}] = &fieldmerge.Declaration{
		Fields: map[string]*fieldmerge.Declaration{"spec": {Fields: map[string]*fieldmerge.Declaration{
			"lines": {List: fieldmerge.ListKeyed, Keys: []fieldmerge.Key{{Name: "sku"}}},
		}}},
	}
	return func(_ string, kind schema.GroupVersionKind) *fieldmerge.Declaration { return declared[kind] }
}

// newEditFixture is a fixture whose folder holds files, by path under it, and whose cluster runs live: each document as
// the cluster has it, with what the API server filled in.
func newEditFixture(t *testing.T, slug string, files map[string]string, live ...string) *editFixture {
	t.Helper()
	inFolder := map[string]string{}
	for path, content := range files {
		inFolder[echoTarget+"/"+path] = content
	}
	e := newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent, nil, inFolder)
	e.worker.mapper = mergeMapper()
	e.worker.mergeDeclarations = mergeDeclared(t)
	e.worker.followedCollections = func(itypes.ResourceReference) []itypes.CollectionKey {
		var collections []itypes.CollectionKey
		for gvk, resource := range mergeKinds() {
			collections = append(collections,
				itypes.CollectionKey{Group: gvk.Group, Resource: resource, Namespace: "default"})
		}
		return collections
	}
	folderApplierOf(e, echoTarget)
	f := &editFixture{echoFixture: e, requester: e.restartLoop(), version: 100}
	e.loop.noteBaseline(&ResyncRequest{GitTargetName: echoTarget, GitTargetNamespace: "default"})
	for _, document := range live {
		event := f.live(alice, document)
		e.loop.edited(event)
		o := e.loop.followed[versionKeyOf(event)]
		o.agreed = o.live // folder-apply made it of the file
	}
	f.echoApplier().converge = true
	f.loop.endWake(0)
	require.Empty(t, f.requester.taken())
	return f
}

// parsed is a document as the cluster returns the object.
func parsed(t *testing.T, document string) *unstructured.Unstructured {
	t.Helper()
	raw, err := sigsyaml.YAMLToJSON([]byte(document))
	require.NoError(t, err)
	object := &unstructured.Unstructured{}
	require.NoError(t, utiljson.Unmarshal(raw, &object.Object))
	return object
}

// live is a live update of an object to document, by author: the next version of it.
func (f *editFixture) live(author, document string) Event {
	f.t.Helper()
	f.version++
	object := parsed(f.t, document)
	gvk := object.GroupVersionKind()
	resource, known := mergeKinds()[gvk]
	require.True(f.t, known, "no resource for %s", gvk)
	version := strconv.Itoa(f.version)
	event := writtenBy(Event{
		Object: object,
		Identifier: itypes.NewResourceIdentifier(gvk.Group, gvk.Version, resource, object.GetNamespace(),
			object.GetName()),
		Operation:          string(itypes.OperationUpdate),
		UID:                "uid-" + object.GetName(),
		ResourceVersion:    version,
		GitTargetName:      echoTarget,
		GitTargetNamespace: "default",
		Path:               echoTarget,
	}, author)
	event.Requests[0].AuditID, event.Requests[0].ResourceVersion = "audit-"+version, version
	return event
}

// edits sends each event in a wake of its own, then publishes.
func (f *editFixture) edits(events ...Event) {
	f.t.Helper()
	for _, event := range events {
		f.writeWindow(event)
	}
	f.publishAny()
}

// push has somebody else change the file in team-a's folder, and the apply of that fails: edits go to Git beside it.
func (f *editFixture) push(file, old, replacement string) {
	f.t.Helper()
	before := f.file(file)
	require.Equal(f.t, 1, strings.Count(before, old), "the push replaces one place of:\n%s", before)
	f.pushes(file, strings.Replace(before, old, replacement, 1))
}

func (f *editFixture) pushes(file, content string) {
	f.t.Helper()
	f.pullOutside()
	f.commitOutside(echoTarget+"/"+file, content, "outside: "+file)
	f.pushOutside()
	for _, req := range f.requester.taken() {
		req.Report(ApplyResult{ID: req.ID, Outcome: ApplyFailed, Err: errors.New("another object was refused")})
	}
	f.loop.endWake(0)
}

// file is a file of team-a's folder as main holds it.
func (f *editFixture) file(name string) string { return f.onMain(echoTarget + "/" + name) }

// commit is one commit of a file: its author, and the lines it took away and added.
type fileCommit struct {
	author         string
	removed, added []string
}

// commitsOf is the commits that changed a file of team-a's folder, the fixture's own left out, oldest first.
func (f *editFixture) commitsOf(name string) []fileCommit {
	f.t.Helper()
	path := echoTarget + "/" + name
	var commits []fileCommit
	for _, hash := range splitLines(gitIn(f.t, f.repoDir, "log", "--reverse", "--format=%H", "main", "--", path)) {
		if gitIn(f.t, f.repoDir, "log", "-1", "--format=%s", hash) == "outside: files" {
			continue
		}
		c := fileCommit{author: gitIn(f.t, f.repoDir, "log", "-1", "--format=%an", hash)}
		for _, line := range splitLines(gitIn(f.t, f.repoDir, "show", "--format=", "--unified=0", hash, "--", path)) {
			switch {
			case strings.HasPrefix(line, "---"), strings.HasPrefix(line, "+++"):
			case strings.HasPrefix(line, "-"):
				c.removed = append(c.removed, strings.TrimSpace(line[1:]))
			case strings.HasPrefix(line, "+"):
				c.added = append(c.added, strings.TrimSpace(line[1:]))
			}
		}
		commits = append(commits, c)
	}
	return commits
}

// settings is the ConfigMap settings in namespace default, holding data a and b.
func settings(a, b string) string { //nolint:unparam // the tests say what b is
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: default\ndata:\n" +
		"  a: " + a + "\n  b: " + b + "\n"
}

const settingsFile = "settings.yaml"

// app is a Deployment with a container app.
func app(image, level, extra string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels: {app: app}
  template:
    metadata:
      labels: {app: app}
    spec:
      containers:
        # The web server.
        - name: app
          image: ` + image + `
          env:
            - name: LEVEL
              value: ` + level + `
` + extra
}

const proxy = `        - name: proxy
          image: proxy:1
`

// asTheClusterHasIt is app with what the API server fills in.
func asTheClusterHasIt(document string) string {
	filled := strings.Replace(document, "  replicas: 1\n", "  replicas: 1\n  revisionHistoryLimit: 10\n", 1)
	return strings.Replace(filled, "          env:\n",
		"          imagePullPolicy: IfNotPresent\n          env:\n", 1)
}

// Somebody pushes a new image, and Alice changes an environment variable of the same container. The file does not have
// the fields the API server filled in, and does not get them.
func TestEditInAFile_APushAndAnEditOfOneContainer(t *testing.T) {
	f := newEditFixture(t, "edit-container", map[string]string{"app.yaml": app("app:1", "info", proxy)},
		asTheClusterHasIt(app("app:1", "info", proxy)))
	f.push("app.yaml", "image: app:1", "image: app:2")
	f.edits(f.live(alice, asTheClusterHasIt(app("app:1", "debug", proxy))))

	assert.Equal(t, app("app:2", "debug", proxy), f.file("app.yaml"), "comments and all")
	commits := f.commitsOf("app.yaml")
	assert.Equal(
		t,
		fileCommit{author: alice, removed: []string{"value: info"}, added: []string{"value: debug"}},
		commits[1],
	)
}

// A container only Git has stays, and one the edit adds goes after the one it follows in the cluster.
func TestEditInAFile_APushAndAnEditEachAddAContainer(t *testing.T) {
	f := newEditFixture(t, "edit-add-container", map[string]string{"app.yaml": app("app:1", "info", "")},
		app("app:1", "info", ""))
	f.pushes("app.yaml", app("app:1", "info", proxy))
	f.edits(f.live(alice, app("app:1", "info", "        - name: logs\n          image: logs:1\n")))

	assert.Equal(t, parsed(t, app("app:1", "info", "        - name: logs\n          image: logs:1\n"+proxy)),
		parsed(t, f.file("app.yaml")))
}

// An Order's lines have a name, and are keyed by their sku: the CRD says so.
func TestEditInAFile_ACustomResourceKeyedByAnotherFieldThanName(t *testing.T) {
	order := func(first, second string) string {
		return "apiVersion: shop.example.com/v1\nkind: Order\nmetadata:\n  name: o\n  namespace: default\nspec:\n  lines:\n" +
			"    - sku: s1\n      name: box\n      count: " + first + "\n    - sku: s2\n      name: box\n      count: " + second + "\n"
	}
	f := newEditFixture(t, "edit-custom-resource", map[string]string{"o.yaml": order("1", "2")}, order("1", "2"))
	f.push("o.yaml", "count: 1", "count: 9")
	f.edits(f.live(alice, order("1", "3")))
	assert.Equal(t, order("9", "3"), f.file("o.yaml"))
}

// Nothing says how the lists of this kind merge, so a list is one field, and the other fields still merge.
func TestEditInAFile_AKindWhoseSchemaIsNotKnown(t *testing.T) {
	unknown := func(count, size string) string {
		return "apiVersion: other.example.com/v1\nkind: Unknown\nmetadata:\n  name: u\n  namespace: default\nspec:\n  size: " +
			size + "\n  items:\n    - name: one\n      count: " + count + "\n      kind: plain\n"
	}
	f := newEditFixture(t, "edit-unknown-kind", map[string]string{"u.yaml": unknown("1", "1")}, unknown("1", "1"))
	f.push("u.yaml", "kind: plain", "kind: pushed")
	f.push("u.yaml", "size: 1", "size: 9")
	f.edits(f.live(alice, unknown("2", "1")))
	assert.Equal(t, unknown("2", "9"), f.file("u.yaml"), "the list is the API's, and the size the push's")
}

// The tools that apply a file read a plain y, yes or on as true, and a plain date as text. An edit beside such a value
// leaves it as it is spelled. One that moves it, because an item is added before it, writes it with the same meaning.
func TestEditInAFile_PlainValuesThatYAMLReadersDisagreeOn(t *testing.T) {
	t.Run("an edit beside them", func(t *testing.T) {
		document := strings.Replace(settings("a1", "b1"), "data:\n", "data:\n  on: y\n  since: 2026-01-01\n", 1)
		live := func(a string) string {
			return strings.Replace(settings(a, "b1"), "data:\n", "data:\n  \"on\": \"y\"\n  since: \"2026-01-01\"\n", 1)
		}
		f := newEditFixture(t, "edit-plain-values", map[string]string{settingsFile: document}, live("a1"))
		f.edits(f.live(alice, live("a2")))
		assert.Equal(t, strings.Replace(document, "a: a1", "a: a2", 1), f.file(settingsFile))
	})
	t.Run("an edit that moves them", func(t *testing.T) {
		document := strings.Replace(
			app("app:1", "2026-01-01", ""),
			"          env:\n",
			"          volumeMounts:\n            - name: one\n              mountPath: /one\n              readOnly: yes\n          env:\n",
			1,
		)
		live := strings.NewReplacer("2026-01-01", `"2026-01-01"`, "yes", "true").Replace(document)
		f := newEditFixture(t, "edit-plain-values-moved", map[string]string{"app.yaml": document}, live)
		edited := strings.NewReplacer(
			"          env:\n",
			"          env:\n            - name: FIRST\n              value: x\n",
			"          volumeMounts:\n",
			"          volumeMounts:\n            - name: zero\n              mountPath: /zero\n",
		).Replace(live)
		f.edits(f.live(alice, edited))
		assert.Equal(t, parsed(t, edited), parsed(t, f.file("app.yaml")))
	})
}

const overlay = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: default
resources:
  - app.yaml
images:
  - name: app
    newTag: "1"
`

// The folder is a kustomization that sets the image. A push of the tag and an edit of the container are both kept, each
// in its own file.
func TestEditInAFile_AKustomizationThatSetsTheImage(t *testing.T) {
	inFile := strings.Replace(app("app", "info", ""), "  namespace: default\n", "", 1)
	f := newEditFixture(t, "edit-overlay", map[string]string{"kustomization.yaml": overlay, "app.yaml": inFile},
		app("app:1", "info", ""))
	f.push("kustomization.yaml", `newTag: "1"`, `newTag: "2"`)
	f.edits(f.live(alice, app("app:1", "debug", "")))

	assert.Equal(t, strings.Replace(overlay, `"1"`, `"2"`, 1), f.file("kustomization.yaml"), "the pushed tag stays")
	assert.Equal(t, strings.Replace(inFile, "value: info", "value: debug", 1), f.file("app.yaml"))

	// An edit of the image goes to the kustomization, where it is set, and nowhere else.
	f.edits(f.live(bob, app("app:3", "debug", "")))
	assert.Contains(t, f.file("kustomization.yaml"), `newTag: "3"`)
	assert.Equal(t, strings.Replace(inFile, "value: info", "value: debug", 1), f.file("app.yaml"))
}

// A ConfigMap that a generator fills: a push to one key and an edit of another.
func TestEditInAFile_AConfigMapAGeneratorFills(t *testing.T) {
	kustomization := func(b string) string {
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: default\nconfigMapGenerator:\n" +
			"  - name: settings\n    literals:\n      - a=a1\n      - b=" + b + "\ngeneratorOptions:\n  disableNameSuffixHash: true\n"
	}
	f := newEditFixture(t, "edit-generator", map[string]string{"kustomization.yaml": kustomization("b1")},
		settings("a1", "b1"))
	f.push("kustomization.yaml", "b=b1", "b=b9")
	f.edits(f.live(alice, settings("a2", "b1")))
	assert.Equal(t, strings.Replace(kustomization("b9"), "a=a1", "a=a2", 1), f.file("kustomization.yaml"))
}

// The watch reads the object at another apiVersion than the file has since. The two cannot be compared, so the file gets
// the whole object, and the push is undone.
func TestEditInAFile_OfAnotherAPIVersionIsTheWholeObject(t *testing.T) {
	f := newEditFixture(t, "edit-api-version", map[string]string{"app.yaml": app("app:1", "info", "")},
		strings.Replace(app("app:1", "info", ""), "apps/v1", "apps/v1beta1", 1))
	f.push("app.yaml", "image: app:1", "image: app:2")
	f.edits(f.live(alice, app("app:1", "debug", "")))
	assert.Equal(t, app("app:1", "debug", ""), f.file("app.yaml"))
}
