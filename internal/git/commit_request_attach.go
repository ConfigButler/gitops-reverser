// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"time"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// ErrFinalizeQueueFull is reported when a work item cannot be enqueued because
// the worker's event queue is saturated.
var ErrFinalizeQueueFull = errors.New("branch worker event queue full; item dropped")

// ErrResyncSuperseded replies to a resync that a newer request for the same
// GitTarget and scope replaced while it was still queued. It is NOT a failure:
// the newer request carries at least as fresh a desired set and runs in the
// superseded one's place, so a caller must not count it as a resync that did not
// happen.
var ErrResyncSuperseded = errors.New("resync superseded by a newer request for the same scope")

// ErrResyncDiscarded replies to a resync whose snapshot the worker did not use: it was collected
// while Git was ahead of the cluster, or across an apply, so an apply was about to make it stale
// (docs/design/applier-echoes.md, F3), or it holds objects of a namespace the GitTarget's WatchRules
// stopped watching. It is NOT a failure: the worker asks for a fresh snapshot of the GitTarget once Git
// is no longer ahead.
var ErrResyncDiscarded = errors.New("resync snapshot discarded as stale; a fresh one is requested")

// ErrResyncDeferred replies to a resync the worker could not apply yet because the remote could not
// be reached, or the parent branch a new write branch is created from is missing. It is NOT lost:
// it stays pending in its place and is applied with the writes around it once the remote answers.
var ErrResyncDeferred = errors.New("resync deferred until the remote can be reached")

// FinalizeOutcome is the terminal result of resolving a CommitRequest.
type FinalizeOutcome string

const (
	// FinalizeCommitted means an open commit window was finalized into a commit.
	FinalizeCommitted FinalizeOutcome = "Committed"
	// FinalizeNoOpenWindow means the request's attach timeout ran out before a matching
	// same-author window was there to attach to, so nothing was committed for it.
	FinalizeNoOpenWindow FinalizeOutcome = "NoOpenWindow"
	// FinalizeWindowMismatch means a window was open during the request's wait that belonged to
	// a different author on the request's GitTarget, so it was left untouched and the wait ran out without a
	// window this request could attach to. It is a refusal a human can see: the author's own edits
	// went into somebody else's commit, under a generated message rather than theirs.
	//
	// Raised at expiry from pendingCommitRequest.sawForeignWindow, never at attach time: under
	// eager attach a request WAITS for a matching window rather than being refused on sight, so
	// "a foreign window is open right now" is not yet an outcome.
	FinalizeWindowMismatch FinalizeOutcome = "WindowMismatch"
	// FinalizeAlreadyPresent means a matching window was finalized but its events
	// produced no diff — the change already matches the remote, so no commit was
	// made (loop prevention). Resolved at finalize, never waiting on a push.
	FinalizeAlreadyPresent FinalizeOutcome = "AlreadyPresent"
	// FinalizeSaveInProgress means an earlier request of the same author on the same GitTarget was
	// still waiting for a window, or collecting the open one, when this one was registered. Both
	// would race for one window, which carries one message, so this one is refused at once rather
	// than left to lose its message to the first, or its edits to the first's commit.
	FinalizeSaveInProgress FinalizeOutcome = "SaveInProgress"
)

// CommitRequestPhase is where an unresolved CommitRequest stands on the worker. It is what the
// controller reports while it waits, and it comes from the worker because sending an attach does
// not prove the request was registered, attached or committed.
type CommitRequestPhase string

const (
	// PhaseWaitingForWorker is a request whose GitTarget has no branch worker yet, at startup or
	// before the target's first reconcile. It is reported by the router, since there is no worker to
	// report it, and the request is sent again on the controller's next poll.
	PhaseWaitingForWorker CommitRequestPhase = "WaitingForWorker"
	// PhaseWaitingForWindow is a registered request waiting for a window to attach to.
	PhaseWaitingForWindow CommitRequestPhase = "WaitingForWindow"
	// PhaseWaitingForApply is a request that came while an apply of its GitTarget's folder runs: the edits made
	// before it are held until the apply has ended (applier_reports.go).
	PhaseWaitingForApply CommitRequestPhase = "WaitingForApply"
	// PhaseCollectingWindow is an attached request collecting writes until the window's timers close it.
	PhaseCollectingWindow CommitRequestPhase = "CollectingWindow"
	// PhaseWaitingForPush is a request whose write is decided and not yet confirmed by the remote.
	PhaseWaitingForPush CommitRequestPhase = "WaitingForPush"
)

