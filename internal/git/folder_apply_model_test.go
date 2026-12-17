// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// folderApplyModel checks a worker whose folder folder-apply applies (applier_push.go) against what a person can see,
// while people edit, others push, applies fail halfway, and events come late. The cluster and folder-apply are those of
// folder_apply_cluster_test.go, and it shares no code with the worker. Its rules are the constants below.
//
// It plays a list of steps (folder_apply_steps_test.go). TestFolderApplyModel_Scenarios plays those of
// testdata/folder-apply, and TestFolderApplyModel_RandomStepsLoseNoEditAndNoPush makes them up.
type folderApplyModel struct {
	*fakeCluster

	// played are the steps so far, and drawn counts the values that were made up.
	played []scenarioStep
	drawn  int
	// waiting are the edits that no commit has, by object and key: the value that was set, "" for one that was taken
	// away. The key "" is the object itself: "made", or "" for one that was deleted.
	waiting map[[2]string]string
	// first are the values the fields had before the first edit that waits. Setting one again is no edit.
	first map[[2]string]string
	// setBack are the fields that were set back while the edit before it could be on its way to Git: a commit that takes
	// it back follows.
	setBack map[[2]string]bool
	// Since the last time everything settled: pushed are the last values that were pushed, files the last file of each
	// object, nil for one that was taken away, edited the fields and objects that somebody changed through the API or
	// that a rule says a push can lose, and touched the objects that somebody changed through the API at all.
	pushed  map[[2]string]string
	files   map[string]values
	edited  map[[2]string]bool
	touched map[string]bool
	// editors are the people who edited each field since then.
	editors map[[2]string][]string
	// contents is what each commit had of each object, for a push that goes back to it.
	contents map[string][]values
	// checked is the last commit that was looked at.
	checked plumbing.Hash
	// failing says the last apply failed, and afterFailure are the objects edited since its dry run: Git can get such an
	// edit beside a push that was not applied, before any API server saw the two.
	failing      bool
	applying     bool
	afterFailure map[string]bool
	// believed is what the worker thought of each object when that was last printed.
	believed map[string]string
	reach    map[string]int
}

// The rules. A failure names the one that was broken, and a scenario is made smaller as long as it breaks the same one.
const (
	ruleEditKept      = "an apply writes over no edit that Git does not have"
	ruleObjectKept    = "an apply deletes no object with an edit that Git does not have"
	ruleStaysDeleted  = "an apply does not make an object again whose deletion Git does not have"
	ruleNoRefusedPair = "the worker pushes no pair of values that the API server refuses"
	ruleOnlyEdits     = "no commit of the worker takes out what the cluster runs, unless somebody edited it"
	ruleOwnEdits      = "a commit changes only fields that its own author edited"
	ruleSettles       = "once nobody does anything, the worker comes to rest"
	ruleSameInTheEnd  = "then Git has what the cluster runs, and nothing waits"
	rulePushArrives   = "then a push that nobody edited is in the cluster"
)

// rulePrefix is what a failure starts with, for the search and for making a scenario smaller.
const rulePrefix = "BROKEN RULE: "

func (m *folderApplyModel) mustf(ok bool, rule, format string, args ...any) {
	m.t.Helper()
	if !ok {
		require.FailNow(m.t, rulePrefix+rule, append([]any{format}, args...)...)
	}
}

var folderApplyFloors = []string{
	"an edit waited while a push was applied", "an edit came between the dry run and the write", "a field was kept",
	"an object was kept", "a pair was refused", "an apply failed halfway", "an event came after the answer",
	"a push went back to what was there before", "the worker saw a part of the events",
	"a snapshot was held for the limit",
}

func scenarioObjects() []string { return []string{"one", "two", "three"} }
func scenarioKeys() []string    { return []string{"a", "b", "c", "d"} }

// refusesPair is what the API server of the model does not take: one pair of a and b in five. A value is a v and a
// number, and the numbers of a pair may not add up to a multiple of five.
func refusesPair(data values) bool {
	number := func(value string) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(value, "v"))
		return n
	}
	return data["a"] != "" && data["b"] != "" && (number(data["a"])+number(data["b"]))%5 == 0
}

func newFolderApplyModel(t *testing.T, slug string) *folderApplyModel {
	t.Helper()
	return newFolderApplyModelOn(t, slug, nil)
}

