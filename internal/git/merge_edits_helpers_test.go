// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/openapi/openapitest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// mergeFixture is team-a's folder, applied back by Flux, on a real Git server. The test plays the cluster: it keeps the
// live object in step with what it sends, so an event always carries the whole object, as a watch delivers it.
type mergeFixture struct {
	*echoFixture

	requester *recordingRequester
	logged    *infoLines
	reader    *sdkmetric.ManualReader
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

// newMergeFixture is a fixture whose folder holds files, by path under it, and whose cluster runs them already: each
// document is the first version the worker sees.
func newMergeFixture(t *testing.T, slug string, files map[string]string) *mergeFixture {
	t.Helper()
	f := newUnseenMergeFixture(t, slug, files)
	for path, content := range files {
		if !strings.HasSuffix(path, "kustomization.yaml") {
			f.seen(content)
		}
	}
	return f
}

// newUnseenMergeFixture is newMergeFixture for a worker that just started: it saw no version of any object yet.
func newUnseenMergeFixture(t *testing.T, slug string, files map[string]string) *mergeFixture {
	t.Helper()
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	inFolder := map[string]string{}
	for path, content := range files {
		inFolder[echoTarget+"/"+path] = content
	}
	e := newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent, nil, inFolder)
	e.worker.mapper = mergeMapper()
	e.worker.mergeDeclarations = mergeDeclared(t)
	f := &mergeFixture{echoFixture: e, reader: reader, version: 100}
	f.requester = e.withClaim()
	f.logged = captureInfo(e.worker)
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
func (f *mergeFixture) live(author, document string) Event {
	f.t.Helper()
	f.version++
	object := parsed(f.t, document)
	resource, known := mergeKinds()[object.GroupVersionKind()]
	require.True(f.t, known, "no resource for %s", object.GroupVersionKind())
	gvk := object.GroupVersionKind()
	version := strconv.Itoa(f.version)
	event := writtenBy(Event{
		Object: object,
		Identifier: itypes.NewResourceIdentifier(
			gvk.Group,
			gvk.Version,
			resource,
			object.GetNamespace(),
			object.GetName(),
		),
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

// deleted is the live deletion of the object of document, by author.
func (f *mergeFixture) deleted(author, document string) Event {
	event := f.live(author, document)
	event.Operation, event.Object = string(itypes.OperationDelete), nil
	event.Requests[0].Match = MatchDeleteUID
	return event
}

// created is the live creation of the object of document, by author, as another object than the last of its name.
func (f *mergeFixture) created(author, document string) Event {
	event := f.live(author, document)
	event.Operation, event.UID = string(itypes.OperationCreate), event.UID+"-"+event.ResourceVersion
	return event
}

// seen has the worker see document as the version the cluster runs, from the applier, so nothing is mirrored.
func (f *mergeFixture) seen(documents ...string) {
	f.t.Helper()
	for _, document := range documents {
		f.writeWindow(f.live(fluxUser, document))
	}
}

// edits sends each event in a wake of its own, then publishes.
func (f *mergeFixture) edits(events ...Event) {
	f.t.Helper()
	for _, event := range events {
		f.writeWindow(event)
	}
	f.publishAny()
}

// push has somebody else change the file in team-a's folder and push it. The worker does not know yet: it finds out
// from its own rejected push.
func (f *mergeFixture) push(file, old, replacement string) {
	f.t.Helper()
	f.pullOutside()
	before := f.file(file)
	require.Equal(f.t, 1, strings.Count(before, old), "the push replaces one place of:\n%s", before)
	f.commitOutside(echoTarget+"/"+file, strings.Replace(before, old, replacement, 1), "outside: "+replacement)
	gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
}

// file is a file of team-a's folder as main holds it.
func (f *mergeFixture) file(name string) string { return f.onMain(echoTarget + "/" + name) }

// commit is one commit of a file: its author, and the lines it took away and added.
type fileCommit struct {
	author         string
	removed, added []string
}

// commitsOf is the commits that changed a file of team-a's folder, the fixture's own left out, oldest first.
func (f *mergeFixture) commitsOf(name string) []fileCommit {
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

// startsApply has somebody's commit to another file bring an apply, which is running when it returns.
func (f *mergeFixture) startsApply() ApplyRequest {
	f.t.Helper()
	return startApply(f.t, f.echoFixture, f.requester)
}

// appliesEnd ends every apply that is asked for, one after the other, as applied, and publishes what waited for them.
func (f *mergeFixture) appliesEnd() {
	f.t.Helper()
	for range 10 {
		dueNow(f.loop)
		f.loop.endWake(0)
		sent := f.requester.taken()
		if len(sent) == 0 {
			f.publishAny()
			return
		}
		for _, req := range sent {
			endApply(f.echoFixture, req)
		}
	}
	f.t.Fatal("the applies do not end")
}

// nextApply is the apply the worker asks for once its applier's backoff is over.
func (f *mergeFixture) nextApply() ApplyRequest {
	f.t.Helper()
	dueNow(f.loop)
	f.loop.endWake(0)
	sent := f.requester.taken()
	require.Len(f.t, sent, 1)
	return sent[0]
}

// refuses ends an apply that the API server refused objects of.
func (f *mergeFixture) refuses(req ApplyRequest, refused ...RefusedObject) {
	f.t.Helper()
	f.loop.lastPushAt = f.loop.w.now().Add(-PushCooldown)
	req.Report(ApplyResult{ID: req.ID, Outcome: ApplyFailed, Refused: refused})
	f.loop.endWake(0)
	f.loop.endWake(0)
}

// snapshot sends the worker a snapshot of team-a's objects of one kind, and returns what came of it.
func (f *mergeFixture) snapshot(initial bool, documents ...string) ResyncResult {
	f.t.Helper()
	req := &ResyncRequest{GitTargetName: echoTarget, GitTargetNamespace: "default", Initial: initial,
		Result: make(chan ResyncResult, 1)}
	for _, document := range documents {
		event := f.live("", document)
		req.Desired = append(req.Desired, manifestanalyzer.DesiredResource{
			Resource: event.Identifier, Object: event.Object, UID: event.UID, ResourceVersion: event.ResourceVersion,
		})
	}
	f.loop.handleResyncRequest(req)
	f.loop.advance()
	return <-req.Result
}

// suspend sets the GitTarget's spec.suspend.
func (f *mergeFixture) suspend(on bool) {
	f.t.Helper()
	var target configv1alpha3.GitTarget
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, keyOf(echoTarget), &target))
	target.Spec.Suspend = on
	require.NoError(f.t, f.worker.Client.Update(f.worker.ctx, &target))
}

// withoutProvider runs do while the GitProvider cannot be read, so no write can be built.
func (f *mergeFixture) withoutProvider(do func()) {
	f.t.Helper()
	var provider configv1alpha3.GitProvider
	key := client.ObjectKey{Name: f.worker.GitProviderRef, Namespace: f.worker.GitProviderNamespace}
	require.NoError(f.t, f.worker.Client.Get(f.worker.ctx, key, &provider))
	require.NoError(f.t, f.worker.Client.Delete(f.worker.ctx, provider.DeepCopy()))
	do()
	provider.ResourceVersion = ""
	require.NoError(f.t, f.worker.Client.Create(f.worker.ctx, &provider))
}

// breaksTheFolder has somebody push one object in two files, which refuses every write of the folder. The returned
// function takes that back.
func (f *mergeFixture) breaksTheFolder() func() {
	f.t.Helper()
	twice := []string{echoTarget + "/one.yaml", echoTarget + "/another.yaml"}
	f.pullOutside()
	for _, path := range twice {
		f.commitOutside(
			path,
			strings.Replace(settings("other", "other"), "name: settings", "name: twice", 1),
			"outside: "+path,
		)
	}
	gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
	return func() {
		f.pullOutside()
		gitIn(f.t, f.clone, "rm", "--quiet", twice[0], twice[1])
		gitIn(f.t, f.clone, "commit", "--quiet", "-m", "outside: take it back")
		gitIn(f.t, f.clone, "push", "--quiet", "origin", "HEAD:main")
		f.look()
	}
}

// merged is how many merged objects ended with outcome.
func (f *mergeFixture) merged(outcome string) int64 {
	f.t.Helper()
	got, _ := telemetry.CollectInt64Sum(f.reader, "gitopsreverser_apply_merged_objects_total",
		map[string]string{"outcome": outcome})
	return got
}

func (f *mergeFixture) assertNothingHeld() {
	f.t.Helper()
	assert.Empty(f.t, f.loop.pendingWrites)
	assert.Zero(f.t, f.loop.heldBytes(), "what the edits were charged is released")
}

// settings is the ConfigMap settings in namespace default, holding data a and b.
func settings(a, b string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: default\ndata:\n" +
		"  a: " + a + "\n  b: " + b + "\n"
}

const settingsFile = "settings.yaml"
