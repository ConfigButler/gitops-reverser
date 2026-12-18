// SPDX-License-Identifier: Apache-2.0

package git

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
	sigsyaml "sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// A cluster of ConfigMaps with folder-apply beside it, for the tests of what the worker asks it and does with its
// answer. It follows the tables of docs/future/folder-apply-protocol.md with a merge of its own, key by key, and shares
// no code with the worker or with folder-apply: a ConfigMap has no lists and no defaults, so that takes a few lines.

// values is the data of a ConfigMap.
type values map[string]string

// fakeObject is a ConfigMap in the cluster. marked says that it names the FolderApplier.
type fakeObject struct {
	uid, version string
	data         values
	marked       bool
}

type fakeCluster struct {
	*echoFixture

	remote *remoteMain

	// real is an API server with folder-apply that stands behind this one, nil for none (folder_apply_real_test.go).
	// objects is then what that has.
	real      *realCluster
	requester *recordingRequester
	objects   map[string]*fakeObject
	nr        int
	// undelivered are the watch events the worker has not seen.
	undelivered []Event
	// refuses says what the API server does not accept, and forbidden names objects it lets nobody apply.
	refuses   func(data values) bool
	forbidden map[string]bool
	// fills says that the API server fills in a default, as it does for the replicas of a Deployment: d is auto in every
	// object that does not say what it is.
	fills bool
	// snapshotAsked says that the worker asked for a fresh snapshot.
	snapshotAsked bool
	// writing is told of each write of the applier's, after being nil for a deletion and before for a new object.
	writing func(name string, before, after *fakeObject)
	// between runs after the dry run of an apply, and before its writes.
	between func()
	// seen is every version of every object the cluster had, by name.
	seen map[string][]values
	last protocolSeen
}

// protocolSeen is what the last request said.
type protocolSeen struct {
	before map[string][]byte
	known  map[string]json.RawMessage
}

// newFakeCluster is a cluster that runs docs, as Git has them, and a worker that knows so.
func newFakeCluster(t *testing.T, slug string, docs map[string]values) *fakeCluster {
	t.Helper()
	return newFakeClusterOn(t, slug, docs, false, nil)
}

// newFakeClusterOn is newFakeCluster, with an API server that fills in a default or does not, or that is a real one.
func newFakeClusterOn(t *testing.T, slug string, docs map[string]values, fills bool, server *realCluster) *fakeCluster {
	t.Helper()
	files := map[string]string{}
	for name, data := range docs {
		files[echoFile(name)] = dataDocument(name, data)
	}
	f := newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent, nil, files)
	f.worker.followedCollections = func(itypes.ResourceReference) []itypes.CollectionKey {
		return []itypes.CollectionKey{{Resource: "configmaps", Namespace: "default"}}
	}
	folderApplierOf(f, echoTarget)
	c := &fakeCluster{
		echoFixture: f,
		remote:      &remoteMain{t: t, dir: f.repoDir},
		requester:   f.restartLoop(),
		objects:     map[string]*fakeObject{},
		fills:       fills,
		real:        server,
		forbidden:   map[string]bool{},
		seen:        map[string][]values{},
	}
	f.worker.resyncRecheck = func(itypes.ResourceReference) { c.snapshotAsked = true }
	if server != nil {
		content := map[string][]byte{}
		for name, text := range files {
			content[name] = []byte(text)
		}
		res := server.applies(c, ApplyRequest{Commit: "start", Reason: "start", Files: &RequestFiles{Files: content}})
		require.Equal(t, ApplySucceeded, res.Outcome, res.Err)
	}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		if server == nil {
			c.store(name, &fakeObject{uid: "uid-" + name, data: maps.Clone(docs[name]), marked: true})
		}
	}
	c.snapshot()
	f.echoApplier().converge = true // it applied the tip already, so it is not asked
	f.loop.endWake(0)
	require.Empty(t, c.requester.taken())
	return c
}

// dataDocument is the document the worker writes of a ConfigMap.
func dataDocument(name string, data values) string {
	out := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: default\n"
	if len(data) > 0 {
		out += "data:\n"
	}
	var outSb100 strings.Builder
	for _, key := range slices.Sorted(maps.Keys(data)) {
		outSb100.WriteString("  " + key + ": " + data[key] + "\n")
	}
	out += outSb100.String()
	return out
}

