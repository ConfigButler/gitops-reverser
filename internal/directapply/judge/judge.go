// SPDX-License-Identifier: Apache-2.0

// Package judge is the operator's side of the direct applier's report, as the spike builds it
// (docs/future/direct-applier-plan.md, step 2): it decides, for each version of an object the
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

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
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

func refOf(obj *unstructured.Unstructured) protocol.ObjectRef {
	return protocol.ObjectRef{
		APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(),
	}
}

type uidVersion struct{ uid, version string }

// pending is an object of the running attempt whose outcome is not known yet.
type pending struct {
	ref         protocol.ObjectRef
	readVersion string
	expect      map[string]string
	// lost: the applier reported its write as unknown, sent with no answer. Only the content rule
	// decides it, once the watch has delivered the version settleAt names.
	lost bool
	// broken: the report broke off before the object's write or the end. The run's record decides
	// it if it can be had; otherwise the content rule, as for a lost answer.
	broken bool
	// settled: the dispatcher read the object after the attempt, at settleAt ("" when absent). The
	// content rule decides once the watch has delivered that version and the expected values are
	// known.
	settled  bool
	settleAt string
	held     []held
}

type held struct {
	obj     *unstructured.Unstructured
	deleted bool
}

// Judge judges the versions of one applier's objects. Methods are safe for concurrent use: the
// report and the watch arrive on goroutines of their own.
type Judge struct {
	mu sync.Mutex
	// set holds the versions the applier reported writing until the watch delivers them: an answer
	// can arrive before its event.
	set map[uidVersion]bool
	// pruned holds the uids the applier deleted: every later version of one, a finalizer removed
	// included, is the applier's.
	pruned map[string]bool
	// attempt holds the objects of the running attempt still pending; nil when none runs.
	attempt map[objectKey]*pending
	out     func(Verdict)
}

// New makes a judge that sends each verdict to out, in the order it reaches them.
func New(out func(Verdict)) *Judge {
	return &Judge{set: map[uidVersion]bool{}, pruned: map[string]bool{}, out: out}
}

// Begin starts an attempt over the objects the commit's build holds, which the operator knows from
// its own graph: each is held from now until its write is reported or the attempt ends. Holding
// them from the start, not from their plan events, matters: the report and the watch are separate
// connections, and a write's watch event can overtake the plan line that announced it. A deletion
// during the attempt is held too, whatever object it is of: a prune deletes objects the build no
// longer holds, and its event can overtake its plan line the same way.
func (j *Judge) Begin(objects []protocol.ObjectRef) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.attempt = map[objectKey]*pending{}
	for _, ref := range objects {
		j.attempt[keyOfRef(ref)] = &pending{ref: ref}
	}
}

// Report takes one event of the report.
func (j *Judge) Report(ev protocol.Event) {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch ev.Event {
	case protocol.EventPlan:
		j.planned(ev)
	case protocol.EventWrite:
		j.set[uidVersion{ev.UID, ev.Version}] = true
		j.reported(ev.Object)
	case protocol.EventUnknown:
		j.lostAnswer(ev)
	case protocol.EventDelete:
		j.pruned[ev.UID] = true
		j.reported(ev.Object)
	case protocol.EventEnd:
		j.endLocked()
	}
}

func (j *Judge) planned(ev protocol.Event) {
	if ev.Object == nil || j.attempt == nil || ev.Action == protocol.ActionSkip {
		return
	}
	k := keyOfRef(*ev.Object)
	p, ok := j.attempt[k]
	if !ok {
		p = &pending{ref: *ev.Object}
		j.attempt[k] = p
	}
	p.readVersion, p.expect = ev.ReadVersion, ev.Expect
}

// reported releases an object whose write or delete the report carries: that answer settles a
// broken report for it too.
func (j *Judge) reported(ref *protocol.ObjectRef) {
	if ref == nil {
		return
	}
	k := keyOfRef(*ref)
	if p, ok := j.attempt[k]; ok {
		p.broken = false
	}
	j.release(k)
}

