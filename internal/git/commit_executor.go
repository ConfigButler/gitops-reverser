// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// executePendingWrites commits each write in order on top of the checkout, and stops at the first
// that fails, undoing the whole batch. It is the first commit of a decided write; a replay of
// writes committed before goes through replayPendingWrites instead.
func (w *BranchWorker) executePendingWrites(
	ctx context.Context,
	repo *gogit.Repository,
	pendingWrites []PendingWrite,
) (int, error) {
	commitsCreated, _, err := w.runPendingWrites(ctx, repo, pendingWrites, false)
	return commitsCreated, err
}

// replayPendingWrites commits retained writes again onto a fresh root, and returns how many of them
// the checkout holds afterwards.
//
// A write is accepted against the tree it was first committed on, and the tree it is replayed onto
// can refuse it: somebody else changed its folder in the meantime. That refusal is a final answer
// about that one write, and the writes after it have no reason to wait on it, so the replay skips
// it and goes on. The skipped write is stamped with its refusal (replayRefusal), and the loop
// settles it the way it settles a refusal at first commit. Any other failure says nothing final
// about the write it hit, so it abandons the whole replay, as before, and nothing is stamped.
func (w *BranchWorker) replayPendingWrites(
	ctx context.Context,
	repo *gogit.Repository,
	pendingWrites []PendingWrite,
) (int, error) {
	// A stamp describes the checkout the last completed replay produced, so a replay that starts
	// clears them all, and only one that completes leaves any behind.
	for i := range pendingWrites {
		pendingWrites[i].replayRefusal = nil
	}
	_, refusals, err := w.runPendingWrites(ctx, repo, pendingWrites, true)
	if err != nil {
		return 0, err
	}
	for i, refusal := range refusals {
		pendingWrites[i].replayRefusal = refusal
	}
	return len(pendingWrites) - len(refusals), nil
}

// runPendingWrites is the loop both execute the writes with. With skipRefused, a write the
// acceptance gate refuses is undone on its own and recorded in the returned map by index, instead
// of failing the batch.
func (w *BranchWorker) runPendingWrites(
	ctx context.Context,
	repo *gogit.Repository,
	pendingWrites []PendingWrite,
	skipRefused bool,
) (int, map[int]error, error) {
	worktree, err := repo.Worktree()
	if err != nil {
		return 0, nil, fmt.Errorf("failed to get worktree: %w", err)
	}

	// Where the batch starts, so a write that fails part-way can be undone locally: see
	// restoreWorktree. An unborn branch has no commit to return to, and falls back to a reset.
	start := headOr(repo, plumbing.ZeroHash)

	commitsCreated := 0
	refusals := map[int]error{}

	// Index over the slice so the per-write commit hash is written back onto the
	// caller's PendingWrite (§6.5): a CommitRequest riding a write resolves to this
	// SHA on push, and a rebase-replay (which re-runs this loop on the retained
	// writes) refreshes it to the post-rebase hash.
	for i := range pendingWrites {
		// Where this write starts: a refused write is undone back to here, keeping the writes
		// before it.
		before := headOr(repo, start)
		created, hash, source, err := w.executePendingWrite(ctx, repo, worktree, &pendingWrites[i])
		var made *v1alpha3.LastCommit
		if err == nil && !hash.IsZero() {
			made, err = describeCommit(repo, hash)
		}
		if err != nil && skipRefused && undoRefusedWrite(repo, before, err) {
			refusals[i] = err
			// The edits of it are in no commit: a later write of the same object has to bring them.
			unwritten := objectsOf(pendingWrites[i].Events)
			for j := i + 1; j < len(pendingWrites); j++ {
				writtenWhole(pendingWrites[j].Events, unwritten)
			}
			continue
		}
		if err != nil {
			// A write can fail after it has staged part of its change, so the worktree may now
			// hold content nobody asked for, and a cycle that planned on top of it would commit it
			// under an unrelated author. Returning to where the batch started clears it without a
			// round trip; only if that fails is the worktree left for a reset from the remote.
			if restoreErr := restoreWorktree(repo, start); restoreErr != nil {
				w.Log.V(1).Info("Could not undo a failed write locally", "error", restoreErr.Error())
				w.markWorktreeDirty("execute pending write failed")
			}
			return commitsCreated, nil, err
		}
		pendingWrites[i].CommitSHA = hash
		pendingWrites[i].lastCommit = made
		pendingWrites[i].emptyCommitted = pendingWrites[i].mayCommitEmpty() && isEmptyCommit(repo, hash)
		// Stamped for the same reason the hash is: publishCommitsForPush runs after the push and
		// would otherwise recompute the source from the write, which cannot know that a
		// requestTemplate render failed back here at commit time.
		pendingWrites[i].committedMessageSource = source
		commitsCreated += created
		// A new revision: every window planned on the tree before it is planned again (window_touch.go).
		if created > 0 {
			w.checkoutCommits.Add(1)
		}
	}

	return commitsCreated, refusals, nil
}