// Held reports whether the worker has acted on a request in this phase: it is attached to a window
// or committed, or waits for a running apply. From there only the worker can say how it ends, so the controller waits for it
// however long that takes, instead of failing the request on a clock of its own.
func (p CommitRequestPhase) Held() bool {
	return p == PhaseWaitingForApply || p == PhaseCollectingWindow || p == PhaseWaitingForPush
}

// ErrCommitRequestWithdrawn is the outcome of a request the controller withdrew before the worker
// acted on it. The worker records it, so a late re-send of the attach can never register the
// request again, and the controller's failure and the worker's answer are the same answer.
var ErrCommitRequestWithdrawn = errors.New("the CommitRequest was withdrawn before the worker acted on it")

// FinalizeResult carries the resolved outcome of a CommitRequest back to the
// controller, polled via LookupCommitRequestOutcome.
type FinalizeResult struct {
	// Outcome is set when Err is nil.
	Outcome FinalizeOutcome
	// LastCommit is the commit the request made, as Git holds it after the push. Nil when it made none.
	LastCommit *v1alpha3.LastCommit
	// Branch is the branch the worker operates on.
	Branch string
	// Err is set when the request could not be completed.
	Err error
	// Phase is where an UNRESOLVED request stands on the worker; empty once resolved, and empty
	// before the worker has registered it.
	Phase CommitRequestPhase
	// Held is why a request the worker holds has not reached the remote yet: the worker's
	// publication report while it cannot publish, empty otherwise. See PublicationStatus.
	Held string
	// WindowClosedEarly is the close reason, as git_commit_windows_total's close_reason names it, of a
	// window this request was attached to that a write outside it closed before the window's own
	// timers ran out: "path_conflict", "reaches", "reach_unknown", "single_window" or
	// "plan_fallback". The author's edits after that write are not in this request's commit.
	// Empty when the window closed for any other reason.
	WindowClosedEarly string
	// Timing is when the worker reached each stage of the request, for
	// commit_request_stage_duration_seconds. Zero in a field the request never reached.
	Timing CommitRequestTiming
	// Window names the CommitWindow record of the window the request attached to, whatever happened
	// to it afterwards. Nil when the request never attached to a window.
	Window *WindowName
	// FiledWindowClosed is set for a request the operator filed whose window closed before the
	// request reached it. The window's write carried the message the save was filed for; the request
	// takes that write's outcome, and its commit may not name the request. An Outcome of NoOpenWindow
	// with it set means the worker no longer remembered how that write ended.
	FiledWindowClosed bool
	// EarlierWindows names, oldest first, the windows of the request's change that closed before the
	// request finished it: the change split, and they committed without its message. Only a request
	// with a change key has any; at most maxEarlierWindowsPerChange, the newest.
	EarlierWindows []WindowName
}

// WindowName names a commit window's CommitWindow record: in its GitTarget's namespace.
type WindowName struct {
	Name      string
	Namespace string
}

// CommitRequestTiming is when the worker reached each stage of a request, on this process's clock.
type CommitRequestTiming struct {
	// AttachedAt is when the request was attached: to an open window, or to its own empty commit.
	AttachedAt time.Time
	// ClosedAt is when the window it was attached to began to finalize; for an empty commit, when
	// that record was decided.
	ClosedAt time.Time
	// ResolvedAt is when the worker resolved the request: for a committed one, once its commit
	// reached the remote.
	ResolvedAt time.Time
}

