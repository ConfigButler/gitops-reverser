// SPDX-License-Identifier: Apache-2.0

package git

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// This file holds the worker-loop side of CommitRequest attach. All methods run on the single
// event loop goroutine, so pendingCRs needs no locking; only the resolved-outcome and phase tables
// (BranchWorker.crOutcomes, crPhases) cross goroutines and are mutex-guarded.
//
// The lifecycle of one CommitRequest, worker-side. A window is only ever opened by a write; a
// request attaches to one and never opens one.
//
//   register (handleAttachCommitRequest) → WaitingForApply while an apply of its folder runs
//                                          (applier_reports.go), and registered once it has ended
//                                        → attach: Next closes the author's open window first
//                                        → [matching window open, CurrentOrNext] Attached
//                                        → otherwise WaitingForWindow
//   a same-author window opens before the attach deadline → Attached (first come, first served)
//   Attached: the request's timers replace the window's; whichever path closes the window
//             carries the request's message → WaitingForPush → resolved on push
//   attach deadline passes while WaitingForWindow → resolved NoOpenWindow, or WindowMismatch when
//             a window it could not attach to was open meanwhile; never a later window

// commitRequestOutcomeTTL bounds how long a resolved CommitRequest outcome is
// retained for the controller to poll before it is GC'd. It comfortably exceeds
// the controller's poll cadence. It is not what keeps a withdrawn request withdrawn:
// an outcome is never collected while an attach for it is still queued (crQueuedAttaches),
// and the controller sends no attach once it has started withdrawing.
const commitRequestOutcomeTTL = 15 * time.Minute

// ErrBranchWorkerStopped is the outcome of a request whose branch worker stopped before it could
// finish it. Once the loop has exited nothing can publish the request, so this answer is final.
var ErrBranchWorkerStopped = errors.New("the GitTarget's branch worker stopped before it finished the CommitRequest")

// recordCommitRequestOutcome stores a resolved outcome and GCs stale entries. The
// event loop is the only caller, but it takes the mutex because the controller
// reads concurrently via LookupCommitRequestOutcome.
func (w *BranchWorker) recordCommitRequestOutcome(id commitRequestID, result FinalizeResult) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	w.recordCommitRequestOutcomeLocked(id, result)
}

// recordCommitRequestOutcomeLocked is recordCommitRequestOutcome for a caller holding crOutcomesMu.
func (w *BranchWorker) recordCommitRequestOutcomeLocked(id commitRequestID, result FinalizeResult) {
	if w.crOutcomes == nil {
		w.crOutcomes = map[commitRequestID]commitRequestOutcomeEntry{}
	}
	now := time.Now()
	w.crOutcomes[id] = commitRequestOutcomeEntry{result: result, resolvedAt: now}
	w.reportCommitRequestChange(id)
	for k, entry := range w.crOutcomes {
		if now.Sub(entry.resolvedAt) > commitRequestOutcomeTTL && w.crQueuedAttaches[k] == 0 {
			delete(w.crOutcomes, k)
			w.crOwners.release(k, w)
		}
	}
}

// countQueuedAttach records an attach entering the FIFO. The caller holds pendingResyncsMu, so the
// count is raised before the loop can receive the item.
func (w *BranchWorker) countQueuedAttach(id commitRequestID) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	if w.crQueuedAttaches == nil {
		w.crQueuedAttaches = map[commitRequestID]int{}
	}
	w.crQueuedAttaches[id]++
}

// attachQueued reports whether an attach is on the FIFO that the loop has not handled yet. The wake that
// handles it looks again, so nothing held back for it is held for long.
func (w *BranchWorker) attachQueued() bool {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	return len(w.crQueuedAttaches) > 0
}

// uncountQueuedAttach records an attach leaving the FIFO: handled by the loop, dropped on a full
// queue, or drained by an exiting worker. A request the worker then knows nothing else about is
// given back, so the controller's next poll finds the worker its GitTarget names.
func (w *BranchWorker) uncountQueuedAttach(id commitRequestID) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	if n := w.crQueuedAttaches[id]; n > 1 {
		w.crQueuedAttaches[id] = n - 1
		return
	}
	delete(w.crQueuedAttaches, id)
	_, resolved := w.crOutcomes[id]
	_, registered := w.crPhases[id]
	if !resolved && !registered {
		w.crOwners.release(id, w)
	}
}