// headOr is the commit HEAD points at, or fallback when it cannot be read.
func headOr(repo *gogit.Repository, fallback plumbing.Hash) plumbing.Hash {
	if head, err := repo.Head(); err == nil {
		return head.Hash()
	}
	return fallback
}

// undoRefusedWrite reports whether err is the acceptance gate refusing a write, or a write that puts an
// object back and was overtaken by a newer push (errFallBackOvertaken), and that write was undone back to before, the commit it started on. A refusal that cannot be undone fails the batch
// like any other error.
func undoRefusedWrite(repo *gogit.Repository, before plumbing.Hash, err error) bool {
	var refused *manifestanalyzer.AcceptanceRefusedError
	return (errors.As(err, &refused) || errors.Is(err, errFallBackOvertaken)) && restoreWorktree(repo, before) == nil
}

// windowTarget is the GitTarget a window's write belongs to: the target its events were routed
// to, as the window recorded it when it opened.
func (p PendingWrite) windowTarget() (string, string) {
	for i := range p.Events {
		if p.Events[i].GitTargetName != "" {
			return p.Events[i].GitTargetName, p.Events[i].GitTargetNamespace
		}
	}
	return p.GitTargetName, p.GitTargetNamespace
}

// restoreWorktree undoes a batch that failed part-way: the branch goes back to the commit the batch
// started on, discarding any commits it made, and the worktree back to that commit's tree, leftovers
// included (discardWorktreeLeftovers). The checkout then holds exactly what it held before the
// batch, which is what checkoutApplied still says, so nothing has to be fetched.
func restoreWorktree(repo *gogit.Repository, start plumbing.Hash) error {
	if start.IsZero() {
		return errors.New("the branch had no commit to return to")
	}
	worktree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("get worktree: %w", err)
	}
	if err := worktree.Reset(&gogit.ResetOptions{Commit: start, Mode: gogit.HardReset}); err != nil {
		return fmt.Errorf("reset to %s: %w", start, err)
	}
	return discardWorktreeLeftovers(repo)
}

// retained reports whether the loop keeps this write once it is committed: a write that changes
// nothing in Git does not exist (docs/design/applier-echoes.md, F2), so a write whose plan left no
// action, a window or a resync alike, is neither retained nor pushed. A save is the exception: it
// keeps its objects, and the push decides its outcome (resolvePushedCommitRequests). The checkout
// counts the same writes (checkoutApplied), so the two can never disagree.
func (p PendingWrite) retained() bool {
	switch {
	case p.Kind == PendingWriteEmptyCommit || p.CommitRequest != nil:
		return true
	case p.Kind == PendingWriteResync:
		return p.resyncActions == nil || !p.resyncActions.empty()
	default:
		return len(p.Events) > 0
	}
}

// keepsEveryObject reports whether a write keeps the objects whose plan changed nothing: a save does
// (docs/design/applier-echoes.md, decision 9), and a write of objects that folder-apply applies, as long as it changes
// anything. What that one says can change until it is pushed (refill), so an object that is no change to this tree can
// be one later.
func (p PendingWrite) keepsEveryObject(anyChanges bool) bool {
	return p.CommitRequest != nil || p.AllowEmpty || p.refilled && anyChanges
}