// The values of FinalizeResult.WindowClosedEarly: the close_reason of git_commit_windows_total for a
// window a write outside it, or a change of its GitTarget, closed early.
const (
	WindowClosedEarlyPathConflict     = "path_conflict"
	WindowClosedEarlyReaches          = "reaches"
	WindowClosedEarlyReachUnknown     = "reach_unknown"
	WindowClosedEarlyTargetChanged    = "target_changed"
	WindowClosedEarlySingleWindow     = "single_window"
	WindowClosedEarlyPlanFallback     = "plan_fallback"
	WindowClosedEarlyMessageChanged   = "message_changed"
	WindowClosedEarlyChangeKeyChanged = "change_key_changed"
	WindowClosedEarlyJoinedAnother    = "joined_another_window"
	WindowClosedEarlySerial           = "serial"
	WindowClosedEarlyAuthorLimit      = "author_limit"
)

// AttachCommitRequest is the "attach this CommitRequest to the author's window, with its
// message and its timers" work item. It rides the same per-worker FIFO
// event queue as resource events, so by audit-stream ordering it is processed
// after every earlier write for that worker. Re-sends are idempotent: the worker
// keys pending requests by identity and keeps everything the first delivery set.
type AttachCommitRequest struct {
	// Namespace, Name, UID identify the CommitRequest. UID may be empty (a
	// Metadata-level audit policy can omit it); identity then keys on
	// namespace/name only.
	Namespace string
	Name      string
	UID       string

	// Author is who created the request, as its own audit event names them: the identity
	// ResolveAuthor returns for every write, so an empty commit is signed exactly as a window
	// commit of the same person is. Only a window whose author has the same Username is
	// attached; this binds "the open window" to "the requesting author's open window".
	Author UserInfo
	// Attribution is the outcome of attributing THIS CommitRequest, from the command-authorship
	// path. It is matched alongside Author rather than inferred from it, because an empty Author
	// alone cannot say whether an actor was sought: it is both "attribution is off" and
	// "attribution ran and named nobody". Only the NamesActor half is compared against the
	// window's outcome — see matchesWindow for why the enums themselves must not be.
	Attribution AttributionOutcome
	// GitTargetName / GitTargetNamespace scope the finalize to one GitTarget.
	GitTargetName      string
	GitTargetNamespace string
	// GitTargetUID is the UID of the GitTarget that admitted the request. A GitTarget of that name
	// with another UID replaced it and admitted nothing, so it is never asked to take the request.
	// Empty matches any.
	GitTargetUID string

	// ChangeKey is the change the request finishes: it attaches only to its author's window once that
	// window has this key. Empty attaches to the author's window whatever its key, and finishes the
	// change of that window's key, if it has one.
	ChangeKey string

	// Message is the verbatim commit message to attach to the window. Empty keeps
	// the generated grouped-commit message.
	Message string
	// Window binds a request the operator filed to the window it was filed for, by its CommitWindow
	// name: it attaches to that window or to none, never to a later window of the same change.
	// Empty for a request a person filed.
	Window string
	// Attach selects the window: the author's current one or the next, or only the next.
	Attach v1alpha3.AttachPolicy
	// AttachTimeout bounds the wait for a window, counted from the worker's registration.
	AttachTimeout time.Duration
	// IdleTimeout closes the attached window after this much silence; nil means no idle close.
	IdleTimeout *time.Duration
	// MaxDuration closes the attached window this long after the attach.
	MaxDuration time.Duration
	// CommitEmpty records Message in an empty commit when the request ends with nothing to
	// commit: whenNothingToCommit: CommitEmpty.
	CommitEmpty bool
	// waited says the request waited for an apply to end before it was registered.
	waited bool
}

// commitRequestID is the worker-local key for a CommitRequest: its namespaced
// name plus UID when available. Two CommitRequests with the same name but
// different UIDs (a delete-and-recreate) are distinct.
type commitRequestID struct {
	Namespace string
	Name      string
	UID       string
}

func (a AttachCommitRequest) id() commitRequestID {
	return commitRequestID{Namespace: a.Namespace, Name: a.Name, UID: a.UID}
}