// settleCommitRequestsAfterExit runs once the event loop has returned: after a shutdown, after a
// retirement, or when the loop never started because its GitProvider could not be read. Either way
// nothing will act on a request again, and every request the worker knew must get an answer
// rather than wait for one that cannot come.
//
//   - A request the worker held (attached, or committed) fails with ErrBranchWorkerStopped. A clean
//     shutdown has already settled those through its last push; this catches what it could not.
//   - A request it never acted on is given back. The old loop can no longer commit it, so the
//     controller is free to send it to the worker the GitTarget names now, or to withdraw it.
//
// From then on a withdraw is answered at once (answerWithdrawAfterExit).
func (w *BranchWorker) settleCommitRequestsAfterExit() {
	w.pendingResyncsMu.Lock()
	w.stoppingState = true
	w.pendingResyncsMu.Unlock()

	// A loop that never ran left its queue as the producers filled it.
	w.drainQueue()

	w.crOutcomesMu.Lock()
	for id, phase := range w.crPhases {
		if phase.Held() {
			w.recordCommitRequestOutcomeLocked(id, FinalizeResult{Branch: w.Branch, Err: ErrBranchWorkerStopped})
		} else {
			w.crOwners.release(id, w)
		}
		delete(w.crPhases, id)
	}
	w.crOutcomesMu.Unlock()

	w.pendingResyncsMu.Lock()
	w.exitedState = true
	w.pendingResyncsMu.Unlock()
}

// answerWithdrawAfterExit resolves a withdraw sent to a worker whose loop has exited. Nothing can
// act on the request any more, so it is withdrawn for good, unless it already has an outcome.
func (w *BranchWorker) answerWithdrawAfterExit(id commitRequestID) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	if _, resolved := w.crOutcomes[id]; resolved {
		return
	}
	w.recordCommitRequestOutcomeLocked(id, FinalizeResult{
		Branch: w.Branch,
		Err:    errors.Join(ErrCommitRequestWithdrawn, ErrBranchWorkerStopped),
	})
}

// LookupCommitRequestOutcome returns a resolved CommitRequest outcome, or ok=false
// when the request is still in flight (or already GC'd). The controller polls this
// after sending its AttachCommitRequest.
func (w *BranchWorker) LookupCommitRequestOutcome(namespace, name, uid string) (FinalizeResult, bool) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	entry, ok := w.crOutcomes[commitRequestID{Namespace: namespace, Name: name, UID: uid}]
	return entry.result, ok
}

// setCommitRequestPhase records where an unresolved request stands; an empty phase forgets it.
func (w *BranchWorker) setCommitRequestPhase(id commitRequestID, phase CommitRequestPhase) {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	if phase == "" {
		delete(w.crPhases, id)
		return
	}
	if w.crPhases == nil {
		w.crPhases = map[commitRequestID]CommitRequestPhase{}
	}
	if w.crPhases[id] != phase {
		w.crPhases[id] = phase
		w.reportCommitRequestChange(id)
	}
}

// LookupCommitRequestPhase returns where an unresolved request stands on this worker, or "" when
// the worker has not registered it (yet) or it is resolved.
func (w *BranchWorker) LookupCommitRequestPhase(namespace, name, uid string) CommitRequestPhase {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	return w.crPhases[commitRequestID{Namespace: namespace, Name: name, UID: uid}]
}

// hasCommitRequestOutcome reports whether a request is already resolved, so a late
// idempotent re-send of its attach is a no-op.
func (w *BranchWorker) hasCommitRequestOutcome(id commitRequestID) bool {
	w.crOutcomesMu.Lock()
	defer w.crOutcomesMu.Unlock()
	_, ok := w.crOutcomes[id]
	return ok
}