func (p PendingWrite) path() string {
	if targetPath := p.Target().Path; targetPath != "" {
		return targetPath
	}
	for _, event := range p.Events {
		if event.Path != "" {
			return event.Path
		}
	}
	return ""
}

// messageResolution is the single decision about where one write's commit message comes from.
// commitMetadata renders by it and commits_total is labelled by it, so the metric cannot report a
// source the renderer did not use.
type messageResolution int

const (
	// messageResolutionUnsupported is a write whose kind has no message path at all.
	messageResolutionUnsupported messageResolution = iota
	// messageResolutionPreRendered is a resync, which renders the target's reconcile template
	// itself and hands the result over as the write's message. That is generated text, not a
	// request's override, so the CommitRequest literal contract does not bind it: an operator's
	// reconcile template may legitimately be long or contain a tab.
	messageResolutionPreRendered
	// messageResolutionRequest is a message a CommitRequest supplied, used verbatim.
	messageResolutionRequest
	// messageResolutionRequestTemplate is a CommitRequest's message framed by the target's
	// requestTemplate. The request's own bytes are never parsed — they ride in as .RequestMessage —
	// so the formatting policy is the operator's while the message stays the requester's.
	messageResolutionRequestTemplate
	// messageResolutionRequestFallback is a requestTemplate that failed to render, so the literal
	// was committed instead. Never returned by resolveMessage: it is decided at render time and
	// stamped onto the write, because a silent, SUCCESSFUL commit is otherwise invisible.
	messageResolutionRequestFallback
	// messageResolutionLiveTemplate renders liveTemplate for a live window.
	messageResolutionLiveTemplate
)

// resolveMessage classifies where this write's message comes from. It states the precedence
// once; every caller reads the result rather than re-testing the conditions.
func (p PendingWrite) resolveMessage() messageResolution {
	switch {
	case p.Kind == PendingWriteResync:
		return messageResolutionPreRendered
	// Framing is bound to the kinds a CommitRequest's message produces, not merely to "carries a
	// message": the window it attached to, which finalizes as PendingWriteCommit, and the empty
	// commit of a request no window reached. Both are "a commit whose CommitRequest supplied a
	// message", which is what requestTemplate frames; a resync's message is never the requester's.
	case (p.Kind == PendingWriteCommit || p.Kind == PendingWriteEmptyCommit) &&
		p.CommitMessage != "" &&
		p.CommitConfig.Message.RequestTemplate != "":
		return messageResolutionRequestTemplate
	case p.CommitMessage != "":
		return messageResolutionRequest
	case p.Kind == PendingWriteCommit:
		return messageResolutionLiveTemplate
	default:
		return messageResolutionUnsupported
	}
}

// label is the commits_total `message_source` value for this resolution.
func (r messageResolution) label() string {
	switch r {
	case messageResolutionRequest:
		return messageSourceCommitRequest
	case messageResolutionRequestTemplate:
		return messageSourceCommitRequestFramed
	case messageResolutionRequestFallback:
		return messageSourceCommitRequestFallback
	case messageResolutionPreRendered:
		return messageSourceReconcile
	case messageResolutionLiveTemplate:
		return messageSourceLive
	case messageResolutionUnsupported:
		// An unsupported kind fails to render, so it creates no commit and never reaches the
		// counter. Name it rather than folding it into a real source if that ever changes.
		return messageSourceUnknown
	default:
		return messageSourceUnknown
	}
}

// messageSource is the commits_total `message_source` label for this write.
//
// It prefers the source stamped at commit time, because that is the only one that knows whether a
// requestTemplate actually rendered. An unstamped write — one that never reached the executor, as
// in a unit test — falls back to what the write itself implies.
func (p PendingWrite) messageSource() string {
	if p.committedMessageSource != messageResolutionUnsupported {
		return p.committedMessageSource.label()
	}
	return p.resolveMessage().label()
}