// pendingCommitRequest is a CommitRequest registered with the worker and not yet
// resolved: waiting for a same-author window to attach to, attached and collecting until the
// window's timers close it, or committed locally and awaiting the push that settles it.
type pendingCommitRequest struct {
	id                 commitRequestID
	author             UserInfo
	attribution        AttributionOutcome
	gitTargetName      string
	gitTargetNamespace string
	// changeKey is the key the request names; empty saves the author's window whatever its key. The
	// change it finishes is that of the window it attaches to (finishChange).
	changeKey string
	message   string
	// boundWindow is the one window the request may attach to (AttachCommitRequest.Window); empty for
	// any window of its author and key.
	boundWindow string
	// seq is the registration order: competing requests attach first come, first served.
	seq uint64
	// attachDeadline is registration + attachTimeout, stamped once on first registration
	// (idempotent re-sends keep it). A request still waiting when it passes resolves, and never
	// takes a later window.
	attachDeadline time.Time
	// timers are the request's own window timers, applied to the window it attaches to in place
	// of the GitTarget's.
	idleTimeout *time.Duration
	maxDuration time.Duration
	// commitEmpty records the message in an empty commit when the request ends with nothing to
	// commit. Never for a WindowMismatch: that would claim more than happened.
	commitEmpty bool
	// attached is true once this request is bound to a write: its message to the open window, or
	// its own empty-commit record. From then on only that write's outcome settles it, and it stays
	// set while the write is pending, waiting for the push.
	//
	// It stays set because the request must stay IDENTIFIABLE while it waits. The controller
	// re-sends its attach every couple of seconds until it reads an outcome, and forgetting the
	// request at finalize made that re-send look like a brand-new one: it would register again,
	// expire against its fresh deadline, and report NoOpenWindow for work that was sitting in
	// pending, waiting for the push cooldown, or, worse, attach to the next same-author window
	// and stamp this request's message onto a commit somebody else authored.
	attached bool
	// sawForeignWindow is set when a window was open during this request's wait that it could
	// not attach to, because the window belonged to a different author on its GitTarget.
	//
	// It is STICKY rather than checked at expiry, and that is the whole point: a foreign window
	// runs on its own timer and is usually finalized before this request's wait runs out, so an
	// instant check at expiry would miss the common case and report the refusal as "nothing was
	// pending" — intermittently, which is worse than never.
	sawForeignWindow bool
	// closedEarlyBy is the reason a write outside the window this request is attached to, or a change
	// of its GitTarget, closed it early (closedEarly), empty otherwise. It is reported on the
	// request's result.
	closedEarlyBy windowFinalizeReason
	// window is the record name of the window the request attached to; empty until it attaches.
	window string
	// sharedChange is set once the request attached to a shared window: it finishes the change of its
	// key, whoever wrote it (change).
	sharedChange bool
	// closedBeforeAttach is set for a filed request whose window closed before it reached it: it
	// rides, or takes the outcome of, that window's write (followClosedWindow).
	closedBeforeAttach bool
	// attachedAt and closedAt are when the request was attached and when its window began to
	// finalize (CommitRequestTiming). Zero until then.
	attachedAt time.Time
	closedAt   time.Time
	// finishedChange is set once the request finished its keyed change, and earlierWindows is the
	// change's windows that closed before then (changeHistory).
	finishedChange bool
	earlierWindows []WindowName
	// waited is AttachCommitRequest.waited: the request is not withdrawn while it waits for a window.
	waited bool
}

// boundTo binds the request to the write decided at decided. An empty commit is attached and closed
// there, where it is decided: no window held it.
func (p *pendingCommitRequest) boundTo(decided time.Time) {
	p.attached = true
	if p.attachedAt.IsZero() {
		p.attachedAt = decided
	}
	if p.closedAt.IsZero() {
		p.closedAt = decided
	}
}

// expiryOutcome is the terminal outcome for a request whose attach timeout ran out without it
// ever attaching to a window.
//
// The distinction it restores is the one the eager-attach refactor dropped: "nothing was pending
// to save" and "someone else held the window the whole time" are different events with the same
// shape, and only the second one silently substitutes a generated commit message for the sentence
// the request's author typed. FinalizeWindowMismatch has always been declared, surfaced by the
// controller as the WindowMismatch reason, and counted by commit_requests_total; from the eager
// attach onwards nothing produced it, so every one of those refusals reported as NoOpenWindow.
func (p *pendingCommitRequest) expiryOutcome() FinalizeOutcome {
	if p.sawForeignWindow {
		return FinalizeWindowMismatch
	}
	return FinalizeNoOpenWindow
}