// handleAttachCommitRequest registers a CommitRequest with the worker. Everything is stamped once:
// an idempotent re-send restarts nothing and closes nothing.
func (l *branchWorkerEventLoop) handleAttachCommitRequest(req *AttachCommitRequest) {
	id := req.id()
	// Uncounted only once the request is registered or resolved, so the worker never looks as if it
	// had forgotten a request it is in the middle of taking.
	defer l.w.uncountQueuedAttach(id)
	if l.w.hasCommitRequestOutcome(id) {
		return // already resolved: a late idempotent re-send.
	}
	if l.pendingCRs == nil {
		l.pendingCRs = map[commitRequestID]*pendingCommitRequest{}
	}
	if _, exists := l.pendingCRs[id]; exists || l.waitsForApply(id) {
		return // idempotent re-send: keep the first registration.
	}
	if l.waitForApply(req) {
		return
	}
	// Anchor the wait at registration (≈ the attribution moment), not at object creation: under a
	// delayed ingestion pipeline this lets attachTimeout cover only the inter-stream spread
	// instead of the absolute latency.
	l.crSeq++
	pcr := &pendingCommitRequest{
		id:                 id,
		author:             req.Author,
		attribution:        req.Attribution,
		gitTargetName:      req.GitTargetName,
		gitTargetNamespace: req.GitTargetNamespace,
		changeKey:          req.ChangeKey,
		message:            req.Message,
		boundWindow:        req.Window,
		seq:                l.crSeq,
		attachDeadline:     l.w.now().Add(req.AttachTimeout),
		idleTimeout:        req.IdleTimeout,
		maxDuration:        req.MaxDuration,
		commitEmpty:        req.CommitEmpty,
		waited:             req.waited,
	}
	if l.followClosedWindow(pcr) {
		return
	}
	if earlier := l.saveInProgress(pcr, req.Attach); earlier != "" {
		l.w.recordCommitRequestOutcome(id, FinalizeResult{Branch: l.w.Branch, Outcome: FinalizeSaveInProgress})
		l.w.Log.Info("CommitRequest refused: an earlier save of the same author and change key on the GitTarget "+
			"is in progress",
			"request", id.Namespace+"/"+id.Name, "earlier", earlier,
			"author", req.Author.Username, "changeKey", req.ChangeKey,
			"target", req.GitTargetNamespace+"/"+req.GitTargetName)
		return
	}
	l.pendingCRs[id] = pcr
	l.w.setCommitRequestPhase(id, PhaseWaitingForWindow)
	l.w.Log.Info("CommitRequest registered with worker",
		"request", id.Namespace+"/"+id.Name,
		"author", req.Author.Username,
		"changeKey", req.ChangeKey,
		"target", req.GitTargetNamespace+"/"+req.GitTargetName,
		"attach", string(req.Attach),
		"attachTimeout", req.AttachTimeout.String())

	if l.windows.foreignTo(pcr) != nil {
		// Noted here and not left to noteForeignWindow, which skips a request whose deadline has
		// passed: with attachTimeout: 0s that is every request, so a foreign window open at
		// registration would go unseen and the request would resolve NoWindow — and, with
		// CommitEmpty, record an empty commit while another author's work is in flight.
		pcr.sawForeignWindow = true
	}
	if req.Attach == v1alpha3.AttachNext {
		// Start clean: close the author's open window, whatever its key, under whatever message it
		// already carries, including one another request attached or a write's message filed a save
		// for, and wait for a write to open the next. In a shared window only a participant's Next
		// closes it. The registration above is what makes this happen once per request.
		if window := l.windows.ofSaver(pcr); window != nil {
			l.finalizeWindow(window, windowFinalizeReasonAttachNext)
		}
		return
	}
	window := l.windows.forRequest(pcr)
	if window == nil {
		return
	}
	if window.pendingCR == nil {
		// CurrentOrNext attaches to a window already open at registration before any deadline is
		// consulted, which is what lets attachTimeout: 0s attach at all.
		l.attachToWindow(window, pcr)
	}
}

// waitForApply has a request wait while an apply of its GitTarget's folder runs, and reports whether it does: the edits
// made before it are held until the apply has ended. It is registered then, and its wait for a window starts then.
func (l *branchWorkerEventLoop) waitForApply(req *AttachCommitRequest) bool {
	state := l.applierOf(req.GitTargetName, req.GitTargetNamespace)
	if state == nil || !state.holdsEvents() {
		return false
	}
	id := req.id()
	l.savesWaiting = append(l.savesWaiting, req)
	l.w.setCommitRequestPhase(id, PhaseWaitingForApply)
	l.w.Log.Info("CommitRequest waits for the running apply to end", "request", id.Namespace+"/"+id.Name)
	return true
}

// waitsForApply reports whether a request waits for a running apply to end.
func (l *branchWorkerEventLoop) waitsForApply(id commitRequestID) bool {
	return slices.ContainsFunc(l.savesWaiting, func(req *AttachCommitRequest) bool { return req.id() == id })
}