// commitMetadata builds one commit's message and options, and reports the message source it
// actually committed under — which is not always what resolveMessage predicted, because a
// requestTemplate that fails to render falls back to the literal. The caller stamps that back onto
// the write so the commits counter tells the truth; see executePendingWrites.
func (p PendingWrite) commitMetadata() (string, *gogit.CommitOptions, messageResolution, error) {
	var message string
	var err error
	resolution := p.resolveMessage()
	switch resolution {
	case messageResolutionPreRendered:
		message = p.CommitMessage
	case messageResolutionRequest:
		// No requestTemplate: the message as written, then the trailers, as the default framing.
		if err = ValidateLiteralCommitMessage(p.CommitMessage); err == nil {
			message = withTrailers(p.CommitMessage, p.liveMessageData().Trailers())
		}
	case messageResolutionRequestTemplate:
		// Validated on THIS arm too, not just the verbatim one. The literal reaches Git either
		// way — framed on success, and by itself on the fallback below — so framing must not
		// become a route that smuggles a message past the check the verbatim path enforces.
		// The controller validates earlier (commitrequest_controller.go), which makes this
		// belt-and-braces rather than reachable today; it is exactly the kind of invariant that
		// stops being true once a second producer of PendingWrite appears.
		if err = ValidateLiteralCommitMessage(p.CommitMessage); err == nil {
			message, resolution = p.framedRequestMessage()
		}
	case messageResolutionLiveTemplate:
		message, err = renderLiveCommitMessage(p, p.CommitConfig)
	case messageResolutionRequestFallback:
		// resolveMessage never returns it; only framedRequestMessage produces it, below.
		err = fmt.Errorf("unsupported pending write kind %q", p.Kind)
	case messageResolutionUnsupported:
		err = fmt.Errorf("unsupported pending write kind %q", p.Kind)
	default:
		err = fmt.Errorf("unsupported pending write kind %q", p.Kind)
	}
	if err != nil {
		return "", nil, messageResolutionUnsupported, err
	}
	// After every template: a shared window's co-authors are the operator's to credit, not the
	// template's to leave out (window_sharing.go).
	message = withCoAuthors(message, p.CoAuthors)
	log.Log.V(1).Info("Selected commit message", "source", resolution.label())
	return message, commitOptionsFor(p, p.CommitConfig, p.Signer, time.Now()), resolution, nil
}

// framedRequestMessage renders the target's requestTemplate around an attached CommitRequest's
// message, falling back to that message verbatim if the render fails.
//
// The fallback deviates from liveTemplate, where a render failure fails the write, and the
// deviation is the point: here a correct, non-lossy answer is always in hand, because the literal
// already passed ValidateLiteralCommitMessage at admission. Failing would discard the requester's
// save AND every other author's retained events in the same window, to punish a formatting mistake
// that ValidateCommitConfig should have caught at GitTarget admission and that the fallback makes
// harmless.
//
// It is never silent. The Error log names the target, and the returned resolution moves the commit
// to message_source="commit_request_fallback" — because a fallback is a SUCCESSFUL commit, so no
// condition moves, nothing is refused, and a rate is the only way an operator sees a template that
// has quietly stopped applying.
//
// It returns no error, and cannot: "this failed" is not an outcome here, which is the whole point.
func (p PendingWrite) framedRequestMessage() (string, messageResolution) {
	framed, err := renderRequestCommitMessage(p, p.CommitConfig)
	if err != nil {
		log.Log.Error(err, "requestTemplate failed to render; committing the CommitRequest message verbatim",
			"gitTarget", p.Target().Namespace+"/"+p.Target().Name)
		return withTrailers(p.CommitMessage, p.liveMessageData().Trailers()),
			messageResolutionRequestFallback
	}
	return framed, messageResolutionRequestTemplate
}

