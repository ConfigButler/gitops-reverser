// SPDX-License-Identifier: Apache-2.0

package git

import (
	"slices"
	"sort"
	"time"

	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// This file holds a GitTarget's live events while its render fidelity is pending, rather than drop
// them (Fix 2 in docs/design/live-edit-dropped-while-render-fidelity-pending.md).
//
// A live event waits for its own collection (RenderFidelityGate.ScopeStatus): a collection that is
// still replaying (a new or restarted collection, every collection at operator start, a snapshot F3
// discarded, a replay refused) closes its own events, not those of a collection that reported clean.
// A dropped event never comes back: the watch has moved past it. So an event that meets a closed
// collection is judged at once, as on arrival (the ownership check, who wrote it), and then
// HELD:
//
//   - When its collection reports clean, the event is released, in arrival order with the rest of
//     the GitTarget's held events, and committed with its author. An event stays held behind an
//     earlier held event of the same object or the same collection, and so does a later event that
//     arrives while one is: one object's edits are never reordered. A create is noted for adoption
//     on release, not on arrival: an apply sent before the create is in a commit stamps nothing,
//     and spends the adopt (F-c, which lost it outright: the gate returned before the create was
//     noted at all).
//   - When it turns False, a divergence, they are dropped and counted, as before: that is the gate
//     doing its job.
//   - An applied snapshot of a collection supersedes the events of that collection held before it
//     was taken off the queue: they are older than its list, which holds their effect. A create it
//     supersedes is noted for adoption, since the snapshot's commit holds the object. A DELETE of an
//     object the snapshot does not hold stays held, because a snapshot removes a document only under
//     prune mode Always. An object's last held edit an applier wrote over is not superseded when the
//     snapshot holds the very version the applier wrote over it: that version is no edit, and the
//     edit stays held, to be released after the snapshot once its collection is open. A snapshot
//     that holds any other version of the object was listed after a later write, and supersedes it.
//   - An apply sent while events are held applies a commit without them, and may overwrite them on
//     the cluster. A held edit is open and in no commit the apply holds (editsHeldBy), so the
//     applier's write over it is not mirrored. Its Repair waits for the event to reach Git, by release
//     or a snapshot superseding it (repairOnRelease): sent before, it applies a commit without the
//     edit and is spent, and a Repair pending reads as Git ahead, so F3 discards the very snapshot
//     the gate waits for.
//   - The hold is bounded, per GitTarget by renderFidelityHoldLimit, and per branch by the
//     retained-byte budget. Past either, the GitTarget's held events are dropped and counted, and a
//     fresh snapshot of it is asked for, which brings the state back as the operator's commit. A
//     DELETE among them comes back only under prune mode Always; the log says how many there were.
//
// Held events count against the intake budget like the open window and the pending writes.

// renderFidelityHoldLimit is how long a GitTarget's live events may be held, from the first one: at
// least as long as F3 holds its snapshots (snapshotHoldLimit), so a discarded snapshot's fresh one
// supersedes them rather than the limit.
const renderFidelityHoldLimit = 2 * snapshotHoldLimit

// renderFidelityRecheckInterval is how soon a GitTarget whose events are held looks at its gate
// again: the gate changes on other goroutines (the watch layer's resync drain, a plan change) without
// waking the loop.
const renderFidelityRecheckInterval = time.Second

// heldWrites is one GitTarget's live events held while their collections are pending.
type heldWrites struct {
	// since is when the oldest of them still held was held.
	since  time.Time
	events []heldEvent
	// deletes counts the DELETEs among them.
	deletes int
}

// heldEvent is one live event held, numbered in the order the loop took it. overwrittenBy is the
// appliers whose apply wrote over it while it was held: each has a Repair due once it reaches Git.
// overwrittenAt is the version the last of those writes made, by uid and resourceVersion.
type heldEvent struct {
	seq           uint64
	heldAt        time.Time
	event         Event
	charge        int64
	overwrittenBy []ApplierRef
	overwrittenAt objectVersion
}

// objectVersion names one version of an object. Versions are compared only for equality.
type objectVersion struct {
	uid, resourceVersion string
}

// holdAtRenderFidelity holds a live event of a GitTarget whose render fidelity is pending.
func (l *branchWorkerEventLoop) holdAtRenderFidelity(target itypes.ResourceReference, event Event,
	status RenderFidelityStatus,
) {
	held := l.held[target]
	if held == nil {
		if l.held == nil {
			l.held = map[itypes.ResourceReference]*heldWrites{}
		}
		held = &heldWrites{since: l.w.now()}
		l.held[target] = held
		l.w.Log.Info("Holding the GitTarget's live writes until its render fidelity is established; they "+
			"are committed in order once it is", "gitTarget", target.String(), "renderFidelity", status.Message)
	}
	l.heldSeq++
	charge := eventRetainedCharge(&event)
	held.events = append(held.events, heldEvent{seq: l.heldSeq, heldAt: l.w.now(), event: event, charge: charge})
	if event.Operation == string(itypes.OperationDelete) {
		held.deletes++
	}
	l.heldEventBytes += charge
	l.w.Log.V(1).Info("Held a live write while the GitTarget's render fidelity is pending",
		"gitTarget", target.String(), "resource", event.Identifier.String(), "held", len(held.events))
	if budget := l.w.branchBufferMaxBytes; budget > 0 && l.heldEventBytes > budget {
		for _, ref := range l.heldTargets() {
			l.giveUpHold(ref, "the live writes held for the branch exceed its retained-byte budget")
		}
	}
}

// serviceHeldWrites settles every GitTarget whose events are held, at the start of each wake, and
// arms the recheck while any are.
func (l *branchWorkerEventLoop) serviceHeldWrites() {
	for _, target := range l.heldTargets() {
		l.serviceHeld(target)
	}
	l.stopHoldTimer()
	if len(l.held) > 0 {
		l.holdTimer = time.NewTimer(renderFidelityRecheckInterval)
	}
}

// serviceHeld settles one GitTarget's held events by its gate now: each released once its own
// collection is open, all dropped once the gate is False, given up once the oldest still held
// reached the hold's limit.
func (l *branchWorkerEventLoop) serviceHeld(target itypes.ResourceReference) {
	held := l.held[target]
	if held == nil {
		return
	}
	if status, _ := l.w.renderFidelityClosed(target.Name, target.Namespace); status.State == RenderFidelityFalse {
		l.takeHeld(target)
		for _, h := range held.events {
			l.dropAtRenderFidelity(target, status, h.event.Identifier.String())
		}
		return
	}
	l.releaseHeld(target, held)
	if held = l.held[target]; held != nil && l.w.now().Sub(held.since) >= renderFidelityHoldLimit {
		l.giveUpHold(target, "the GitTarget's render fidelity has been pending for "+
			renderFidelityHoldLimit.String())
	}
}

// releaseHeld commits the GitTarget's held events whose collection is open now, in the order they
// were held. An event stays held while its collection is closed, and behind an earlier event of
// the same object or the same collection still held, so neither is reordered.
func (l *branchWorkerEventLoop) releaseHeld(target itypes.ResourceReference, held *heldWrites) {
	keptObjects := map[string]bool{}
	keptCollections := map[itypes.CollectionKey]bool{}
	kept := held.events[:0]
	released := 0
	for _, h := range held.events {
		key := objectKey(h.event.Identifier)
		_, closed := l.w.collectionClosed(target, h.event.SourceCollection)
		if closed || keptObjects[key] || keptCollections[h.event.SourceCollection] {
			keptObjects[key] = true
			keptCollections[h.event.SourceCollection] = true
			kept = append(kept, h)
			continue
		}
		released++
		l.heldEventBytes -= h.charge
		if h.event.Operation == string(itypes.OperationDelete) {
			held.deletes--
		}
		if h.event.Operation == string(itypes.OperationCreate) {
			l.noteCreated(h.event)
		}
		l.appendLiveEvent(h.event)
		l.repairOverwritten(h)
	}
	if released == 0 {
		return
	}
	l.w.Log.Info("Collections of the GitTarget reported clean; committing the live writes held for them",
		"gitTarget", target.String(), "writes", released, "stillHeld", len(kept),
		"heldFor", l.w.now().Sub(held.since).Round(time.Millisecond).String())
	held.events = kept
	if len(kept) == 0 {
		delete(l.held, target)
		return
	}
	held.since = kept[0].heldAt
}

// heldBehind reports whether a live event of a GitTarget must wait behind its held events: an
// earlier event of the same object, or of the same collection, is still held. A collection that
// opens releases its held events before any later event of it, and an object's edits keep their
// order across collections, as when one object reaches the GitTarget through two collections.
func (l *branchWorkerEventLoop) heldBehind(target itypes.ResourceReference, event Event) bool {
	held := l.held[target]
	if held == nil {
		return false
	}
	key := objectKey(event.Identifier)
	for _, h := range held.events {
		if h.event.SourceCollection == event.SourceCollection || objectKey(h.event.Identifier) == key {
			return true
		}
	}
	return false
}

// giveUpHold drops a GitTarget's held events past the hold's bounds, and asks for a fresh snapshot of
// it, which re-derives what they changed.
func (l *branchWorkerEventLoop) giveUpHold(target itypes.ResourceReference, why string) {
	held := l.takeHeld(target)
	if held == nil {
		return
	}
	for range held.events {
		l.recordWriteDropped(writeDropRenderFidelityPending)
	}
	l.w.Log.Info("Dropped the live writes held for a GitTarget, and asked for a fresh snapshot of it, which "+
		"commits the current state as the operator. A deletion comes back only under prune mode Always",
		"gitTarget", target.String(), "reason", why, "writes", len(held.events), "deletions", held.deletes)
	if l.w.resyncRecheck != nil {
		l.w.resyncRecheck(target)
	}
}

// supersedeHeld drops the events of a GitTarget's collection held before a snapshot of that
// collection was taken off the queue (req.heldUpTo), once the snapshot is applied: it is newer than
// each of them, and holds their effect. A DELETE of an object the snapshot does not hold is kept,
// since only prune mode Always removes a document the snapshot lacks. Events of other collections,
// and every event held since, stay held.
//
// An object's last edit an applier wrote over stays held too when the snapshot holds the version the
// applier wrote (overwrittenAt): the snapshot then holds the applier's write, not the edit. It is
// released after the snapshot, in order, once its collection is open, which may be at once. It is not
// put in a window while the collection is closed, as when the GitTarget recovers from a divergence
// and every collection waits for the last: the window would be refused, and the edit lost with it.
func (l *branchWorkerEventLoop) supersedeHeld(req *ResyncRequest) {
	target := itypes.NewResourceReference(req.GitTargetName, req.GitTargetNamespace)
	held := l.held[target]
	if held == nil {
		return
	}
	inSnapshot := make(map[string]objectVersion, len(req.Desired))
	for _, dr := range req.Desired {
		inSnapshot[objectKey(dr.Resource)] = objectVersion{uid: dr.UID, resourceVersion: dr.ResourceVersion}
	}
	latest := map[string]uint64{}
	for _, h := range held.events {
		if supersededBy(req, h, inSnapshot) {
			latest[objectKey(h.event.Identifier)] = h.seq
		}
	}
	kept := held.events[:0]
	superseded, carried := 0, 0
	for _, h := range held.events {
		if !supersededBy(req, h, inSnapshot) {
			kept = append(kept, h)
			continue
		}
		key := objectKey(h.event.Identifier)
		if latest[key] == h.seq && listsTheOverwrite(h, inSnapshot[key]) {
			kept = append(kept, h)
			carried++
			continue
		}
		l.heldEventBytes -= h.charge
		if h.event.Operation == string(itypes.OperationDelete) {
			held.deletes--
		}
		if h.event.Operation == string(itypes.OperationCreate) {
			l.noteCreated(h.event)
		}
		// The Repair the overwrite left due goes once the edit is in Git: an earlier edit an applier
		// wrote over was replaced by a later one, which the snapshot holds, or which an applier's write
		// over it marked in turn.
		l.repairOverwritten(h)
		superseded++
	}
	held.events = kept
	if superseded+carried == 0 {
		return
	}
	l.w.Log.V(1).Info("A snapshot superseded live writes held for its collection",
		"gitTarget", target.String(), "scope", req.Scope.String(), "superseded", superseded,
		"heldPastIt", carried, "stillHeld", len(kept))
	if len(kept) == 0 {
		delete(l.held, target)
		return
	}
	held.since = kept[0].heldAt
	l.releaseHeld(target, held)
}

// listsTheOverwrite reports whether a snapshot's version of an object is the one an applier wrote over
// a held edit: the snapshot was listed after that write and before any later one. A snapshot that
// names no version is taken to hold the overwrite, which keeps the edit rather than lose it.
func listsTheOverwrite(h heldEvent, listed objectVersion) bool {
	if len(h.overwrittenBy) == 0 {
		return false
	}
	if listed.resourceVersion == "" || h.overwrittenAt.resourceVersion == "" {
		return true
	}
	return listed == h.overwrittenAt
}

// supersededBy reports whether an applied resync's snapshot supersedes a held event: the event was
// held before the snapshot was taken off the queue, is of its collection, and is not a DELETE of an
// object the snapshot does not hold (inSnapshot, by objectKey).
func supersededBy(req *ResyncRequest, h heldEvent, inSnapshot map[string]objectVersion) bool {
	if h.seq > req.heldUpTo || !snapshotCovers(req, h.event) {
		return false
	}
	if h.event.Operation != string(itypes.OperationDelete) {
		return true
	}
	_, listed := inSnapshot[objectKey(h.event.Identifier)]
	return listed
}

// snapshotCovers reports whether a resync's snapshot is of the collection an event came from: the
// stream's collection, selector included, when the event names it, and its boundary otherwise.
func snapshotCovers(req *ResyncRequest, event Event) bool {
	if req.Scope == nil {
		return true
	}
	if event.SourceCollection != (itypes.CollectionKey{}) {
		return event.SourceCollection == req.Scope.Collection
	}
	return req.Scope.Matches(event.Identifier)
}

// repairOnRelease reports whether a live event the applier wrote over is held, and if so leaves a
// Repair due for the applier once the latest held event of that object reaches Git
// (repairOverwritten). The commit an apply sent now applies does not hold the edit yet.
func (l *branchWorkerEventLoop) repairOnRelease(ref ApplierRef, event Event) bool {
	held := l.held[itypes.NewResourceReference(event.GitTargetName, event.GitTargetNamespace)]
	if held == nil {
		return false
	}
	key := objectKey(event.Identifier)
	for i := len(held.events) - 1; i >= 0; i-- {
		h := &held.events[i]
		if objectKey(h.event.Identifier) != key {
			continue
		}
		if !slices.Contains(h.overwrittenBy, ref) {
			h.overwrittenBy = append(h.overwrittenBy, ref)
		}
		h.overwrittenAt = objectVersion{uid: event.UID, resourceVersion: event.ResourceVersion}
		return true
	}
	return false
}

// repairOverwritten leaves a Repair pending for each applier that wrote over a held event, now that
// the event reaches Git. An applier no longer listed has nothing to repair.
func (l *branchWorkerEventLoop) repairOverwritten(h heldEvent) {
	for _, ref := range h.overwrittenBy {
		if state := l.appliers[ref]; state != nil {
			state.repair = true
		}
	}
}

// takeHeld removes a GitTarget's held events from the hold, and returns them.
func (l *branchWorkerEventLoop) takeHeld(target itypes.ResourceReference) *heldWrites {
	held := l.held[target]
	if held == nil {
		return nil
	}
	delete(l.held, target)
	for _, h := range held.events {
		l.heldEventBytes -= h.charge
	}
	return held
}

// heldTargets is the GitTargets whose events are held, in a stable order.
func (l *branchWorkerEventLoop) heldTargets() []itypes.ResourceReference {
	targets := make([]itypes.ResourceReference, 0, len(l.held))
	for target := range l.held {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].String() < targets[j].String() })
	return targets
}

// dropHeldAtShutdown says what an exiting loop leaves held: nothing replays it.
func (l *branchWorkerEventLoop) dropHeldAtShutdown() {
	for _, target := range l.heldTargets() {
		held := l.takeHeld(target)
		l.w.Log.Info("Shutting down with live writes held for a GitTarget whose render fidelity is pending; "+
			"they are missing from Git until the objects change again or the collections replay",
			"gitTarget", target.String(), "writes", len(held.events))
	}
}

func (l *branchWorkerEventLoop) holdTimerC() <-chan time.Time {
	if l.holdTimer == nil {
		return nil
	}
	return l.holdTimer.C
}

func (l *branchWorkerEventLoop) stopHoldTimer() {
	if l.holdTimer != nil {
		l.holdTimer.Stop()
		l.holdTimer = nil
	}
}