// snapshot hands the worker a snapshot of the cluster, as a watch that starts does.
func (c *fakeCluster) snapshot() {
	c.t.Helper()
	var desired []manifestanalyzer.DesiredResource
	for _, name := range slices.Sorted(maps.Keys(c.objects)) {
		event := c.event(name, alice)
		desired = append(desired, manifestanalyzer.DesiredResource{Resource: event.Identifier, Object: event.Object,
			UID: event.UID, ResourceVersion: event.ResourceVersion, Whole: event.Whole})
	}
	req := &ResyncRequest{GitTargetName: echoTarget, GitTargetNamespace: "default", Desired: desired,
		ResourceVersion: strconv.Itoa(c.nr),
		Initial:         c.loop.followed == nil, Result: make(chan ResyncResult, 1)}
	c.undelivered, c.snapshotAsked = nil, false
	c.loop.handleResyncRequest(req)
	c.loop.endWake(0)
	if res := <-req.Result; !errors.Is(res.Err, ErrResyncDiscarded) {
		require.NoError(c.t, res.Err)
	}
}

// filled is data as the API server stores it.
func (c *fakeCluster) filled(data values) values {
	if c.fills && data["d"] == "" {
		return with(data, values{"d": "auto"})
	}
	return data
}

func (c *fakeCluster) store(name string, o *fakeObject) {
	o.data = c.filled(o.data)
	c.nr++
	o.version = strconv.Itoa(c.nr)
	c.has(name, o)
}

// has notes that the cluster has an object at its version.
func (c *fakeCluster) has(name string, o *fakeObject) {
	if nr, err := strconv.Atoi(o.version); err == nil {
		c.nr = max(c.nr, nr)
	}
	c.objects[name] = o
	c.seen[name] = append(c.seen[name], maps.Clone(o.data))
}

// event is the watch event of the version an object has now.
func (c *fakeCluster) event(name, author string) Event {
	event := writtenBy(echoEvent(name, "v"), author)
	event.Operation = string(itypes.OperationUpdate)
	o := c.objects[name]
	if o == nil {
		event.Operation, event.Object = string(itypes.OperationDelete), nil
		event.ResourceVersion = strconv.Itoa(c.nr)
		return event
	}
	data := map[string]any{}
	for key, value := range o.data {
		data[key] = value
	}
	event.Object.Object["data"] = data
	event.UID, event.ResourceVersion = o.uid, o.version
	whole := event.Object.DeepCopy()
	metadata := whole.Object["metadata"].(map[string]any)
	metadata["uid"], metadata["resourceVersion"], metadata["creationTimestamp"] = o.uid, o.version, "2026-12-17T10:00:00Z"
	if o.marked {
		event.AppliedBy = AppliedBy{
			Kind:      configv1alpha3.ApplierKindFolderApplier,
			Namespace: "default",
			Name:      echoTarget,
		}
		metadata["annotations"] = map[string]any{protocol.OwnerAnnotation: "default/" + echoTarget}
	}
	event.Whole = WholeObject(whole)
	if len(event.Requests) > 0 {
		event.Requests[0].AuditID, event.Requests[0].ResourceVersion = "audit-"+o.version, o.version
	}
	return event
}

// edits sets keys of an object through the API, as author; "" takes a key away. An object that is not there is made.
func (c *fakeCluster) edits(author, name string, set values) {
	o, operation := c.objects[name], string(itypes.OperationUpdate)
	if o == nil {
		o, operation = &fakeObject{uid: fmt.Sprintf("uid-%s-%d", name, c.nr)}, string(itypes.OperationCreate)
	}
	next := *o
	next.data = with(o.data, set)
	if c.real != nil {
		c.has(name, c.real.edits(name, next.data))
	} else {
		c.store(name, &next)
	}
	event := c.event(name, author)
	event.Operation = operation
	c.undelivered = append(c.undelivered, event)
}

