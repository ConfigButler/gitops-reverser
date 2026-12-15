// SPDX-License-Identifier: Apache-2.0

// Package judge is the caller's side of folder-apply's report (docs/future/folder-apply-plan.md, "Telling
// the applier's writes from edits"): it decides, for each version of an object the
// watch delivers, whether it is the applier's write or an edit. It knows the protocol and nothing
// of the applier's code.
//
// The rule the design rests on: no version goes from held or unknown to edit by default. A write of
// the applier's mirrored as an edit would also cancel the Repair of the edit it reverted.
package judge

import (
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Author is who wrote one version.
type Author string

const (
	// AuthorApplier is the applier's write; it is not mirrored.
	AuthorApplier Author = "applier"
	// AuthorEdit is anyone else's; it is mirrored, with its author from audit where there is one.
	AuthorEdit Author = "edit"
)

// Rule says how a verdict was reached, for diagnostics and tests.
type Rule string

const (
	// RuleInSet says the version's (uid, resourceVersion) is one the applier reported writing.
	RuleInSet Rule = "in-set"
	// RulePruned says the version is of a uid the applier reported deleting.
	RulePruned Rule = "pruned"
	// RuleNotInSet says no attempt holds the object, or its attempt reported its write or ended,
	// and this version is not one it wrote.
	RuleNotInSet Rule = "not-in-set"
	// RuleContentMatch says the write was unknown, and this is the first version after the one
	// read that carries every value the dry run expected.
	RuleContentMatch Rule = "content-match"
	// RuleContentDiffers says the write was unknown, and this version lacks a value the dry run
	// expected.
	RuleContentDiffers Rule = "content-differs"
	// RuleContentLater says the write was unknown, and this version comes after the one the
	// content rule took as the applier's: that write is first after the version read, so a later
	// one is someone else's.
	RuleContentLater Rule = "content-later"
	// RuleBeforeRead says the write was unknown, and this version is the one it was sent at or an
	// earlier one: it was there before the write, so it is someone else's whatever it carries.
	RuleBeforeRead Rule = "before-read"
)

// Verdict is the judgement of one version.
type Verdict struct {
	Object  protocol.ObjectRef
	UID     string
	Version string
	Deleted bool
	Author  Author
	Rule    Rule
}

type objectKey struct {
	group, kind, namespace, name string
}

func keyOfRef(r protocol.ObjectRef) objectKey {
	group := ""
	if i := strings.IndexByte(r.APIVersion, '/'); i >= 0 {
		group = r.APIVersion[:i]
	}
	return objectKey{group: group, kind: r.Kind, namespace: r.Namespace, name: r.Name}
}

// refKey is the key of the object an event names; the zero key for an event that names none.
func refKey(ref *protocol.ObjectRef) objectKey {
	if ref == nil {
		return objectKey{}
	}
	return keyOfRef(*ref)
}

func refOf(obj *unstructured.Unstructured) protocol.ObjectRef {
	return protocol.ObjectRef{
		APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(),
	}
}

type uidVersion struct{ uid, version string }

// pending is an object whose versions are held: the running attempt has not reported it yet, or a
// write of an attempt, this one or an earlier one, may have landed with no answer.
type pending struct {
	ref  protocol.ObjectRef
	held []held
	// current: the running attempt holds the object until it reports the object's write or delete,
	// or ends.
	current bool
	// readVersion and expect are the running attempt's plan for the object.
	readVersion string
	expect      map[string]string
	// unknowns are the writes that may have landed with no answer. Only the content rule decides
	// them, once the object is settled.
	unknowns []*unknownWrite
	// settled: the dispatcher read the object after the last attempt that left it unknown, at
	// settleAt ("" when absent). The content rule decides once the watch has delivered that version
	// and every unknown's expected values are known.
	settled  bool
	settleAt string
}

// unknownWrite is one write that may have landed with no answer.
type unknownWrite struct {
	// attempt counts the attempt it is of; request is that attempt's request id, whose plan gives
	// its expected values when its report carried none.
	attempt int
	request string
	// readVersion is the version the write was sent at; expect, the values it leaves, hashed with
	// key, its request's.
	readVersion string
	expect      map[string]string
	key         []byte
	// lost: the applier reported it unknown. Otherwise the report broke off before the object's
	// write was reported, and the run's record can still clear it.
	lost  bool
	found bool
}

type held struct {
	obj     *unstructured.Unstructured
	deleted bool
}

// Judge judges the versions of one applier's objects. Methods are safe for concurrent use: the
// report and the watch arrive on goroutines of their own.
type Judge struct {
	mu sync.Mutex
	// set holds the versions the applier reported writing until the watch delivers them, or a relist
	// lists their object: an answer can arrive before its event. Each names its object.
	set map[uidVersion]objectKey
	// pruned holds the uids the applier deleted: every later version of one, a finalizer removed
	// included, is the applier's, until its deletion is delivered or a relist no longer lists it.
	pruned map[string]objectKey
	// pending holds every object whose versions are held: the running attempt's, and those an
	// earlier attempt left undecided.
	pending map[objectKey]*pending
	// running says an attempt has begun and not ended; attempt counts attempts, and request and
	// key are the running one's.
	running bool
	attempt int
	request string
	key     []byte
	// holdAll: the running attempt holds every object the watch delivers a version of, not only
	// those it began with (BeginAll).
	holdAll bool
	// keyLost: the running attempt follows a run whose request key is gone, the operator having
	// restarted since it was sent (Resume). Its key is a new one, so an expected value hashed with the
	// run's key cannot be checked: a plan of the same commit made with the new key gives them.
	keyLost bool
	// following: an attempt's report broke off and its run is not known to have ended. The run can
	// still write any object, so an object the watch delivers a version of meanwhile is held, as the
	// attempt held it (followAll: every object; otherwise a deletion), until the run's record or end
	// decides it.
	following bool
	followAll bool
	out       func(Verdict)
}

// New makes a judge that sends each verdict to out, in the order it reaches them.
func New(out func(Verdict)) *Judge {
	return &Judge{
		set: map[uidVersion]objectKey{}, pruned: map[string]objectKey{}, pending: map[objectKey]*pending{}, out: out,
	}
}

// Begin starts an attempt, the request with this id, over the objects the commit's build holds,
// which the operator knows from its own graph: each is held from now until its write is reported
// or the attempt ends. Holding them from the start, not from their plan events, matters: the report
// and the watch are separate connections, and a write's watch event can overtake the plan line that
// announced it. A deletion during the attempt is held too, whatever object it is of: a prune
// deletes objects the build no longer holds, and its event can overtake its plan line the same way.
// key is the request's ExpectKey.
//
// An object an earlier attempt left undecided stays held, with what it held: the new attempt does
// not decide it, and its versions are never judged by default. An attempt that never ended leaves
// every object it still held unknown, as a report that broke off does.
func (j *Judge) Begin(request string, objects []protocol.ObjectRef, key []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.beginLocked(request, objects, key, false)
}

func (j *Judge) beginLocked(request string, objects []protocol.ObjectRef, key []byte, holdAll bool) {
	if j.running {
		j.brokenLocked()
	}
	for k, p := range j.pending {
		p.current = false
		j.releaseIfDone(k, p)
	}
	j.attempt++
	j.running, j.request, j.key, j.holdAll, j.keyLost = true, request, key, holdAll, false
	j.following, j.followAll = false, false
	for _, ref := range objects {
		j.hold(keyOfRef(ref), ref)
	}
}

// Resume starts an attempt as BeginAll does, for a run an earlier process of the operator asked for
// and did not see end: request is that run's id, and key a new one, since the run's own key was lost
// with that process. Every object the watch delivers a version of is held until the run's record
// decides it. An expected value of the record held as a hash cannot be checked with key, so it is
// left out: the object's unknown write waits for a plan of the same commit, made with key.
func (j *Judge) Resume(request string, key []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.beginLocked(request, nil, key, true)
	j.keyLost = true
}

// BeginAll starts an attempt as Begin does, for a caller that does not know the objects of the
// commit's build: every object the watch delivers a version of while the attempt runs is held, until
// the attempt reports its write or delete, or ends. An edit made meanwhile waits for the attempt; it
// would wait as long anyway, since nothing is pushed while an apply runs.
func (j *Judge) BeginAll(request string, key []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.beginLocked(request, nil, key, true)
}

// hold makes the running attempt hold an object, keeping what an earlier attempt left of it.
func (j *Judge) hold(k objectKey, ref protocol.ObjectRef) *pending {
	p, ok := j.pending[k]
	if !ok {
		p = &pending{ref: ref}
		j.pending[k] = p
	}
	p.current, p.readVersion, p.expect = true, "", nil
	return p
}

// Report takes one event of the report.
func (j *Judge) Report(ev protocol.Event) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if ev.Event == protocol.EventEnd {
		j.endLocked()
		return
	}
	j.reportLocked(ev)
}