// newFolderApplyModelOn is newFolderApplyModel, on a real API server when there is one.
func newFolderApplyModelOn(t *testing.T, slug string, server *realCluster) *folderApplyModel {
	t.Helper()
	m := &folderApplyModel{waiting: map[[2]string]string{}, first: map[[2]string]string{},
		contents: map[string][]values{}, afterFailure: map[string]bool{}, believed: map[string]string{},
		reach: map[string]int{}}
	m.fakeCluster = newFakeClusterOn(t, "folder-apply-model-"+slug, map[string]values{
		"one": {"a": "v1", "b": "v2", "c": "v3", "d": "auto"}, "two": {"a": "v1", "d": "auto"},
		"three": {"c": "v3", "d": "auto"}, "idle": {"a": "v1", "d": "auto"}}, true, server)
	m.refuses = refusesPair
	m.writing = m.written
	m.checked = m.remote.tip()
	m.rested()
	for _, name := range scenarioObjects() {
		m.contents[name] = []values{m.dataAt(m.checked, name)}
	}
	return m
}

// rested forgets what only counts until everything has settled.
func (m *folderApplyModel) rested() {
	m.pushed, m.files = map[[2]string]string{}, map[string]values{}
	m.edited, m.touched, m.editors = map[[2]string]bool{}, map[string]bool{}, map[[2]string][]string{}
	m.setBack, m.afterFailure = map[[2]string]bool{}, map[string]bool{}
	clear(m.waiting)
}

// play does one step, and then looks at what the worker made of it.
func (m *folderApplyModel) play(step scenarioStep) {
	m.t.Helper()
	m.played = append(m.played, step)
	m.t.Log(step.String())
	switch step.op {
	case opEdit, opDelete:
		m.change(step)
	case opPush:
		m.push(step.docs, step.heard)
	case opSee:
		if 0 < step.count && step.count < len(m.undelivered) {
			m.reach["the worker saw a part of the events"]++
		}
		m.sees(step.count)
	case opClose:
		m.publishAny()
		m.loop.endWake(0)
	case opApply:
		m.answerOne(step, false)
	case opRetry:
		m.echoApplier().retryAt = time.Time{}
		m.loop.endWake(0)
	case opSnapshot:
		if !m.snapshotHides() {
			m.snapshot()
		}
	case opWait:
		m.waitsForTheLimit()
	case opSettle:
		m.settle()
	}
	m.follow()
	m.believes()
}

// sees has the worker see the first n events it did not see yet, all of them for a negative n.
func (m *folderApplyModel) sees(n int) {
	events := m.undelivered
	if n < 0 || n > len(events) {
		n = len(events)
	}
	m.undelivered = events[:n:n]
	m.deliver()
	m.undelivered = append(m.undelivered, events[n:]...)
}

// change is an edit or a deletion through the API. One that the API server refuses, or that changes nothing, does not
// happen.
func (m *folderApplyModel) change(step scenarioStep) {
	o := m.objects[step.name]
	if step.op == opDelete {
		if o != nil {
			m.remove(step.who, step.name, o)
		}
		return
	}
	var data values
	if o != nil {
		data = o.data
	}
	after := m.filled(with(data, values{step.key: step.value}))
	value := after[step.key]
	if o != nil && data[step.key] == value || refusesPair(after) {
		return
	}
	m.noteTouched(step.name)
	if o == nil {
		m.waiting[[2]string{step.name, ""}] = "made"
		m.edited[[2]string{step.name, ""}] = true
	}
	at := [2]string{step.name, step.key}
	if _, waits := m.waiting[at]; !waits {
		m.first[at] = data[step.key]
	}
	m.editors[at] = append(m.editors[at], step.who)
	m.edits(step.who, step.name, values{step.key: step.value})
	m.waiting[at] = value
	if m.setBack[at] = value == m.first[at]; m.setBack[at] {
		delete(m.waiting, at)
	}
	m.edited[at] = true
}

func (m *folderApplyModel) noteTouched(name string) {
	m.touched[name], m.afterFailure[name] = true, m.failing || m.applying
}