// executePendingWrite commits one write. Its first execution decides its actions on the tree it is
// committed on, and records them on the write (actionsDecided); every later one, a replay, applies
// those actions.
func (w *BranchWorker) executePendingWrite(
	ctx context.Context,
	repo *gogit.Repository,
	worktree *gogit.Worktree,
	pendingWrite *PendingWrite,
) (int, plumbing.Hash, messageResolution, error) {
	switch pendingWrite.Kind {
	case PendingWriteEmptyCommit:
		return w.executeEmptyCommit(ctx, worktree, *pendingWrite)
	case PendingWriteResync:
		// Resync writes never carry a CommitRequest, so their commit hash is unused;
		// report ZeroHash to keep the per-write SHA bookkeeping uniform.
		created, err := w.executeResyncPendingWrite(ctx, repo, worktree, pendingWrite)
		return created, plumbing.ZeroHash, messageResolutionPreRendered, err
	case PendingWriteCommit:
		return w.executeEventWrite(ctx, repo, worktree, pendingWrite)
	default:
		return 0, plumbing.ZeroHash, messageResolutionUnsupported,
			fmt.Errorf("unsupported pending write kind %q", pendingWrite.Kind)
	}
}

// executeEventWrite applies a grouped window's events and commits them. The
// first time, the write keeps only the events whose plan changed the tree: an object that changed
// nothing is no action, and a replay must not plan it again onto a newer tip, where it would revert
// what that tip changed (docs/design/applier-echoes.md, F2). A save keeps every object.
// settleUnchanged takes back the bootstrap files staged for a write that changed nothing, and reports
// whether the write is done: it commits nothing, unless it records an empty commit. The index is
// shared by every GitTarget on the branch: bootstrap files left staged would ride the next commit,
// which may be another GitTarget's, out of the folder its window was planned in. An empty commit
// records a message and changes no file, as its window's plan says: the bootstrap files a write would
// bring go with the write that did not happen.
func settleUnchanged(worktree *gogit.Worktree, planned []Event, anyChanges, recordEmpty bool) (bool, error) {
	if anyChanges {
		return false, nil
	}
	if err := discardUncommittedBootstrap(worktree, planned); err != nil {
		return true, err
	}
	return !recordEmpty, nil
}

func (w *BranchWorker) executeEventWrite(
	ctx context.Context,
	repo *gogit.Repository,
	worktree *gogit.Worktree,
	pendingWrite *PendingWrite,
) (int, plumbing.Hash, messageResolution, error) {
	if len(pendingWrite.Events) == 0 {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, nil
	}

	target := pendingWrite.Target()
	encryptionPath := filepath.Join(worktree.Filesystem().Root(), sanitizePath(pendingWrite.path()))
	if err := configureSecretEncryptionWriter(
		w.contentWriter,
		encryptionPath,
		target.EncryptionConfig,
	); err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported,
			fmt.Errorf("configure secret encryptor: %w", err)
	}

	first := !pendingWrite.actionsDecided
	w.decidedNoOpsStayNoOps(ctx, pendingWrite, func() (*treeView, error) { return w.worktreeView(worktree) })
	planned := pendingWrite.plannedEvents()
	anyChanges, plannedChangedBy, kept, err := w.planPendingWriteEvents(
		ctx, repo, worktree, planned, pendingWrite.Targets)
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, err
	}
	pendingWrite.keptFromGit = kept
	changedBy := pendingWrite.byEvent(plannedChangedBy)
	if first {
		pendingWrite.actionsDecided = true
		if !pendingWrite.keepsEveryObject(anyChanges) {
			logDroppedRequests(ctx, pendingWrite.Events, changedBy, "the object's state already matches Git")
			pendingWrite.Events = eventsThatChanged(pendingWrite.Events, changedBy)
			changedBy = nil // every event kept changed this tree
		}
	}
	// Which objects this commit writes is decided afresh on every execution: a replay onto a newer
	// tip can write an object the first plan left unchanged, or leave one unchanged that it wrote.
	pendingWrite.changedBy = changedBy
	recordEmpty := !anyChanges && pendingWrite.AllowEmpty && !target.Suspend
	if done, err := settleUnchanged(worktree, planned, anyChanges, recordEmpty); done {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, err
	}
	// Before the commit, not after it: a window that changes other files than its plan may have been
	// open beside one that changes them too, and committing it could put an older value over a newer
	// one. The caller undoes the worktree.
	checked, err := w.checkPlan(worktree, pendingWrite, first)
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, err
	}

	commitMessage, commitOptions, source, err := pendingWrite.commitMetadata()
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, err
	}
	// A window whose writes changed nothing still commits when its CommitRequest asked to record
	// its message: whenNothingToCommit: CommitEmpty.
	commitOptions.AllowEmptyCommits = recordEmpty

	hash, err := worktree.Commit(commitMessage, commitOptions)
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported,
			fmt.Errorf("failed to create commit: %w", err)
	}
	w.logPlanChecked(repo, hash, pendingWrite, checked)

	log.FromContext(ctx).Info(
		"git commit created",
		"events",
		len(pendingWrite.Events),
		"message",
		commitMessage,
	)
	return 1, hash, source, nil
}