// reportLocked takes one event of the report other than its end.
func (j *Judge) reportLocked(ev protocol.Event) {
	if j.keyLost && protocol.Hashed(ev.Expect) {
		// Hashed with a key this process never had: left for a plan made with the attempt's key.
		ev.Expect = nil
	}
	switch ev.Event {
	case protocol.EventPlan:
		j.planned(ev)
	case protocol.EventWrite:
		j.set[uidVersion{ev.UID, ev.Version}] = refKey(ev.Object)
		j.reported(ev.Object)
	case protocol.EventTake:
		// The applier's version, and not its last of the object: the object's write follows, so its
		// versions stay held.
		j.set[uidVersion{ev.UID, ev.Version}] = refKey(ev.Object)
	case protocol.EventUnknown:
		j.lostAnswer(ev)
	case protocol.EventDelete:
		j.pruned[ev.UID] = refKey(ev.Object)
		j.reported(ev.Object)
	case protocol.EventEnd:
	}
}

func (j *Judge) planned(ev protocol.Event) {
	if ev.Object == nil || !j.running || ev.Action == protocol.ActionSkip {
		return
	}
	k := keyOfRef(*ev.Object)
	p, ok := j.pending[k]
	if !ok {
		p = j.hold(k, *ev.Object)
	}
	if u := p.unknownOf(j.attempt); u != nil {
		// The report broke off and the record carries the plan: the unknown write is this one.
		u.readVersion, u.expect = ev.ReadVersion, ev.Expect
		return
	}
	if p.current {
		p.readVersion, p.expect = ev.ReadVersion, ev.Expect
	}
}