// registerWaitingSaves registers the requests that waited for an apply, in the order they came. One whose folder is
// applied still goes on waiting.
func (l *branchWorkerEventLoop) registerWaitingSaves() {
	saves := l.savesWaiting
	l.savesWaiting = nil
	for _, req := range saves {
		waited := *req
		waited.waited = true
		l.handleAttachCommitRequest(&waited)
	}
}

// saveInProgress names the earlier save a newly registered request would race for one window, or
// returns "". That is a request of the same person, and of the same change key or none (sameSaver),
// that is still waiting for a window, or that is collecting an open window, or a save a write's message
// filed for an open window whose request has not attached yet (awaitsFiledRequest): that window is
// taken as surely as one a request is attached to. A shared window the request may save is taken by
// any participant's save (window_sharing.go). A request that asks for the Next window does not
// race one that is collecting: it closes that window under the earlier save's message first. A request
// already waiting for its push holds no window, so it races nothing, and neither does a filed request:
// only its own window is open to it.
func (l *branchWorkerEventLoop) saveInProgress(pcr *pendingCommitRequest, attach v1alpha3.AttachPolicy) string {
	if pcr.boundWindow != "" {
		return ""
	}
	now := l.w.now()
	for _, earlier := range l.pendingCRs {
		if !earlier.sameSaver(pcr) {
			continue
		}
		if earlier.waiting(now) {
			return earlier.id.Namespace + "/" + earlier.id.Name
		}
		collecting := earlier.attached && l.windows.carrying(earlier.id) != nil
		if collecting && attach != v1alpha3.AttachNext {
			return earlier.id.Namespace + "/" + earlier.id.Name
		}
	}
	if attach == v1alpha3.AttachNext {
		return ""
	}
	return l.windows.savedBefore(pcr)
}

// savedBefore names the save that already holds an open window of the request's change, which no
// pending request of its own author does: a save a write's message filed, named after its window,
// or another participant's save of a shared window, which carries one message. "" when there is none.
func (s *commitWindows) savedBefore(pcr *pendingCommitRequest) string {
	for _, window := range s.windows {
		if !pcr.wouldSave(window) {
			continue
		}
		if window.awaitsFiledRequest() {
			return window.GitTargetNamespace + "/" + window.name
		}
		if window.shared && window.pendingCR != nil {
			return window.pendingCR.Namespace + "/" + window.pendingCR.Name
		}
	}
	return ""
}

// serviceCommitRequests runs after every loop wake: note foreign windows, resolve waiting requests
// whose attach deadline passed, attach the next waiting request to an open window, and re-arm the
// attach timer.
//
// Expiry runs BEFORE attach. When a request's deadline and a matching write are ready on the same
// wake, the request has already run out: it resolves, and the write keeps its own window.
func (l *branchWorkerEventLoop) serviceCommitRequests() {
	if len(l.pendingCRs) == 0 {
		l.stopAttachTimer()
		return
	}
	l.noteForeignWindow()
	l.expireWaitingCommitRequests()
	l.attachWaitingCommitRequests()
	l.rearmAttachTimer()
}

// waiting reports whether a request is still looking for a window it may attach to at now.
func (p *pendingCommitRequest) waiting(now time.Time) bool {
	return !p.attached && p.attachDeadline.After(now)
}

// noteForeignWindow records, on every waiting request, that a window it cannot attach to is open.
//
// It runs BEFORE attachWaitingCommitRequests and independently of it, because that function
// returns early when the window is already taken — so the scan inside it cannot be the place
// this is observed. It also runs on every pass rather than at expiry: the foreign window is
// finalized on its own timer, usually before this request's wait runs out.
//
// A window that MATCHES but already carries another request is not a mismatch. That is
// contention between two of one author's own saves, it resolves on the next window, and calling
// it a mismatch would attribute a queueing delay to the wrong cause.
//
// A request whose deadline has ALREADY passed is skipped: an event arriving at the moment of expiry
// would otherwise open a window, mark the overdue request, and resolve it as a mismatch in the same
// pass. Nothing refused that request; it waited out its whole wait with nothing open, which is the
// benign outcome.
func (l *branchWorkerEventLoop) noteForeignWindow() {
	now := l.w.now()
	for _, pcr := range l.pendingCRs {
		if !pcr.waiting(now) || pcr.sawForeignWindow {
			continue
		}
		foreign := l.windows.foreignTo(pcr)
		if foreign == nil {
			continue
		}
		pcr.sawForeignWindow = true
		l.w.Log.Info("CommitRequest is waiting on a window that belongs to someone else",
			"request", pcr.id.Namespace+"/"+pcr.id.Name,
			"requestAuthor", pcr.author.Username,
			"requestTarget", pcr.gitTargetNamespace+"/"+pcr.gitTargetName,
			"windowAuthor", foreign.Author,
			"windowTarget", foreign.GitTargetNamespace+"/"+foreign.GitTarget)
	}
}

