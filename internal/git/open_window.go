// SPDX-License-Identifier: Apache-2.0

package git

import "time"

// openWindow is one live commit-shaped event window of a branch worker (commitWindows). It accepts
// only events with the same author and target, or, in a shared window, of any resolved author of its
// target (window_sharing.go); repeated writes to the same Git path are last-write-wins while preserving
// first-seen path order.
type openWindow struct {
	// Author is event.UserInfo.Username verbatim: the window's first writer, and its commit's author.
	Author string
	// authorInfo is the first writer's whole identity, which the commit is signed with.
	authorInfo UserInfo
	// shared is set for a window of a GitTarget whose writers share windows
	// (spec.commit.window.otherAuthors "Join"), taken when it opened; never for a window whose author
	// is not resolved.
	shared bool
	// serial is set for a window of a GitTarget that collects one window at a time, snapshotted with the
	// timers: a change of the setting is a new generation of the GitTarget, which closes this window.
	serial bool
	// coAuthors are the other resolved authors who wrote in a shared window, in the order of their first
	// write. Empty for every other window.
	coAuthors []UserInfo
	// Attribution is the window's attribution outcome, taken from its first event. It pairs
	// with Author for coalescing: two events share a window only when BOTH the outcome and the
	// author agree, so an unresolved event never coalesces with a resolved one that happens
	// to carry an empty username. Exact enum equality is right HERE — admits compares two
	// events from the same watch pipeline, so the outcomes are directly comparable. It is not
	// right when comparing against a CommitRequest, which a different subsystem attributes;
	// see pendingCommitRequest.matchesWindow.
	Attribution AttributionOutcome
	// ChangeKey is the change the window collects: the first key written in it, by the write that opened
	// it or by a later one that named it (a keyless window takes the key of its first keyed write).
	// Empty while no write named one. It names the window; it never chooses which window a write joins.
	ChangeKey string
	// GitTarget is the target this window is bound to. Each finalized commit
	// covers exactly one target so per-target encryption and bootstrap
	// configuration apply unambiguously.
	GitTarget string
	// GitTargetNamespace is the namespace of the target, needed by the
	// BranchWorker to resolve the target's encryption configuration.
	GitTargetNamespace string

	// pathOrder records the order in which distinct Git paths were first
	// added to the window. Resources renders in this order so the message
	// reflects the burst's arrival shape.
	pathOrder []string
	// pathToEvent holds the latest event for each path inside the window.
	// Earlier events at the same path are subsumed (see GUI-toggle rationale
	// in the design).
	pathToEvent map[string]Event
	// writer resolves an event's destination Git path so re-edits inside the
	// window collapse onto the same path key.
	writer eventContentWriter

	// pendingMessage is the CommitRequest message attached to this window (§6.4).
	// Once set, whichever path finalizes the window uses it instead of the
	// generated grouped-commit message, so an early cut-off still carries intent.
	pendingMessage string
	// carriedMessage is the message a write in this window carried, for which the worker filed a
	// save (docs/design/change-carriers.md): at most one per window. A later write of the window
	// that carries the same message files nothing; one carrying another is not saved with it.
	carriedMessage string
	// pendingCR identifies the CommitRequest attached to this window; at most one. On
	// finalize its outcome is resolved (Committed once the carrying write pushes).
	pendingCR *commitRequestID

	// name is the window's record name (newWindowName), chosen when it opened, and unique for as long
	// as records are kept. id, a UUID drawn at the same moment, guards the record should two names
	// ever meet: the writer never takes a record with another id for this window's.
	name string
	id   string
	// gitTargetUID and gitTargetGeneration are the spec of the GitTarget the window opened under,
	// read with its timers; empty and zero when the GitTarget could not be read. A TargetChange
	// naming another spec closes the window (handleTargetChange).
	gitTargetUID        string
	gitTargetGeneration int64
	// timerSources is the timers in force as the window's record shows them: each value and where
	// it came from.
	timerSources WindowTimersRecord

	// timers decide when the window closes. They are the GitTarget's, snapshotted when the window
	// opened, until a CommitRequest attaches and replaces them with its own.
	timers windowTimers
	// openedAt is when the write that opened the window arrived, on the worker's clock (set by
	// commitWindows.open). Unlike the timers and lastWriteAt it never moves, not even when a
	// CommitRequest attaches, so it is what the window's collection time is measured from.
	openedAt time.Time
	// lastWriteAt is when the idle interval last restarted: the latest collected write, or the
	// attach of a CommitRequest.
	lastWriteAt time.Time

	// seq is the window's place in the order windows opened (commitWindows.windowSeq): its ID in the
	// log lines, unique for the life of the worker and never a metric label.
	seq uint64
	// touch is what the window's writes touch and reach, as last planned (window_touch.go). Nil while
	// the window has no company, and after it collected a write with none: it is planned again,
	// with every write it holds, when it next has company.
	touch *touch
	// hadCompany says the window was open beside another at some point: its commit is checked
	// against its plan (commit_plan_check.go).
	hadCompany bool
	// bytes is what the window is charged: its events, and its attached request's message. The set's
	// windowBytes is the sum of every open window's.
	bytes int64
}

// windowTimers are the two timers that close a commit window, resolved to absolute terms.
type windowTimers struct {
	// idle is the silence that closes the window. Ignored when noIdle is set.
	idle time.Duration
	// noIdle disables the idle close: a CommitRequest that set no idleTimeout collects until
	// maxAt alone.
	noIdle bool
	// maxAt closes the window whatever keeps arriving: the window's opening (or the attach) plus
	// maxDuration.
	maxAt time.Time
}