func (m *folderApplyModel) remove(who, name string, o *fakeObject) {
	m.noteTouched(name)
	m.deletes(who, name)
	for key := range o.data {
		delete(m.waiting, [2]string{name, key})
	}
	if _, held := m.inGit(name); !held || m.waiting[[2]string{name, ""}] == "made" {
		delete(m.waiting, [2]string{name, ""}) // Git does not have it, so there is nothing to take out of it
	} else {
		m.waiting[[2]string{name, ""}] = ""
	}
	m.edited[[2]string{name, ""}] = true
}

// push is a commit by somebody else, with the whole file of each object, nil for one that is taken away. heard says that
// the worker looks at the remote then.
func (m *folderApplyModel) push(docs map[string]values, heard bool) {
	m.t.Helper()
	changed := map[string]values{}
	for name, data := range docs {
		had, held := m.inGit(name)
		if held != (data != nil) || !maps.Equal(had, data) {
			changed[name] = data
		}
		if !held || data == nil {
			m.edited[[2]string{name, ""}] = true // what becomes of it depends on who touched it
		}
		for _, key := range changedKeys(had, data) {
			if m.pushed[[2]string{name, key}] = data[key]; data == nil {
				delete(m.pushed, [2]string{name, key})
			}
		}
	}
	if len(changed) > 0 {
		m.pushes(changed)
		maps.Copy(m.files, changed)
	}
	if heard {
		m.look()
	}
}

// written checks a write of the applier's: what it changes of an object is no edit that Git never had.
func (m *folderApplyModel) written(name string, before, after *fakeObject) {
	if after == nil && m.waiting[[2]string{name, ""}] == "made" {
		delete(m.waiting, [2]string{name, ""}) // somebody pushed a file of it meanwhile, and then took that away
	}
	if before == nil {
		_, waits := m.waiting[[2]string{name, ""}]
		m.mustf(!waits, ruleStaysDeleted, "%s", name)
		return
	}
	for at, value := range m.waiting {
		if at[0] != name || at[1] == "" || before.data[at[1]] != value {
			continue
		}
		m.mustf(after != nil, ruleObjectKept, "%s, with the edit %s=%q", name, at[1], value)
		m.mustf(after.data[at[1]] == value, ruleEditKept, "%s.%s", name, at[1])
	}
}

// dataAt is the data of an object's file at a commit, nil when that has no file of it.
func (m *folderApplyModel) dataAt(commit plumbing.Hash, name string) values {
	m.t.Helper()
	content, held := m.remote.file(commit, echoFile(name))
	if !held {
		return nil
	}
	return documentsIn(m.t, map[string][]byte{name: []byte(content)})[name]
}

// outsider is who the commits of somebody else are by.
const outsider = "Outside"

// follow looks at every commit since the last time: the edits it has are in Git.
func (m *folderApplyModel) follow() {
	m.t.Helper()
	commits, start := m.remote.since(m.checked), m.checked
	for i, commit := range commits {
		author, now := m.remote.commit(commit).Author.Name, map[string]values{}
		for _, name := range scenarioObjects() {
			now[name] = m.dataAt(commit, name)
			m.contents[name] = append(m.contents[name], now[name])
		}
		m.t.Logf("    commit %.7s by %s: %s", commit.String(), author, describeDocs(now))
		for _, name := range scenarioObjects() {
			m.onlyEdits(commit, author, name, m.dataAt(m.checked, name), now[name])
			// Between two commits of one push Git can hold a pair that nobody sees: only the last one counts.
			if made := m.inThisCommit(author, name, now[name]); !made && author != outsider && i == len(commits)-1 {
				refused := refusesPair(now[name]) && !refusesPair(m.dataAt(start, name)) &&
					(!m.failing || !m.afterFailure[name])
				m.mustf(!refused, ruleNoRefusedPair, "%s: %v, in a commit by %s", name, now[name], author)
			}
		}
		m.checked = commit
	}
}