// attachWaitingCommitRequests attaches, to each open window that carries no request yet, oldest
// first, the first-registered waiting request that matches it. A window carries at most one request;
// a second waits for the next window, and a request whose deadline has passed takes none.
func (l *branchWorkerEventLoop) attachWaitingCommitRequests() {
	now := l.w.now()
	for _, window := range l.windows.all() {
		// An attach closes the windows that are due (closeOrArmWindow), so a later one may be gone.
		if window.pendingCR != nil || !l.windows.isOpen(window) {
			continue
		}
		var first *pendingCommitRequest
		for _, pcr := range l.pendingCRs {
			if !pcr.waiting(now) || !pcr.matchesWindow(window) {
				continue
			}
			if first == nil || pcr.seq < first.seq {
				first = pcr
			}
		}
		if first != nil {
			l.attachToWindow(window, first)
		}
	}
}

// attachToWindow binds a request's message to an open window and replaces the window's timers with
// the request's own: the request's maxDuration runs from this attach, and so does its first idle
// interval. A zero maxDuration closes the window right here. The message is the window's to keep
// from now on, so it moves into the window's charge.
func (l *branchWorkerEventLoop) attachToWindow(window *openWindow, pcr *pendingCommitRequest) {
	now := l.w.now()
	// A window a save was filed for holds that save's message, and its charge, already.
	carried := window.pendingCR == nil && window.carriedMessage != "" && window.pendingMessage == pcr.message
	window.pendingMessage = pcr.message
	id := pcr.id
	window.pendingCR = &id
	pcr.attached = true
	pcr.attachedAt = now
	pcr.sharedChange = window.shared
	if !carried {
		l.windows.charge(window, attachCharge(pcr.message))
	}
	timers := windowTimers{noIdle: pcr.idleTimeout == nil, maxAt: now.Add(pcr.maxDuration)}
	if pcr.idleTimeout != nil {
		timers.idle = *pcr.idleTimeout
	}
	window.timers = timers
	window.lastWriteAt = now
	// The request replaces both timers: an idleTimeout it omits means no idle close.
	window.timerSources = WindowTimersRecord{
		Idle: timers.idle, NoIdle: timers.noIdle, IdleSource: v1alpha3.CommitWindowTimerSourceCommitRequest,
		Max: pcr.maxDuration, MaxSource: v1alpha3.CommitWindowTimerSourceCommitRequest,
	}
	pcr.window = window.name
	l.recordWindowAttached(window, pcr)
	l.w.setCommitRequestPhase(id, PhaseCollectingWindow)
	l.w.Log.Info("CommitRequest attached to open window",
		"request", id.Namespace+"/"+id.Name,
		"author", pcr.author.Username,
		"target", pcr.gitTargetNamespace+"/"+pcr.gitTargetName,
		"maxDuration", pcr.maxDuration.String())
	l.closeOrArmWindow()
}

// expireWaitingCommitRequests resolves every request whose attach deadline passed while it was
// still waiting. An attached request is not here: its window's timers close it, and whichever path
// closes the window resolves it. Requests expiring in the same pass are handled in registration
// order, so their empty commits land in Git in the order the saves were made.
func (l *branchWorkerEventLoop) expireWaitingCommitRequests() {
	now := l.w.now()
	var expired []*pendingCommitRequest
	for _, pcr := range l.pendingCRs {
		if !pcr.attached && !pcr.attachDeadline.After(now) {
			expired = append(expired, pcr)
		}
	}
	slices.SortFunc(expired, func(a, b *pendingCommitRequest) int { return cmp.Compare(a.seq, b.seq) })
	for _, pcr := range expired {
		id := pcr.id
		// Which of the two refusals this is depends on whether anything was open that this
		// request could not have: see pendingCommitRequest.expiryOutcome.
		outcome := pcr.expiryOutcome()
		if outcome == FinalizeNoOpenWindow {
			// NoWindow says the save saw no writes. On a target that refuses them that is not the
			// cause, and with CommitEmpty the empty commit would say so in Git: see write_gate.go.
			if err := l.w.requestWriteRefusal(l.w.ctx, pcr); err != nil {
				l.resolveCommitRequest(id, FinalizeResult{Err: err})
				continue
			}
		}
		if outcome == FinalizeNoOpenWindow && pcr.commitEmpty {
			decided, err := l.decideEmptyCommit(pcr)
			if err != nil {
				// The request asked for its message to be recorded and it was not: a failure, not
				// a benign NoWindow that would report Ready=True for a save that left no trace.
				l.resolveCommitRequest(id, FinalizeResult{Err: err})
				continue
			}
			if decided {
				continue // it now rides the empty commit, and the push resolves it
			}
		}
		l.resolveCommitRequest(id, FinalizeResult{Outcome: outcome})
	}
}