// eventsThatChanged is the events whose plan changed the tree, in order: events itself when every
// one did.
func eventsThatChanged(events []Event, changedBy []bool) []Event {
	if !slices.Contains(changedBy, false) {
		return events
	}
	kept := make([]Event, 0, len(events))
	for i := range events {
		if changedBy[i] {
			kept = append(kept, events[i])
		}
	}
	return kept
}

// unchangedNotRetained is events with the records of each event whose plan changed nothing marked
// not retained: a save keeps such an object in its commit, and a replay can find an object unchanged
// on a newer tip, and the commit writes no version of it. The CommitEmpty commit of a window that
// changed nothing therefore carries its records, none retained. changedBy is by event, as planned;
// nil when every event changed the tree.
func unchangedNotRetained(events []Event, changedBy []bool) []Event {
	if len(changedBy) != len(events) || !slices.Contains(changedBy, false) {
		return events
	}
	out := slices.Clone(events)
	for i := range out {
		if !changedBy[i] {
			out[i].Requests = notRetained(out[i].Requests)
		}
	}
	return out
}

// logDroppedRequests logs, at debug level, the records of each event whose plan changed nothing: the
// object is not in the commit, so its records are not either. The log is where such a request can
// still be traced; reason says why the event is no action.
func logDroppedRequests(ctx context.Context, events []Event, changedBy []bool, reason string) {
	logger := log.FromContext(ctx).V(1)
	if !logger.Enabled() {
		return
	}
	for i := range events {
		if changedBy[i] {
			continue
		}
		for _, record := range events[i].Requests {
			logger.Info("Request record dropped: its object is not in the commit",
				"auditID", record.AuditID, "match", string(record.Match),
				"resource", events[i].Identifier.String(), "resourceVersion", record.ResourceVersion,
				"reason", reason)
		}
	}
}

// decidedNoOpsStayNoOps keeps an event that was no change over the tree its write was decided on from
// becoming one over now, the tree the write's first commit is planned on, when a reset since may have
// brought commits from outside: the event carries no intent, and a change now would write the live
// state over what such a commit changed. A window's write drops it, as its first commit drops an event
// that changes nothing; a save keeps it in its commits, and plans it in none (recordOnly). An event
// that is no change over both trees is left to the plan, as ever.
//
// The decision's tree is known only when the write was decided over the checkout or over the tree
// the write before it leaves (decisionView). When it is not, the write is planned over now, as it was
// before: dropping an event on a guess could lose a live change, and no later write brings that one
// back until a resync, while a change planned over now is the cluster's state.
func (w *BranchWorker) decidedNoOpsStayNoOps(ctx context.Context, p *PendingWrite, now func() (*treeView, error)) {
	if p.actionsDecided || p.decidedOn == nil || w.checkoutResets.Load() == p.decidedResets {
		return
	}
	stale := w.staleNoOps(p, now)
	if stale == nil {
		return
	}
	if !p.keepsEveryObject(false) {
		if ctx == nil {
			ctx = context.Background()
		}
		logDroppedRequests(ctx, p.Events, notStale(stale), "the object's state matched Git when the write was decided")
		p.Events = eventsThatChanged(p.Events, notStale(stale))
		return
	}
	if p.recordOnly == nil {
		p.recordOnly = make([]bool, len(p.Events))
	}
	for i := range stale {
		p.recordOnly[i] = p.recordOnly[i] || stale[i]
	}
}