// closeAt is when the window closes, and which timer closes it. The first deadline reached wins.
func (w *openWindow) closeAt() (time.Time, windowFinalizeReason) {
	if !w.timers.noIdle {
		if idleAt := w.lastWriteAt.Add(w.timers.idle); idleAt.Before(w.timers.maxAt) {
			return idleAt, windowFinalizeReasonIdleTimeout
		}
	}
	return w.timers.maxAt, windowFinalizeReasonMaxDuration
}

const groupedCommitOperationKinds = 3

func newOpenWindow(e Event, writer eventContentWriter) *openWindow {
	return &openWindow{
		Author:             e.UserInfo.Username,
		authorInfo:         e.UserInfo,
		Attribution:        e.Attribution,
		ChangeKey:          e.ChangeKey,
		GitTarget:          e.GitTargetName,
		GitTargetNamespace: e.GitTargetNamespace,
		pathToEvent:        make(map[string]Event),
		writer:             writer,
	}
}

// sameAuthor reports whether the write e is of the window's author, attribution and GitTarget,
// whatever its change key.
func (w *openWindow) sameAuthor(e Event) bool {
	if w == nil {
		return false
	}
	return e.Attribution == w.Attribution &&
		e.UserInfo.Username == w.Author &&
		e.GitTargetName == w.GitTarget &&
		e.GitTargetNamespace == w.GitTargetNamespace
}

// holds reports whether the window holds a write of the object e writes.
func (w *openWindow) holds(e Event) bool {
	_, ok := w.pathToEvent[windowPathKey(e, w.writer)]
	return ok
}

// add records an event in the window. If the path was already present the event replaces the
// previous one (last-write-wins inside a single window), which it returns; otherwise pathOrder is
// extended. stored is the event as the window keeps it: a replacing event keeps the records of the one
// it replaced, no longer retained, before its own (mergeObservedRequests).
func (w *openWindow) add(e Event) (Event, Event, bool) {
	key := windowPathKey(e, w.writer)
	replaced, exists := w.pathToEvent[key]
	if !exists {
		w.pathOrder = append(w.pathOrder, key)
	} else {
		e = foldEdits(replaced, e)
		e.Requests = mergeObservedRequests(replaced.Requests, e.Requests)
		if !replaced.WatchedAt.IsZero() && (e.WatchedAt.IsZero() || replaced.WatchedAt.Before(e.WatchedAt)) {
			e.WatchedAt = replaced.WatchedAt
		}
	}
	w.pathToEvent[key] = e
	return e, replaced, exists
}

// orderedEvents returns one event per distinct path, in the order paths were
// first seen. This is what gets applied to the worktree during commit.
func (w *openWindow) orderedEvents() []Event {
	out := make([]Event, 0, len(w.pathOrder))
	for _, key := range w.pathOrder {
		out = append(out, w.pathToEvent[key])
	}
	return out
}

// windowPathKey derives a stable key from an event's destination path so
// re-edits of the same resource inside an open window collapse.
func windowPathKey(e Event, writer eventContentWriter) string {
	filePath := writer.filePathForIdentifier(e.Identifier)
	if base := sanitizePath(e.Path); base != "" {
		return base + "/" + filePath
	}
	return filePath
}

// buildLiveCommitMessageData produces the template context for a grouped
// commit unit. Operations are counted by Operation tag; Resources is the
// deduplicated list of resource refs in arrival order — so a resource re-edited inside the
// window contributes the LAST routed event's resourceVersion, which is the state the commit
// actually writes.
//
// requestMessage is the attached CommitRequest's message, or empty when no request attached. It is
// carried through unaltered — never parsed, never trimmed — because the request's literal bytes
// reaching the commit is the audit property the whole CommitRequest contract rests on.
func buildLiveCommitMessageData(
	author, gitTarget, requestMessage string,
	events []Event,
) LiveCommitMessageData {
	operations := make(map[string]int, groupedCommitOperationKinds)
	resources := make([]ResourceRef, 0, len(events))
	for _, e := range events {
		operations[e.Operation]++
		// Kind and Labels live on the object, which a DELETE event does not carry (the object
		// is gone by then), so both stay empty for one rather than being guessed at.
		kind := ""
		var labels map[string]string
		if e.Object != nil {
			kind = e.Object.GetKind()
			labels = e.Object.GetLabels()
		}
		resources = append(resources, ResourceRef{
			Operation:  e.Operation,
			APIVersion: buildAPIVersion(e.Identifier.Group, e.Identifier.Version),
			Group:      e.Identifier.Group,
			Version:    e.Identifier.Version,
			Resource:   e.Identifier.Resource,
			Kind:       kind,
			Namespace:  e.Identifier.NamespaceOrCluster(),
			Name:       e.Identifier.Name,
			Labels:     labels,
			// Read off the EVENT, not off Object: sanitize strips resourceVersion and
			// generation from the object precisely so neither reaches a committed manifest.
			// That is also why a DELETE carries them here while Kind and Labels above stay
			// empty for it.
			ResourceVersion: e.ResourceVersion,
			Generation:      e.Generation,
			Requests:        e.Requests,
		})
	}
	return LiveCommitMessageData{
		Author:         author,
		GitTarget:      gitTarget,
		Count:          len(events),
		Operations:     operations,
		Resources:      resources,
		RequestMessage: requestMessage,
	}
}