func with(data, set values) values {
	out := maps.Clone(data)
	if out == nil {
		out = values{}
	}
	for key, value := range set {
		if value == "" {
			delete(out, key)
		} else {
			out[key] = value
		}
	}
	return out
}

// deletes deletes an object through the API, as author.
func (c *fakeCluster) deletes(author, name string) {
	if c.real != nil {
		c.real.deletes(name)
		c.gone(author, name, c.real.now())
		return
	}
	c.gone(author, name, c.nr+1)
}

// gone notes that author deleted an object, at a version.
func (c *fakeCluster) gone(author, name string, version int) {
	uid := c.objects[name].uid
	delete(c.objects, name)
	c.nr = max(c.nr, version)
	event := c.event(name, author)
	event.UID = uid
	c.undelivered = append(c.undelivered, event)
}

// deliver has the worker see every event so far, each in a wake of its own.
func (c *fakeCluster) deliver() {
	c.t.Helper()
	events := c.undelivered
	c.undelivered = nil
	for _, event := range events {
		c.writeWindow(event)
	}
}

// pushes has somebody else push documents to the folder; nil data removes the file. The worker finds it by itself.
func (c *fakeCluster) pushes(docs map[string]values) {
	c.t.Helper()
	files := map[string]*string{}
	for name, data := range docs {
		files[echoFile(name)] = nil
		if data != nil {
			files[echoFile(name)] = new(dataDocument(name, data))
		}
	}
	c.remote.push(files, "outside: a push")
}

// asked is the one request the worker sent.
func (c *fakeCluster) asked() ApplyRequest {
	c.t.Helper()
	sent := c.requester.taken()
	require.Len(c.t, sent, 1)
	return sent[0]
}

// answers applies a request, delivers the events of it, and then gives its answer to the worker.
func (c *fakeCluster) answers(req ApplyRequest) ApplyResult {
	c.t.Helper()
	res := c.applies(req)
	c.deliver()
	req.Report(res)
	c.loop.endWake(0)
	return res
}

// retries makes the applier's next try due, and is the request of it.
func (c *fakeCluster) retries() ApplyRequest {
	c.t.Helper()
	c.echoApplier().retryAt = c.echoApplier().retryAt.Add(-applierRetryMax)
	c.loop.endWake(0)
	return c.asked()
}

// knownObject is an entry of a request's known.
type fakeKnown struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Data values `json:"data"`
}

func documentsIn(t *testing.T, files map[string][]byte) map[string]values {
	t.Helper()
	out := map[string]values{}
	for path, content := range files {
		if content == nil {
			continue
		}
		var document fakeKnown
		require.NoError(t, sigsyaml.Unmarshal(content, &document), path)
		if document.Data == nil {
			document.Data = values{}
		}
		out[document.Metadata.Name] = document.Data
	}
	return out
}

// fakeApply is one run of folder-apply, as it was asked.
type fakeApply struct {
	// before and after are the folder before the push, nil when the request does not say, and after it.
	before, after map[string]values
	// known is what the request says that Git and the cluster agree on. start is the same at before, of an object that has
	// a part of a push since, and wanted what Git wanted of it then.
	known, start, wanted map[string]fakeKnown
	reapply              map[string]bool
}

func (c *fakeCluster) readsRequest(req ApplyRequest) fakeApply {
	c.t.Helper()
	require.NoError(c.t, req.Files.Err)
	run := fakeApply{after: documentsIn(c.t, req.Files.Files), known: map[string]fakeKnown{},
		start: map[string]fakeKnown{}, wanted: map[string]fakeKnown{}, reapply: map[string]bool{}}
	if req.Files.Before != nil {
		files := maps.Clone(req.Files.Files)
		maps.Copy(files, req.Files.Before)
		run.before = documentsIn(c.t, files)
	}
	c.last = protocolSeen{before: req.Files.Before, known: map[string]json.RawMessage{}}
	read := func(raw json.RawMessage, into map[string]fakeKnown) string {
		var k fakeKnown
		require.NoError(c.t, json.Unmarshal(raw, &k))
		into[k.Metadata.Name] = k
		return k.Metadata.Name
	}
	for _, raw := range req.Files.Known {
		c.last.known[read(raw, run.known)] = raw
	}
	for _, u := range req.Files.Unfinished {
		if read(u.Known, run.start); u.Wanted != nil {
			read(u.Wanted, run.wanted)
		}
	}
	for _, ref := range req.Files.Reapply {
		run.reapply[ref.Name] = true
	}
	return run
}