func (j *Judge) lostAnswer(ev protocol.Event) {
	if ev.Object == nil || j.attempt == nil {
		return
	}
	k := keyOfRef(*ev.Object)
	p, ok := j.attempt[k]
	if !ok {
		p = &pending{ref: *ev.Object}
		j.attempt[k] = p
	}
	// The version the lost write was sent at: after a conflict it is later than the plan's.
	p.readVersion = ev.ReadVersion
	p.lost = true
	if len(p.expect) == 0 {
		// A run with no dry run before its writes expects the values of one made after the loss.
		p.expect = ev.Expect
	}
}

// Broken marks the report as broken off. Every object still held stays held: lines in flight
// when it broke are lost, so an object with no plan event may still have been written. Record or
// Settle decides each one.
func (j *Judge) Broken() {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, p := range j.attempt {
		p.broken = true
	}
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
	for _, ev := range run.Events {
		if ev.Event != protocol.EventEnd {
			j.Report(ev)
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for k, p := range j.attempt {
		if !planned[k] && !p.lost {
			p.broken = false
			j.release(k)
		}
	}
	if ended {
		for _, p := range j.attempt {
			p.broken = false
		}
		j.endLocked()
	}
	if len(j.attempt) == 0 {
		j.attempt = nil
	}
}

// Unknown lists the objects whose write may have landed with no answer, with the version their
// write was sent at. The dispatcher reads each one and calls Settle with what it read.
func (j *Judge) Unknown() []protocol.ObjectRef {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []protocol.ObjectRef
	for _, p := range j.attempt {
		if (p.lost || p.broken) && !p.settled {
			out = append(out, p.ref)
		}
	}
	return out
}

// NeedExpect lists the unknown objects with no expected values: a run that sends no dry run before
// its writes, whose report broke off. The dispatcher gets them with a plan of the same commit, and
// passes each to Expect. Until then they stay held.
func (j *Judge) NeedExpect() []protocol.ObjectRef {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []protocol.ObjectRef
	for _, p := range j.attempt {
		if (p.lost || p.broken) && len(p.expect) == 0 {
			out = append(out, p.ref)
		}
	}
	return out
}

// Expect gives an unknown object the values a write of the applier's leaves, from a plan of the
// same commit.
func (j *Judge) Expect(ref protocol.ObjectRef, expect map[string]string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := keyOfRef(ref)
	p, ok := j.attempt[k]
	if !ok || (!p.lost && !p.broken) || len(p.expect) > 0 {
		return
	}
	p.expect = expect
	j.tryDecide(k, p)
}

// Holding reports whether any object is still held.
func (j *Judge) Holding() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.attempt) > 0
}

// Settle decides an unknown object once the watch has delivered liveVersion, the version the
// dispatcher read after the attempt: by then every write of the attempt that landed has been
// delivered. An empty liveVersion means the object is gone or was never created.
func (j *Judge) Settle(ref protocol.ObjectRef, liveVersion string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := keyOfRef(ref)
	p, ok := j.attempt[k]
	if !ok || (!p.lost && !p.broken) {
		return
	}
	p.settled, p.settleAt = true, liveVersion
	j.tryDecide(k, p)
}

// tryDecide decides an unknown object by content once it is settled, its expected values are known,
// and the watch has delivered the version read. Nothing landed after the version read when the
// object is still at it, or absent: then no held version is the applier's write.
func (j *Judge) tryDecide(k objectKey, p *pending) {
	if !p.settled || len(p.expect) == 0 {
		return
	}
	switch p.settleAt {
	case p.readVersion:
		// Still where the write was sent, or never created: nothing landed.
		j.decideByContent(k, p)
		return
	case "":
		// The object existed and is gone: decide once the watch delivered its deletion, so every
		// version before it is held.
		for _, h := range p.held {
			if h.deleted {
				j.decideByContent(k, p)
				return
			}
		}
		return
	}
	for _, h := range p.held {
		if h.obj.GetResourceVersion() == p.settleAt {
			j.decideByContent(k, p)
			return
		}
	}
}