// decideEmptyCommit decides an empty commit recording a request's message, for a request that ran
// out of time to attach and asked for whenNothingToCommit: CommitEmpty. Every reason the empty
// commit cannot be made is returned, including a write gate (an empty commit is a write too), so
// the request fails instead of reporting a save it did not make. Once decided, the request rides
// the empty commit like an attached request rides its window: a remote that cannot be reached holds
// it, and only a failure of the commit itself fails it.
func (l *branchWorkerEventLoop) decideEmptyCommit(pcr *pendingCommitRequest) (bool, error) {
	pendingWrite, err := l.w.buildEmptyCommitWrite(l.w.ctx, pcr)
	if err != nil {
		l.w.Log.Error(err, "Cannot build the empty commit recording a CommitRequest",
			"request", pcr.id.Namespace+"/"+pcr.id.Name)
		return false, fmt.Errorf("record the message in an empty commit: %w", err)
	}
	// The save ends its keyed change here, where its empty commit is decided, as a save attached to a
	// window ends it where the window closes: a window of the key that closes while the empty commit
	// waits for its push is the next change's, never this one's.
	l.finishChange(pcr, pcr.changeKey)
	// An empty commit that fails for good resolves the request itself, so either way the request
	// is no longer the caller's to resolve.
	l.decide(*pendingWrite)
	return true, nil
}

// buildEmptyCommitWrite assembles the record commit's write, phrased and signed like every other
// commit the target makes and authored by the request's submitter. A target that refuses writes
// gets none, and the refusal is returned (see write_gate.go).
func (w *BranchWorker) buildEmptyCommitWrite(
	ctx context.Context,
	pcr *pendingCommitRequest,
) (*PendingWrite, error) {
	metadata, err := w.resolveTargetMetadata(ctx, pcr.gitTargetName, pcr.gitTargetNamespace)
	if err != nil {
		return nil, err
	}
	if err := targetWriteRefusal(metadata.Suspend); err != nil {
		return nil, err
	}
	provider, err := w.getGitProvider(ctx)
	if err != nil {
		return nil, err
	}
	signer, err := getCommitSigner(ctx, w.Client, provider)
	if err != nil {
		return nil, err
	}
	id := pcr.id
	return &PendingWrite{
		Kind:          PendingWriteEmptyCommit,
		CommitMessage: pcr.message,
		ChangeKey:     pcr.changeKey,
		CommitConfig: ResolveCommitConfig(provider.Spec.Commit).
			WithTargetMessage(metadata.CommitMessage),
		Signer:             signer,
		GitTargetName:      pcr.gitTargetName,
		GitTargetNamespace: pcr.gitTargetNamespace,
		Targets: map[pendingTargetKey]ResolvedTargetMetadata{
			{Name: pcr.gitTargetName, Namespace: pcr.gitTargetNamespace}: metadata,
		},
		RequestAuthor:      pcr.author,
		RequestAttribution: pcr.attribution,
		CommitRequest:      &id,
	}, nil
}