// inThisCommit takes the edits of an object that a commit has from those that wait, and reports whether one of the pair
// or of the object still does, or was set back: it follows in a commit of its own, over the value that was pushed.
//
//nolint:cyclop // one case for each row of the rules
func (m *folderApplyModel) inThisCommit(author, name string, data values) bool {
	if data != nil {
		data = m.filled(data)
	}
	_, waits := m.waiting[[2]string{name, ""}]
	for at, value := range m.waiting {
		switch {
		case at[0] != name:
		case at[1] == "" && (value == "") == (data == nil) && (value == "" || author != outsider):
			delete(m.waiting, at)
		case at[1] != "" && data[at[1]] == value && (data != nil || value == ""):
			delete(m.waiting, at)
		case at[1] != "" && data != nil && author != outsider:
			m.first[at] = data[at[1]] // it has an earlier edit of the field: setting that again is no edit
		}
	}
	for _, key := range []string{"a", "b"} {
		_, edit := m.waiting[[2]string{name, key}]
		waits = waits || edit || m.setBack[[2]string{name, key}]
	}
	return waits
}

// onlyEdits requires that a commit of the worker leaves a field alone that Git has as the cluster does, and that nobody
// edited. Taking it out loses a push, also when a later commit brings it back.
func (m *folderApplyModel) onlyEdits(commit plumbing.Hash, author, name string, before, after values) {
	m.t.Helper()
	o := m.objects[name]
	if author == outsider || before == nil || after == nil || o == nil {
		return
	}
	for _, key := range changedKeys(before, after) {
		// The operator's own commits hold what no event told it of, and an object that was made again is written whole. So is
		// the data of one whose file has none (fieldmerge.Change.Apply).
		own := len(before) == 0 || !slices.Contains([]string{alice, bob}, author) || m.edited[[2]string{name, ""}] ||
			slices.Contains(m.editors[[2]string{name, key}], author)
		m.mustf(own, ruleOwnEdits, "commit %.7s by %s changes %s.%s from %q to %q", commit.String(), author, name, key,
			before[key], after[key])
		m.mustf(
			before[key] != o.data[key] || m.edited[[2]string{name, key}],
			ruleOnlyEdits,
			"commit %.7s by %s changes %s.%s from %q to %q",
			commit.String(),
			author,
			name,
			key,
			before[key],
			after[key],
		)
	}
}

// believes prints what the worker thinks of each object, where that changed: a failure mostly starts with a wrong
// answer to that, long before the check that fails.
func (m *folderApplyModel) believes() {
	m.t.Helper()
	for _, o := range m.loop.followed {
		versions := []string{fmt.Sprintf("agreed %v", o.agreed.decoded()["data"])}
		for _, cut := range o.cuts {
			versions = append(versions, fmt.Sprintf("commit %v", cut.version.decoded()["data"]))
		}
		now := strings.Join(append(versions, fmt.Sprintf("live %v", o.live.decoded()["data"])), ", ")
		if name := o.identifier.Name; m.believed[name] != now {
			m.believed[name] = now
			m.t.Logf("        the worker has of %s: %s", name, now)
		}
	}
}

// answerOne answers the request that is out, when there is one, with whatever the step says can happen in an apply. A
// calm one succeeds, unless the API server refuses a pair.
func (m *folderApplyModel) answerOne(step scenarioStep, calm bool) bool {
	m.t.Helper()
	sent := m.requester.taken()
	if len(sent) == 0 {
		return false
	}
	require.Len(m.t, sent, 1)
	if len(m.waiting) > 0 && sent[0].Reason == configv1alpha3.ApplyReasonForeignCommit {
		m.reach["an edit waited while a push was applied"]++
	}
	m.forbidden = map[string]bool{}
	if step.forbid != "" {
		m.forbidden[step.forbid] = true
	}
	m.between = nil
	if during := step.during; during != nil {
		m.between = func() {
			m.between = nil
			m.change(*during)
			m.reach["an edit came between the dry run and the write"]++
		}
	}
	m.applying, m.afterFailure = true, map[string]bool{}
	res := m.applies(sent[0])
	m.between, m.applying, m.failing = nil, false, res.Outcome == ApplyFailed
	m.t.Logf("    the apply of %.7s (%s): %s, kept %v, wrote %v", sent[0].Commit, sent[0].Reason, res.Outcome,
		res.Wrote.Kept, res.Wrote.Written)
	if !m.failing {
		m.bothHave(plumbing.NewHash(sent[0].Commit))
	}
	m.noteKept(res)
	switch {
	case calm, !step.late:
		m.deliver()
	case len(m.undelivered) > 0:
		m.reach["an event came after the answer"]++
	}
	sent[0].Report(res)
	m.loop.endWake(0)
	m.follow()
	return true
}