// unknownOf is the object's unknown write of attempt n, or nil.
func (p *pending) unknownOf(n int) *unknownWrite {
	for _, u := range p.unknowns {
		if u.attempt == n {
			return u
		}
	}
	return nil
}

// reported releases an object whose write or delete the running attempt reported: that answer
// clears a broken report's doubt about it too, but not a lost answer.
func (j *Judge) reported(ref *protocol.ObjectRef) {
	if ref == nil {
		return
	}
	k := keyOfRef(*ref)
	p, ok := j.pending[k]
	if !ok {
		return
	}
	p.dropBroken(j.attempt)
	p.current = false
	j.releaseIfDone(k, p)
}

// dropBroken forgets the doubt a broken report of attempt n left about the object.
func (p *pending) dropBroken(n int) {
	out := p.unknowns[:0]
	for _, u := range p.unknowns {
		if u.attempt != n || u.lost {
			out = append(out, u)
		}
	}
	p.unknowns = out
}

func (j *Judge) lostAnswer(ev protocol.Event) {
	if ev.Object == nil || !j.running {
		return
	}
	k := keyOfRef(*ev.Object)
	p, ok := j.pending[k]
	if !ok {
		p = j.hold(k, *ev.Object)
	}
	u := p.unknownOf(j.attempt)
	if u == nil {
		u = &unknownWrite{
			attempt: j.attempt, request: j.request, key: j.key, readVersion: p.readVersion, expect: p.expect,
		}
		p.unknowns = append(p.unknowns, u)
	}
	if u.readVersion != ev.ReadVersion {
		// The plan was made at another version than the lost write was sent at, so it does not
		// describe that write: an applier that sends a write again at a new version plans it again
		// first. Without that plan, the unknown event's own values are the ones of the write.
		u.expect = nil
	}
	u.readVersion, u.lost = ev.ReadVersion, true
	if len(u.expect) == 0 {
		// A run with no dry run before its writes expects the values of one made after the loss.
		u.expect = ev.Expect
	}
	p.current, p.settled = false, false
}