// handleWithdrawCommitRequest cancels a request the worker has not acted on: one that is only
// waiting for a window, or that was never registered at all. A request attached to a window or
// already committed is held, and withdrawing it is a no-op; the controller reads the held phase and
// keeps waiting. Either way the worker's answer and the controller's agree.
func (l *branchWorkerEventLoop) handleWithdrawCommitRequest(req *AttachCommitRequest) {
	id := req.id()
	if l.w.hasCommitRequestOutcome(id) {
		return // already resolved, or already withdrawn.
	}
	if pcr, ok := l.pendingCRs[id]; l.waitsForApply(id) || (ok && (pcr.attached || pcr.waited)) {
		// One that waited for an apply still has its attachTimeout, which the controller's bound counts from the
		// request's creation.
		l.w.Log.Info("CommitRequest withdraw ignored: the worker already holds it",
			"request", id.Namespace+"/"+id.Name)
		return
	}
	l.resolveCommitRequest(id, FinalizeResult{Err: ErrCommitRequestWithdrawn})
	l.rearmAttachTimer()
}

// resolveCommitRequest records a request's terminal outcome for the controller to
// poll and forgets it from the pending set.
func (l *branchWorkerEventLoop) resolveCommitRequest(id commitRequestID, result FinalizeResult) {
	if result.Branch == "" {
		result.Branch = l.w.Branch
	}
	pcr := l.pendingCRs[id]
	if pcr != nil && result.Err == nil && result.Outcome != FinalizeSaveInProgress {
		// A request that ends without a window, or before its window closed, finishes its change here.
		// A refused one saved nothing, and leaves the change to the save that took its place.
		l.finishChange(pcr, pcr.changeKey)
	}
	if pcr != nil && pcr.closedEarlyBy != "" {
		result.WindowClosedEarly = pcr.closedEarlyBy.metricLabel()
	}
	if pcr != nil {
		result.Timing.AttachedAt, result.Timing.ClosedAt = pcr.attachedAt, pcr.closedAt
		if pcr.window != "" {
			result.Window = &WindowName{Name: pcr.window, Namespace: pcr.gitTargetNamespace}
		}
		result.EarlierWindows = pcr.earlierWindows
		result.FiledWindowClosed = pcr.closedBeforeAttach
	}
	result.Timing.ResolvedAt = l.w.now()
	l.w.recordCommitRequestOutcome(id, result)
	delete(l.pendingCRs, id)
	l.w.setCommitRequestPhase(id, "")
	l.w.Log.Info("CommitRequest resolved",
		"request", id.Namespace+"/"+id.Name,
		"outcome", string(result.Outcome),
		"commit", result.CommitHash(),
		"windowClosedEarly", result.WindowClosedEarly,
		"err", result.Err)
}

// finishChange ends the request's change of key: the request takes the windows of the change that
// closed before it, and the change is forgotten, so a later write of the key starts a new one. key is
// the key of the window the request attached to, as that window has it when it closes, which a request
// without a key of its own takes too; for a request that attached to no window, its own. It runs once
// per request, when the request is bound to its write (its window closes, or its empty commit is
// decided) or, for a request that ends without either, when it resolves.
func (l *branchWorkerEventLoop) finishChange(pcr *pendingCommitRequest, key string) {
	if key == "" || pcr.finishedChange {
		return
	}
	pcr.finishedChange = true
	if !pcr.attached && l.changes.sharedChangeOf(pcr) {
		pcr.sharedChange = true
	}
	pcr.earlierWindows = l.changes.earlier(pcr.change(key), pcr.window)
	l.changes.finished(pcr.change(key))
}

// rearmAttachTimer arms the timer for the earliest attach deadline among waiting requests, so a
// request no window reaches still resolves on time.
func (l *branchWorkerEventLoop) rearmAttachTimer() {
	var earliest time.Time
	for _, pcr := range l.pendingCRs {
		if pcr.attached {
			continue
		}
		if earliest.IsZero() || pcr.attachDeadline.Before(earliest) {
			earliest = pcr.attachDeadline
		}
	}
	if earliest.IsZero() {
		l.stopAttachTimer()
		return
	}
	l.attachTimerAt = earliest
	delay := earliest.Sub(l.w.now())
	if delay < 0 {
		delay = 0
	}
	if l.attachTimer == nil {
		l.attachTimer = time.NewTimer(delay)
		return
	}
	if !l.attachTimer.Stop() {
		select {
		case <-l.attachTimer.C:
		default:
		}
	}
	l.attachTimer.Reset(delay)
}

func (l *branchWorkerEventLoop) stopAttachTimer() {
	if l.attachTimer == nil {
		return
	}
	if !l.attachTimer.Stop() {
		select {
		case <-l.attachTimer.C:
		default:
		}
	}
	l.attachTimer = nil
	l.attachTimerAt = time.Time{}
}