// Observe takes one watch event.
func (j *Judge) Observe(t watch.EventType, obj *unstructured.Unstructured) {
	j.mu.Lock()
	defer j.mu.Unlock()
	deleted := t == watch.Deleted
	uid, version := string(obj.GetUID()), obj.GetResourceVersion()
	k := keyOfRef(refOf(obj))

	if p, ok := j.attempt[k]; ok {
		p.held = append(p.held, held{obj: obj.DeepCopy(), deleted: deleted})
		if (p.lost || p.broken) && p.settled && (version == p.settleAt || (deleted && p.settleAt == "")) {
			j.tryDecide(k, p)
		}
		return
	}
	if j.attempt != nil && (deleted || obj.GetDeletionTimestamp() != nil) {
		// Maybe a prune of the attempt whose plan line has not arrived: held until its delete is
		// reported or the attempt ends.
		j.attempt[k] = &pending{ref: refOf(obj), held: []held{{obj: obj.DeepCopy(), deleted: deleted}}}
		return
	}
	j.judgeLocked(refOf(obj), uid, version, deleted)
}

// judgeLocked judges a version no attempt holds.
func (j *Judge) judgeLocked(ref protocol.ObjectRef, uid, version string, deleted bool) {
	v := Verdict{Object: ref, UID: uid, Version: version, Deleted: deleted, Author: AuthorEdit, Rule: RuleNotInSet}
	switch {
	case j.set[uidVersion{uid, version}]:
		delete(j.set, uidVersion{uid, version})
		v.Author, v.Rule = AuthorApplier, RuleInSet
	case j.pruned[uid]:
		v.Author, v.Rule = AuthorApplier, RulePruned
		if deleted {
			delete(j.pruned, uid)
		}
	}
	j.out(v)
}

// release ends the hold on an object whose write or delete was reported, unless its write was
// lost or the report broke off: then only the record or the content rule decides it.
func (j *Judge) release(k objectKey) {
	p, ok := j.attempt[k]
	if !ok || p.lost || p.broken {
		return
	}
	delete(j.attempt, k)
	for _, h := range p.held {
		j.judgeLocked(refOf(h.obj), string(h.obj.GetUID()), h.obj.GetResourceVersion(), h.deleted)
	}
}

// End ends the attempt as an end event does: every held object that is not unknown is released.
func (j *Judge) endLocked() {
	for k := range j.attempt {
		j.release(k)
	}
	if len(j.attempt) == 0 {
		j.attempt = nil
	}
}

// decideByContent decides an unknown object's held versions: the first one after the version read
// that carries every expected value is the applier's write; every other is an edit. A version in
// the set is the applier's whatever its content: the run's record can still arrive.
func (j *Judge) decideByContent(k objectKey, p *pending) {
	delete(j.attempt, k)
	if len(j.attempt) == 0 {
		j.attempt = nil
	}
	found := false
	first := p.firstAfterRead()
	for i, h := range p.held {
		uid, version := string(h.obj.GetUID()), h.obj.GetResourceVersion()
		v := Verdict{Object: refOf(h.obj), UID: uid, Version: version, Deleted: h.deleted}
		switch {
		case j.set[uidVersion{uid, version}]:
			delete(j.set, uidVersion{uid, version})
			v.Author, v.Rule = AuthorApplier, RuleInSet
		case j.pruned[uid]:
			v.Author, v.Rule = AuthorApplier, RulePruned
		case i < first:
			v.Author, v.Rule = AuthorEdit, RuleBeforeRead
		case found:
			v.Author, v.Rule = AuthorEdit, RuleContentLater
		case !h.deleted && protocol.Matches(h.obj, p.expect):
			found = true
			v.Author, v.Rule = AuthorApplier, RuleContentMatch
		default:
			v.Author, v.Rule = AuthorEdit, RuleContentDiffers
		}
		j.out(v)
	}
}

// firstAfterRead is the index of the first held version that can be the unknown write: the one
// after the version it was sent at. That version and every one before it were there before the
// write. A version read before the attempt began is not held, and every held version is after it.
func (p *pending) firstAfterRead() int {
	if p.readVersion == "" {
		return 0
	}
	for i := len(p.held) - 1; i >= 0; i-- {
		if p.held[i].obj.GetResourceVersion() == p.readVersion {
			return i + 1
		}
	}
	return 0
}