// Broken marks the report as broken off. Every object the attempt still holds becomes unknown:
// lines in flight when it broke are lost, so an object with no plan event may still have been
// written. Record or Settle decides each one.
func (j *Judge) Broken() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.brokenLocked()
}

func (j *Judge) brokenLocked() {
	for _, p := range j.pending {
		if !p.current {
			continue
		}
		p.unknowns = append(p.unknowns, &unknownWrite{
			attempt: j.attempt, request: j.request, key: j.key, readVersion: p.readVersion, expect: p.expect,
		})
		p.current, p.settled = false, false
	}
	if j.running {
		j.following, j.followAll = true, j.holdAll
	}
	j.running = false
}

// Over says the run of a broken report has ended, with no record of it to take: nothing it does
// can land any more, so a version the watch delivers from now on is judged as any other. What it
// left unknown stays so, for Settle.
func (j *Judge) Over() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.following = false
}

// Record takes the applier's record of the run after the report broke off. A record carries every
// plan event before the writes it announces, so an object it has no plan for was never written by
// the run, and is released. A record that ends (the applier carried on) decides every object; one
// that does not (the applier died) leaves the planned objects with no write to Settle.
func (j *Judge) Record(run protocol.Run) {
	planned := map[objectKey]bool{}
	ended := false
	for _, ev := range run.Events {
		if ev.Object != nil && ev.Event == protocol.EventPlan {
			planned[keyOfRef(*ev.Object)] = true
		}
		if ev.Event == protocol.EventEnd {
			ended = true
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	// The record is the broken attempt's: replay it as its report.
	running := j.running
	j.running = true
	for _, ev := range run.Events {
		j.reportLocked(ev)
	}
	j.running = running
	if !running {
		// The record's objects with no write in it stay unknown, as the broken report left them.
		j.brokenLocked()
	}
	for k, p := range j.pending {
		if ended || !planned[k] {
			p.dropBroken(j.attempt)
			j.releaseIfDone(k, p)
		}
	}
	if ended {
		j.endLocked()
	}
	// Ended, or the applier died in it: the run writes nothing more either way.
	j.following = false
}

// Unknown lists the objects whose write may have landed with no answer and that are not settled
// yet. The dispatcher reads each one and calls Settle with what it read.
func (j *Judge) Unknown() []protocol.ObjectRef {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []protocol.ObjectRef
	for _, p := range j.pending {
		if len(p.unknowns) > 0 && !p.settled {
			out = append(out, p.ref)
		}
	}
	return out
}

// NeedExpect lists, by request id, the unknown objects with no expected values: a run that sends
// no dry run before its writes, whose report broke off. The dispatcher gets them with a plan of
// that request's commit, and passes each to Expect. Until then they stay held.
func (j *Judge) NeedExpect() map[string][]protocol.ObjectRef {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := map[string][]protocol.ObjectRef{}
	for _, p := range j.pending {
		for _, u := range p.unknowns {
			if len(u.expect) == 0 {
				out[u.request] = append(out[u.request], p.ref)
			}
		}
	}
	return out
}

// Expect gives an unknown write of the request with this id the values a write of the applier's
// leaves, from a plan of the same commit.
func (j *Judge) Expect(request string, ref protocol.ObjectRef, expect map[string]string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := keyOfRef(ref)
	p, ok := j.pending[k]
	if !ok {
		return
	}
	for _, u := range p.unknowns {
		if u.request == request && len(u.expect) == 0 {
			u.expect = expect
		}
	}
	j.tryDecide(k, p)
}

// Holding reports whether any object is still held.
func (j *Judge) Holding() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.pending) > 0
}

// Settle decides an unknown object once the watch has delivered liveVersion, the version the
// dispatcher read after the attempt: by then every write of the attempt that landed has been
// delivered. An empty liveVersion means the object is gone or was never created.
func (j *Judge) Settle(ref protocol.ObjectRef, liveVersion string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := keyOfRef(ref)
	p, ok := j.pending[k]
	if !ok || len(p.unknowns) == 0 {
		return
	}
	p.settled, p.settleAt = true, liveVersion
	j.tryDecide(k, p)
}