// staleNoOps says, by event of the write, which planned event was no change over the tree the write
// was decided on and is one over now. Nil when none is, or either plan fails: the commit's own plan
// then decides, as it did before.
func (w *BranchWorker) staleNoOps(p *PendingWrite, now func() (*treeView, error)) []bool {
	md, events := p.Target(), p.plannedEvents()
	_, atDecision, err := w.plannedEventChanges(p.decidedOn, md, events)
	if err != nil || !slices.Contains(atDecision, false) {
		return nil
	}
	view, err := now()
	if err != nil {
		return nil
	}
	_, atNow, err := w.plannedEventChanges(view, md, events)
	if err != nil {
		return nil
	}
	stale := make([]bool, len(events))
	for i := range events {
		stale[i] = !atDecision[i] && atNow[i]
	}
	if !slices.Contains(stale, true) {
		return nil
	}
	return p.byEvent(stale)
}

// notStale is the events to keep: those stale does not mark.
func notStale(stale []bool) []bool {
	keep := make([]bool, len(stale))
	for i := range stale {
		keep[i] = !stale[i]
	}
	return keep
}

// plannedEvents is the events a commit of the write plans: every event but those a save records only.
func (p PendingWrite) plannedEvents() []Event {
	if !slices.Contains(p.recordOnly, true) {
		return p.Events
	}
	planned := make([]Event, 0, len(p.Events))
	for i := range p.Events {
		if !p.recordOnly[i] {
			planned = append(planned, p.Events[i])
		}
	}
	return planned
}

// byEvent spreads a value by planned event (plannedEvents) over every event of the write: an event
// recorded only gets false. Nil stays nil.
func (p PendingWrite) byEvent(planned []bool) []bool {
	if planned == nil || !slices.Contains(p.recordOnly, true) {
		return planned
	}
	out := make([]bool, len(p.Events))
	j := 0
	for i := range p.Events {
		if p.recordOnly[i] {
			continue
		}
		out[i] = planned[j]
		j++
	}
	return out
}

// viewAfter is the view of the tree a write not committed yet leaves over the tree it was decided on.
// Nil when that tree is not known, or the write cannot be planned over it.
func (w *BranchWorker) viewAfter(p *PendingWrite) *treeView {
	view := p.decidedOn
	if view == nil || p.Kind != PendingWriteCommit {
		return view
	}
	changes, err := w.plannedChanges(view, p.Target(), p.plannedEvents())
	if err != nil {
		return nil
	}
	if len(changes) == 0 {
		return view
	}
	return &treeView{graph: view.graph.Candidate(changes), links: view.links, unheld: view.unheld, stores: view.stores}
}