// wants is what Git wants of an object that is in the folder: what the push changed, in the version that went with the
// files before it.
func (run fakeApply) wants(name string) values {
	from, passed := run.start[name]
	if !passed {
		from = run.known[name]
	}
	want := maps.Clone(from.Data)
	if want == nil {
		want = values{}
	}
	for _, key := range changedKeys(run.before[name], run.after[name]) {
		want = with(want, values{key: run.after[name][key]})
	}
	return want
}

// applies does what folder-apply does with a request, and is its answer.
//
//nolint:gocognit,cyclop // the steps of one apply, in order, as the protocol lists them
func (c *fakeCluster) applies(req ApplyRequest) ApplyResult {
	c.t.Helper()
	if c.real != nil {
		return c.real.applies(c, req)
	}
	run := c.readsRequest(req)
	res := ApplyResult{ID: req.ID, Outcome: ApplySucceeded}
	fail := func(name, why string, kept *protocol.Kept) ApplyResult {
		res.Outcome, res.Err = ApplyFailed, errors.New("v1/ConfigMap/default/"+name+" "+why)
		if kept != nil {
			res.Wrote.Kept = append(res.Wrote.Kept, *kept)
		}
		return res
	}
	names := slices.Sorted(maps.Keys(run.after))
	for _, name := range names { // the dry run asks about each of them
		if want, _, _ := c.merged(run, name); want != nil && c.refuses != nil && c.refuses(want) {
			res = fail(name, "dry run failed", c.refusedKept(run, name))
		}
	}
	if res.Outcome == ApplyFailed {
		return res
	}
	if c.between != nil {
		c.between()
	}
	for _, name := range names {
		want, kept, agreed := c.merged(run, name)
		if want != nil && c.refuses != nil && c.refuses(want) {
			return fail(name, "apply failed", c.refusedKept(run, name))
		}
		if want != nil && c.forbidden[name] {
			return fail(name, "apply failed: forbidden", nil)
		}
		if kept != nil {
			res.Wrote.Kept = append(res.Wrote.Kept, *kept)
		}
		if o := c.objects[name]; want != nil && (o == nil || !o.marked || !maps.Equal(c.filled(want), o.data)) {
			c.writes(name, want)
			res.Wrote.Written = append(res.Wrote.Written,
				protocol.Write{Object: refOfFake(name), UID: c.objects[name].uid, Version: c.objects[name].version})
		}
		if agreed != nil {
			res.Wrote.Agreed = append(res.Wrote.Agreed, c.agreedOn(name, run.known[name], agreed, run.wants(name)))
		}
	}
	c.deletesWhatLeft(run, &res.Wrote)
	return res
}

// deletesWhatLeft is the end of a run: what the push took out of the folder goes, but for what was edited.
//
//nolint:cyclop // one case for each row of the rules
func (c *fakeCluster) deletesWhatLeft(run fakeApply, wrote *AppliedWrites) {
	c.t.Helper()
	left := maps.Clone(run.before)
	for name := range run.start {
		if left == nil {
			break
		}
		if _, had := left[name]; !had {
			left[name] = nil // a run that failed made it, and then its file went again
		}
	}
	for _, name := range slices.Sorted(maps.Keys(left)) {
		if _, held := run.after[name]; held {
			continue
		}
		o := c.objects[name]
		k, followed := run.known[name]
		gone := protocol.Agreed{Object: refOfFake(name)}
		switch {
		case o == nil || k.Metadata.UID != "" && k.Metadata.UID != o.uid:
		case !o.marked && k.Metadata.UID == "":
			continue
		case followed && !maps.Equal(k.Data, o.data):
			wrote.Kept = append(wrote.Kept,
				protocol.Kept{Object: refOfFake(name), Reason: protocol.KeptNotDeleted})
			gone.Version = o.version
		default:
			if c.writing != nil {
				c.writing(name, o, nil)
			}
			c.deletes(applierUser, name)
			wrote.Deleted = append(wrote.Deleted, o.uid)
		}
		if followed {
			wrote.Agreed = append(wrote.Agreed, gone)
		}
	}
}