// tryDecide decides an unknown object by content once the running attempt no longer holds it, it
// is settled, every unknown write's expected values are known, and the watch has delivered the
// version read. Nothing landed after the version read when the object is still at it, or absent:
// then no held version is the applier's write.
func (j *Judge) tryDecide(k objectKey, p *pending) {
	if p.current || !p.settled {
		return
	}
	for _, u := range p.unknowns {
		if len(u.expect) == 0 {
			return
		}
	}
	switch {
	case p.settleAt == p.lastReadVersion():
		// Still where the last write was sent, or never created: nothing landed after it.
	case p.settleAt == "":
		// The object existed and is gone: decide once the watch delivered its deletion, so every
		// version before it is held.
		if !p.heldDeletion() {
			return
		}
	case !p.heldVersion(p.settleAt):
		return
	}
	j.decideByContent(k, p)
}

// lastReadVersion is the version the object's last unknown write was sent at.
func (p *pending) lastReadVersion() string {
	if len(p.unknowns) == 0 {
		return ""
	}
	return p.unknowns[len(p.unknowns)-1].readVersion
}

func (p *pending) heldDeletion() bool {
	for _, h := range p.held {
		if h.deleted {
			return true
		}
	}
	return false
}

func (p *pending) heldVersion(version string) bool {
	for _, h := range p.held {
		if h.obj.GetResourceVersion() == version {
			return true
		}
	}
	return false
}

// Observe takes one watch event.
func (j *Judge) Observe(t watch.EventType, obj *unstructured.Unstructured) {
	j.mu.Lock()
	defer j.mu.Unlock()
	deleted := t == watch.Deleted
	uid, version := string(obj.GetUID()), obj.GetResourceVersion()
	k := keyOfRef(refOf(obj))

	if p, ok := j.pending[k]; ok {
		p.held = append(p.held, held{obj: obj.DeepCopy(), deleted: deleted})
		if len(p.unknowns) > 0 && p.settled && (version == p.settleAt || (deleted && p.settleAt == "")) {
			j.tryDecide(k, p)
		}
		return
	}
	if j.holdNew(k, obj, deleted) {
		return
	}
	j.judgeLocked(refOf(obj), uid, version, deleted)
}

// holdNew holds a version of an object nothing holds yet, when a run may have written it, and
// reports whether it did.
func (j *Judge) holdNew(k objectKey, obj *unstructured.Unstructured, deleted bool) bool {
	gone := deleted || obj.GetDeletionTimestamp() != nil
	switch {
	case j.running && (j.holdAll || gone):
		// Maybe a write or a prune of the attempt whose plan line has not arrived: held until it is
		// reported or the attempt ends.
		p := j.hold(k, refOf(obj))
		p.held = append(p.held, held{obj: obj.DeepCopy(), deleted: deleted})
		return true
	case j.following && (j.followAll || gone):
		j.holdFollowed(k, obj, deleted)
		return true
	}
	return false
}

// holdFollowed holds a version of an object the watch delivers while a run whose report broke off
// may still be going: maybe its write or its prune. The object is unknown, as those it held when it
// broke, until the run's record or the content decides it.
func (j *Judge) holdFollowed(k objectKey, obj *unstructured.Unstructured, deleted bool) {
	p := &pending{ref: refOf(obj)}
	p.unknowns = append(p.unknowns, &unknownWrite{attempt: j.attempt, request: j.request, key: j.key})
	p.held = append(p.held, held{obj: obj.DeepCopy(), deleted: deleted})
	j.pending[k] = p
}

// judgeLocked judges a version no attempt holds.
func (j *Judge) judgeLocked(ref protocol.ObjectRef, uid, version string, deleted bool) {
	v := Verdict{Object: ref, UID: uid, Version: version, Deleted: deleted, Author: AuthorEdit, Rule: RuleNotInSet}
	_, inSet := j.set[uidVersion{uid, version}]
	_, pruned := j.pruned[uid]
	switch {
	case inSet:
		delete(j.set, uidVersion{uid, version})
		v.Author, v.Rule = AuthorApplier, RuleInSet
	case pruned:
		v.Author, v.Rule = AuthorApplier, RulePruned
		if deleted {
			delete(j.pruned, uid)
		}
	}
	j.out(v)
}