// bothHave takes the edits from those that wait which the commit that was applied has too, because somebody pushed the same:
// a push that comes after that commit is a newer change, and wins from them.
func (m *folderApplyModel) bothHave(commit plumbing.Hash) {
	m.t.Helper()
	for _, name := range scenarioObjects() {
		o, data := m.objects[name], m.dataAt(commit, name)
		if data != nil {
			data = m.filled(data)
		} else if o == nil {
			delete(m.waiting, [2]string{name, ""})
		}
		for at, value := range m.waiting {
			if o != nil && data != nil && at[0] == name && at[1] != "" && data[at[1]] == value &&
				o.data[at[1]] == value {
				delete(m.waiting, at)
				m.setBack[at] = true // the commits of the edits before it can still be on their way
			}
		}
	}
}

// noteKept notes what an apply did not do of the push.
func (m *folderApplyModel) noteKept(res ApplyResult) {
	if m.failing && len(res.Wrote.Written) > 0 {
		m.reach["an apply failed halfway"]++
	}
	for _, kept := range res.Wrote.Kept {
		name := kept.Object.Name
		switch kept.Reason {
		case protocol.KeptFieldsEdited:
			m.reach["a field was kept"]++
		case protocol.KeptRefused:
			m.reach["a pair was refused"]++
			for _, key := range scenarioKeys() {
				m.edited[[2]string{name, key}] = true // the push to it is taken back
			}
		case protocol.KeptNotDeleted, protocol.KeptDeleted, protocol.KeptRecreated:
			m.reach["an object was kept"]++
		}
	}
}

// waitsForTheLimit lets the time pass after which the worker asks for a snapshot although Git is ahead of the cluster.
func (m *folderApplyModel) waitsForTheLimit() {
	for key, since := range m.loop.snapshotHeldSince {
		m.loop.snapshotHeldSince[key] = since.Add(-snapshotHoldLimit)
		m.reach["a snapshot was held for the limit"]++
	}
	m.loop.endWake(0)
}

// snapshotHides reports whether a snapshot taken now would not tell of something that happened, which the docs list: with
// PruneOnEvent, a deletion leaves the file in Git.
func (m *folderApplyModel) snapshotHides() bool {
	return slices.ContainsFunc(m.undelivered, func(event Event) bool { return event.Object == nil })
}

// correct has somebody push a value that fits, to each object whose file holds a pair the API server refuses. An apply
// that failed can have put an edit beside a push, and nobody but a person can say which of the two goes.
func (m *folderApplyModel) correct() {
	m.t.Helper()
	docs := map[string]values{}
	for _, name := range scenarioObjects() {
		data, _ := m.inGit(name)
		for nr := 900; refusesPair(data); nr++ {
			data = with(data, values{"a": "v" + strconv.Itoa(nr)})
			docs[name] = data
		}
	}
	if len(docs) > 0 {
		m.t.Logf("    somebody corrects %s", describeDocs(docs))
		m.push(docs, false)
		for name := range docs {
			m.edited[[2]string{name, "a"}] = true
		}
	}
}

// settle lets everything that is left to do happen, without more trouble, and requires that it ends well.
func (m *folderApplyModel) settle() {
	m.t.Helper()
	for quiet, round := 0, 0; quiet < 3; round++ {
		m.mustf(round < 60, ruleSettles, "the worker and the applier keep asking each other")
		if round > 20 {
			m.correct()
		}
		m.deliver()
		if m.snapshotAsked {
			m.t.Log("    a fresh snapshot, as the worker asked")
			m.snapshot()
			quiet = 0
		}
		m.look()
		m.publishAny()
		m.echoApplier().retryAt = time.Time{}
		m.loop.endWake(0)
		m.follow()
		if m.answerOne(scenarioStep{op: opApply}, true) {
			quiet = 0
		} else {
			quiet++
		}
	}
	m.believes()
	m.endsWell()
	m.rested()
}