// agreedOn is what a run says that Git and the cluster agree on of an object since: data, and wanted before the API
// server filled in its defaults.
func (c *fakeCluster) agreedOn(name string, known fakeKnown, data, wanted values) protocol.Agreed {
	c.t.Helper()
	out := protocol.Agreed{Object: refOfFake(name), UID: known.Metadata.UID}
	if o := c.objects[name]; o != nil && (out.UID == "" || out.UID == o.uid) {
		out.UID, out.Version = o.uid, o.version
	}
	content := func(data values) json.RawMessage {
		object := fakeNamed(name)
		object.SetUID(k8stypes.UID(out.UID))
		fields := map[string]any{}
		for key, value := range data {
			fields[key] = value
		}
		object.Object["data"] = fields
		raw, err := object.MarshalJSON()
		require.NoError(c.t, err)
		return raw
	}
	if out.Content = content(data); !maps.Equal(data, wanted) {
		out.Wanted = content(wanted)
	}
	return out
}

func fakeNamed(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	u.SetNamespace("default")
	u.SetName(name)
	return u
}

func refOfFake(name string) protocol.ObjectRef {
	return protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "default", Name: name}
}

// writes is a write of the applier's.
func (c *fakeCluster) writes(name string, data values) {
	uid := fmt.Sprintf("uid-%s-%d", name, c.nr)
	if o := c.objects[name]; o != nil {
		uid = o.uid
	}
	next := &fakeObject{uid: uid, data: data, marked: true}
	if c.writing != nil {
		c.writing(name, c.objects[name], next)
	}
	c.store(name, next)
	c.undelivered = append(c.undelivered, c.event(name, applierUser))
}

// merged is what an object of the folder becomes, nil for one that stays as it is, what an edit kept of it, and what Git
// and the cluster agree on then, nil when the run does not say.
//
//nolint:cyclop // one case for each row of the protocol's tables
func (c *fakeCluster) merged(run fakeApply, name string) (values, *protocol.Kept, values) {
	o, after := c.objects[name], run.after[name]
	was, had := run.before[name]
	known, followed := run.known[name]
	_, passed := run.start[name]
	switch {
	case run.before == nil, run.reapply[name]:
		return after, nil, nil
	case had && maps.Equal(was, after) && !passed:
		if o == nil || o.marked {
			return nil, nil, nil
		}
		return o.data, nil, known.Data
	case !followed:
		return after, nil, nil
	}
	// What Git wants now is compared with what it wanted then: a value that the API server filled in is nothing to take out.
	wanted, differs := run.wanted[name]
	if !differs {
		wanted = known
	}
	draft := with(known.Data, nil)
	for _, key := range changedKeys(wanted.Data, run.wants(name)) {
		draft = with(draft, values{key: run.wants(name)[key]})
	}
	switch {
	case known.Metadata.UID != "" && o == nil:
		return nil, &protocol.Kept{Object: refOfFake(name), Reason: protocol.KeptDeleted}, draft
	case known.Metadata.UID != "" && o.uid != known.Metadata.UID:
		return nil, &protocol.Kept{Object: refOfFake(name), Reason: protocol.KeptRecreated}, draft
	case o == nil:
		return after, nil, c.filled(after)
	}
	want, lost := with(o.data, nil), []string{}
	for _, key := range changedKeys(known.Data, draft) {
		switch {
		case o.data[key] == draft[key]:
		case o.data[key] != known.Data[key]:
			lost = append(lost, "data."+key)
		default:
			want = with(want, values{key: draft[key]})
		}
	}
	// Git and the cluster agree on what the cluster has then, but for the fields that were edited.
	agreed := c.filled(want)
	for _, key := range changedKeys(known.Data, o.data) {
		agreed = with(agreed, values{key: run.wants(name)[key]})
	}
	if len(lost) == 0 {
		return want, nil, agreed
	}
	return want, &protocol.Kept{Object: refOfFake(name), Reason: protocol.KeptFieldsEdited, Fields: lost}, agreed
}