// planPendingWriteEvents plans a write's events onto the worktree, one GitTarget base at a time, and
// reports whether the tree changed and, per event and in order, whether that event changed it, and
// what an edit left as Git has it (PendingWrite.keptFromGit). An event of a suspended target changes
// nothing.
func (w *BranchWorker) planPendingWriteEvents(
	ctx context.Context,
	repo *gogit.Repository,
	worktree *gogit.Worktree,
	events []Event,
	targets map[pendingTargetKey]ResolvedTargetMetadata,
) (bool, []bool, map[string][]string, error) {
	// Plan-then-flush each GitTarget subtree once: build the structure model, resolve
	// every event to a single-identity action, apply to hydrated file buffers, and
	// flush dirty/deleted files. A grouped window is single-target, so this is usually
	// one base path.
	byBase, indexes := groupEventsByBaseWithIndex(events)
	changedBy := make([]bool, len(events))
	kept := map[string][]string{}
	anyChanges := false
	for _, base := range sortedBaseKeys(byBase) {
		// A suspended target scans and publishes what it resolved, and writes nothing. The scan
		// is not skipped with the write: dropping it would leave status.placement frozen at
		// whatever the folder looked like when suspension began, which is exactly when a stale
		// answer costs the most. Its events are dropped rather than deferred — resuming replays
		// the cluster's current state on the next resync, not a backlog of stale intermediate
		// ones.
		if md, ok := targetForBase(targets, base); ok && md.Suspend {
			if err := w.refuseUnsafeWorktree(ctx, worktree, base, md); err != nil {
				return false, nil, nil, err
			}
			log.FromContext(ctx).V(1).Info("live write suppressed: GitTarget is suspended",
				"gitTarget", md.Namespace+"/"+md.Name, "path", base, "events", len(byBase[base]))
			continue
		}

		// Stage this path's bootstrap files before any resource write into it.
		//
		// It is INSIDE the loop, and after the suspend gate, because both matter. Bootstrap
		// staging writes README.md (and .sops.yaml) into the path and adds them to the
		// index, and the index is shared by every target on this branch — so staging for a
		// suspended path meant the next active target's commit carried those files into the
		// suspended target's folder. A suspended target must leave no trace in a commit,
		// including one it did not author. The resync path already had this ordering.
		for _, event := range byBase[base] {
			if err := ensureBootstrapTemplateInPath(repo, base, event.BootstrapOptions); err != nil {
				return false, nil, nil, err
			}
		}

		changed, baseChangedBy, baseKept, err := w.planEventsToWorktree(
			ctx,
			worktree,
			base,
			byBase[base],
			placementPolicyForBase(targets, base),
			namespacePolicyForBase(targets, base),
			pruneModeForBase(targets, base),
		)
		if err != nil {
			return false, nil, nil, err
		}
		maps.Copy(kept, baseKept)
		if changed {
			anyChanges = true
		}
		for j, i := range indexes[base] {
			changedBy[i] = baseChangedBy[j]
		}
	}
	return anyChanges, changedBy, kept, nil
}

// executeEmptyCommit commits a CommitRequest's message with an untouched tree: what a request that
// ran out of time to attach leaves when it asked for whenNothingToCommit: CommitEmpty.
func (w *BranchWorker) executeEmptyCommit(
	ctx context.Context,
	worktree *gogit.Worktree,
	pendingWrite PendingWrite,
) (int, plumbing.Hash, messageResolution, error) {
	message, options, source, err := pendingWrite.commitMetadata()
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported, err
	}
	options.AllowEmptyCommits = true
	hash, err := worktree.Commit(message, options)
	if err != nil {
		return 0, plumbing.ZeroHash, messageResolutionUnsupported,
			fmt.Errorf("failed to create the empty commit: %w", err)
	}
	log.FromContext(ctx).Info("Empty commit created to record a CommitRequest that found nothing to commit",
		"gitTarget", pendingWrite.GitTargetNamespace+"/"+pendingWrite.GitTargetName,
		"branch", w.Branch, "commit", hash.String())
	return 1, hash, source, nil
}

// mayCommitEmpty reports whether this write is allowed to produce an empty commit, and so whether
// its commit is worth inspecting for one.
func (p PendingWrite) mayCommitEmpty() bool {
	return p.Kind == PendingWriteEmptyCommit || p.AllowEmpty
}

// isEmptyCommit reports whether a commit changed no file: its tree is its first parent's. A zero
// hash made no commit at all. A root commit has no parent to compare with, so it is empty when its
// tree holds no file — the empty commit CommitEmpty makes on a repository with no history yet.
func isEmptyCommit(repo *gogit.Repository, hash plumbing.Hash) bool {
	if hash.IsZero() {
		return false
	}
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return false
	}
	if commit.NumParents() == 0 {
		tree, err := commit.Tree()
		return err == nil && len(tree.Entries) == 0
	}
	parent, err := commit.Parent(0)
	if err != nil {
		return false
	}
	return parent.TreeHash == commit.TreeHash
}