// releaseIfDone ends the hold on an object the running attempt no longer holds: with no unknown
// write, its held versions are judged as any other; with one, the content rule may decide now.
func (j *Judge) releaseIfDone(k objectKey, p *pending) {
	if p.current {
		return
	}
	if len(p.unknowns) > 0 {
		j.tryDecide(k, p)
		return
	}
	delete(j.pending, k)
	for _, h := range p.held {
		j.judgeLocked(refOf(h.obj), string(h.obj.GetUID()), h.obj.GetResourceVersion(), h.deleted)
	}
}

// endLocked ends the attempt as an end event does: every object it still holds is released, and
// every unknown one waits for the content rule.
func (j *Judge) endLocked() {
	for k, p := range j.pending {
		p.current = false
		j.releaseIfDone(k, p)
	}
	j.running = false
}

// decideByContent decides an unknown object's held versions. Each unknown write is the first
// version after the one it was sent at that carries every value it expected; every other version is
// an edit. A version in the set is the applier's whatever its content: the run's record can still
// arrive.
func (j *Judge) decideByContent(k objectKey, p *pending) {
	delete(j.pending, k)
	firsts := make([]int, len(p.unknowns))
	for i, u := range p.unknowns {
		firsts[i] = p.firstAfter(u.readVersion)
	}
	for i, h := range p.held {
		uid, version := string(h.obj.GetUID()), h.obj.GetResourceVersion()
		v := Verdict{Object: refOf(h.obj), UID: uid, Version: version, Deleted: h.deleted}
		_, inSet := j.set[uidVersion{uid, version}]
		_, pruned := j.pruned[uid]
		switch {
		case inSet:
			delete(j.set, uidVersion{uid, version})
			v.Author, v.Rule = AuthorApplier, RuleInSet
		case pruned:
			v.Author, v.Rule = AuthorApplier, RulePruned
		default:
			v.Author, v.Rule = p.byContent(i, h, firsts)
		}
		j.out(v)
	}
}

// byContent judges held version i against the unknown writes: the applier's when it is the first
// match after the version one of them was sent at, an edit otherwise.
func (p *pending) byContent(i int, h held, firsts []int) (Author, Rule) {
	rule := RuleBeforeRead
	for n, u := range p.unknowns {
		if i < firsts[n] {
			continue
		}
		if u.found {
			if rule == RuleBeforeRead {
				rule = RuleContentLater
			}
			continue
		}
		if !h.deleted && protocol.Matches(h.obj, u.expect, u.key) {
			u.found = true
			return AuthorApplier, RuleContentMatch
		}
		rule = RuleContentDiffers
	}
	return AuthorEdit, rule
}

// firstAfter is the index of the first held version that can be a write sent at readVersion: the
// one after it. That version and every one before it were there before the write. A version read
// before the attempt began is not held, and every held version is after it.
func (p *pending) firstAfter(readVersion string) int {
	if readVersion == "" {
		return 0
	}
	for i := len(p.held) - 1; i >= 0; i-- {
		if p.held[i].obj.GetResourceVersion() == readVersion {
			return i + 1
		}
	}
	return 0
}

// Relist takes a relist of the applied cluster: a snapshot, which is judged as one, so the
// versions it shows need no verdict of the judge's. Every recorded version of an object it lists
// leaves the set, since its event will not be delivered after the list; so does every recorded
// version, and every pruned uid, of an object inScope names and the list does not hold: it is gone,
// and its deletion was delivered before the list or never will be. listed holds the uids the relist
// lists; inScope names the objects the relist covers, nil for a relist whose scope is not one kind.
func (j *Judge) Relist(inScope func(group, kind, namespace string) bool, listed map[string]bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	covers := func(k objectKey) bool { return inScope != nil && inScope(k.group, k.kind, k.namespace) }
	for uv, k := range j.set {
		if listed[uv.uid] || covers(k) {
			delete(j.set, uv)
		}
	}
	for uid, k := range j.pruned {
		if !listed[uid] && covers(k) {
			delete(j.pruned, uid)
		}
	}
}