func changedKeys(a, b values) []string {
	all := maps.Clone(a)
	if all == nil {
		all = values{}
	}
	maps.Copy(all, b)
	var changed []string
	for _, key := range slices.Sorted(maps.Keys(all)) {
		if a[key] != b[key] {
			changed = append(changed, key)
		}
	}
	return changed
}

// refusedKept names an object the API server refused, when somebody edited it.
func (c *fakeCluster) refusedKept(run fakeApply, name string) *protocol.Kept {
	o := c.objects[name]
	if o == nil || maps.Equal(o.data, run.known[name].Data) {
		return nil
	}
	kept := &protocol.Kept{Object: refOfFake(name), Reason: protocol.KeptRefused}
	for _, key := range changedKeys(run.before[name], run.after[name]) {
		kept.Fields = append(kept.Fields, "data."+key)
	}
	return kept
}

// inGit is the data of a ConfigMap as main has it, and whether it does.
func (c *fakeCluster) inGit(name string) (values, bool) {
	c.t.Helper()
	content, held := c.remote.file(c.remote.tip(), echoFile(name))
	if !held {
		return nil, false
	}
	return documentsIn(c.t, map[string][]byte{name: []byte(content)})[name], true
}

// answersAll answers requests until the worker asks for nothing more.
func (c *fakeCluster) answersAll() {
	c.t.Helper()
	for range 10 {
		sent := c.requester.taken()
		if len(sent) == 0 {
			return
		}
		for _, req := range sent {
			c.answers(req)
		}
		c.loop.endWake(0)
	}
	require.Fail(c.t, "the worker keeps asking")
}

// history is the data of a ConfigMap after each commit of main since the first that has it, oldest first; nil where it
// has no file.
func (c *fakeCluster) history(name string) []values {
	c.t.Helper()
	var out []values
	for _, commit := range splitLines(gitIn(c.t, c.repoDir, "rev-list", "--reverse", "main")) {
		listed := splitLines(gitIn(c.t, c.repoDir, "ls-tree", "--name-only", "-r", commit))
		if !slices.Contains(listed, echoFile(name)) {
			if len(out) > 0 {
				out = append(out, nil)
			}
			continue
		}
		content := gitIn(c.t, c.repoDir, "show", commit+":"+echoFile(name))
		out = append(out, documentsIn(c.t, map[string][]byte{name: []byte(content)})[name])
	}
	return out
}

// gitLog is the author and the subject of the last n commits, newest first.
func (c *fakeCluster) gitLog(n int) []string {
	c.t.Helper()
	return splitLines(gitIn(c.t, c.repoDir, "log", "-"+strconv.Itoa(n), "--format=%an: %s", "main"))
}

// settled closes the windows and publishes, and requires that Git then has what the cluster runs.
func (c *fakeCluster) settled() {
	c.t.Helper()
	c.publishAny()
	for name, o := range c.objects {
		data, held := c.inGit(name)
		require.True(c.t, held, name)
		require.Equal(c.t, o.data, data, name)
	}
	for name := range c.seen {
		_, held := c.inGit(name)
		require.Equal(
			c.t,
			c.objects[name] != nil,
			held,
			"%s is in Git and not in the cluster, or the other way around",
			name,
		)
	}
	for key, o := range c.loop.followed {
		require.False(c.t, o.waits(), "%s still waits for Git", key.object.object)
	}
}

// objectOf is a version of a ConfigMap as JSON, for a message.
func objectOf(raw json.RawMessage) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	_ = u.UnmarshalJSON(raw)
	return u
}

// commitMessage is the whole message of the commit of main whose subject starts with start.
func (c *fakeCluster) commitMessage(start string) string {
	c.t.Helper()
	for _, commit := range splitLines(gitIn(c.t, c.repoDir, "rev-list", "main")) {
		message := gitIn(c.t, c.repoDir, "log", "-1", "--format=%B", commit)
		if strings.HasPrefix(message, start) {
			return message
		}
	}
	require.Fail(c.t, "no such commit", start)
	return ""
}