// endsWell checks the rules for when nothing is left to do.
func (m *folderApplyModel) endsWell() {
	m.t.Helper()
	for _, name := range scenarioObjects() {
		git, held := m.inGit(name)
		o := m.objects[name]
		m.mustf(held == (o != nil), ruleSameInTheEnd, "%s is in Git: %v, and in the cluster: %v", name, held, o != nil)
		if o != nil {
			m.mustf(
				maps.Equal(m.filled(git), o.data),
				ruleSameInTheEnd,
				"%s is %v in Git, and %v in the cluster",
				name,
				git,
				o.data,
			)
		}
		if file, was := m.files[name]; was && !m.touched[name] {
			m.mustf((file == nil) == (o == nil) && (o == nil || maps.Equal(m.filled(file), o.data)), rulePushArrives,
				"somebody pushed %v to %s, and nobody else touched it", file, name)
		}
	}
	for _, o := range m.loop.followed {
		m.mustf(!o.waits(), ruleSameInTheEnd, "the worker thinks that %s waits", o.identifier.Name)
	}
	for at, value := range m.pushed {
		if !m.edited[at] && !m.edited[[2]string{at[0], ""}] {
			want := m.filled(values{at[1]: value})[at[1]]
			m.mustf(m.objects[at[0]].data[at[1]] == want, rulePushArrives, "%s.%s=%q", at[0], at[1], value)
		}
	}
}

// draw makes up the next step.
func (m *folderApplyModel) draw(rnd *rand.Rand) scenarioStep {
	pick := func(from ...string) string { return from[rnd.Intn(len(from))] }
	switch n := rnd.Intn(24); {
	case n < 7:
		return m.drawChange(rnd)
	case n < 10:
		return m.drawPush(rnd)
	case n < 14:
		count := -1
		if rnd.Intn(2) == 0 {
			count = 1 + rnd.Intn(2)
		}
		return scenarioStep{op: opSee, count: count}
	case n < 16:
		return scenarioStep{op: opClose}
	case n < 19:
		step := scenarioStep{op: opApply, late: rnd.Intn(3) == 0}
		if rnd.Intn(3) == 0 {
			step.forbid = pick(scenarioObjects()...)
		}
		if rnd.Intn(2) == 0 {
			during := m.drawChange(rnd)
			step.during = &during
		}
		return step
	case n < 21:
		return scenarioStep{op: opRetry}
	}
	if rnd.Intn(3) == 0 {
		return scenarioStep{op: opWait}
	}
	return scenarioStep{op: opSnapshot}
}

func (m *folderApplyModel) drawValue() string {
	m.drawn++
	return "v" + strconv.Itoa(10+m.drawn)
}

func (m *folderApplyModel) drawChange(rnd *rand.Rand) scenarioStep {
	name, who := scenarioObjects()[rnd.Intn(3)], []string{alice, bob}[rnd.Intn(2)]
	o := m.objects[name]
	if o != nil && rnd.Intn(8) == 0 {
		return scenarioStep{op: opDelete, who: who, name: name}
	}
	key := scenarioKeys()[rnd.Intn(4)]
	if o != nil && o.data[key] != "" && rnd.Intn(4) == 0 {
		return scenarioStep{op: opEdit, who: who, name: name, key: key}
	}
	return scenarioStep{op: opEdit, who: who, name: name, key: key, value: m.drawValue()}
}

// drawPush changes one or two files, each in one field. Each file is one that the API server takes by itself, and one push in four goes back
// to what a file was before.
func (m *folderApplyModel) drawPush(rnd *rand.Rand) scenarioStep {
	step := scenarioStep{op: opPush, docs: map[string]values{}, heard: rnd.Intn(3) > 0}
	back := rnd.Intn(4) == 0
	for range 1 + rnd.Intn(2) {
		name := scenarioObjects()[rnd.Intn(3)]
		data, held := m.inGit(name)
		if was := m.contents[name]; back {
			if old := was[max(0, len(was)-2-rnd.Intn(3))]; !refusesPair(old) {
				step.docs[name] = old
				m.reach["a push went back to what was there before"]++
			}
			continue
		}
		if held && rnd.Intn(8) == 0 {
			step.docs[name] = nil
			continue
		}
		key := scenarioKeys()[rnd.Intn(4)]
		if refusesPair(data) {
			key = "a" // an edit made the pair since: only a change of it is one the API server takes
		}
		next := with(data, values{key: m.drawValue()})
		if rnd.Intn(5) == 0 {
			next = with(data, values{key: ""})
		}
		for refusesPair(next) {
			next = with(data, values{key: m.drawValue()})
		}
		step.docs[name] = next
	}
	return step
}