// matchesWindow reports whether the request identifies the given open window, by GitTarget, by
// author and by change key. A request without a key matches its author's window whatever its key: it
// saves what they have open. A request with a key matches only a window of that key. A shared window
// takes the request of any author who wrote in it (saves).
//
// The two attribution outcomes compared here are produced by DIFFERENT, INDEPENDENTLY
// CONFIGURED subsystems: the window's comes from mirrored-resource attribution
// (--author-attribution, audit facts), the request's from command authorship
// (--admission-webhook, its own Redis corner) — see cmd/main.go:311-316. So they are matched on
// AttributionOutcome.NamesActor, not for enum equality. Requiring the enums to be equal silently
// couples the two flags: with attribution off and the webhook on the window says "not attempted"
// while the request says "unresolved", and with attribution on but missing and the webhook off
// it is the other way round. Both are real deployments, both attach correctly today, and exact
// equality would stop both — dropping the user's commit message into a separate default-message
// commit with no error anywhere.
//
// The author comparison stays UNCONDITIONAL, and the outcome class is an additional guard on
// top of it — never a replacement for it. Skipping the author check when neither side names an
// actor looks equivalent (an unnamed actor leaves the author empty on both sides, so the two
// empties compare equal anyway) but is not: it makes cross-author attachment depend on the
// outcome fields being right, so any path that leaves an outcome unset while the author IS set
// would let one author's request finalize another's window. Comparing both costs nothing and
// keeps "bob never attaches to alice's window" true regardless of what the outcomes say.
func (p *pendingCommitRequest) matchesWindow(w *openWindow) bool {
	// A request bound to a window takes that one only, and a window a write's message filed a save
	// for is that save's request's only.
	if (p.boundWindow != "" || w.awaitsFiledRequest()) && w.name != p.boundWindow {
		return false
	}
	return p.wouldSave(w)
}

// wouldSave reports whether the request may save the window by its GitTarget, author and change key,
// whichever request the window is reserved for: the window it would attach to, were it not taken. A
// keyless window that a write later names with the request's key becomes one it would save then.
func (p *pendingCommitRequest) wouldSave(w *openWindow) bool {
	return p.saves(w) && (p.changeKey == "" || p.changeKey == w.ChangeKey)
}

// sameAuthorAs reports whether the window is of the request's GitTarget and author, whatever its
// change key.
func (p *pendingCommitRequest) sameAuthorAs(w *openWindow) bool {
	if p == nil || w == nil {
		return false
	}
	if p.gitTargetName != w.GitTarget || p.gitTargetNamespace != w.GitTargetNamespace {
		return false
	}
	return p.author.Username == w.Author && p.attribution.NamesActor() == w.Attribution.NamesActor()
}

// sameSaver reports whether two requests are saves of one person that take turns: the same GitTarget,
// author and attribution class, and the same change key, where a request without a key matches every
// key, since it saves whatever its author has open. Two saves of one person with different keys wait
// side by side, each for a window of its own key. Groups are not compared: under otherAuthors "Join",
// one person's waiting save never holds up another's.
func (p *pendingCommitRequest) sameSaver(other *pendingCommitRequest) bool {
	return p.gitTargetName == other.gitTargetName && p.gitTargetNamespace == other.gitTargetNamespace &&
		p.author.Username == other.author.Username &&
		p.attribution.NamesActor() == other.attribution.NamesActor() &&
		(p.changeKey == "" || other.changeKey == "" || p.changeKey == other.changeKey)
}

// commitRequestOutcomeEntry is a resolved outcome retained for the controller to
// poll, GC'd by age.
type commitRequestOutcomeEntry struct {
	result     FinalizeResult
	resolvedAt time.Time
}
