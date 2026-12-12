// SPDX-License-Identifier: Apache-2.0

package git

import (
	"maps"
	"slices"
	"time"
)

// The hold (docs/architecture.md, "GitOps Reverser decides when Git is applied"). An apply round is
// sent after a flush: the pending writes are pushed, and every applier with an apply due is asked for
// that tip, R, in one round. From then until each of them reports that its apply ended, the branch
// worker pushes nothing. Commit windows still close and commit into the checkout, and a commit
// somebody else pushes is still fetched and observed; both wait for the hold to end, and so does the
// next round.
//
// What it buys: nothing GitOps Reverser writes reaches the branch while an apply runs, so the applier
// applies R and no newer commit of ours, and an edit made during the apply is, by construction, not in
// what it applies. Whether an applier's write reverted an edit is then a question of order alone
// (applier_writes.go).
//
// A stuck apply must not hold the branch's pushes forever. The hold also ends once applyHoldLimit has
// passed, the time after which an operation is Unresolved. The attempt stays out, and its applier is
// asked for nothing more until it ends; the pushes resume. An attempt whose applier the branch no
// longer lists is abandoned, not ended: its apply may still run, so it holds until the limit too.

// applyHoldLimit bounds a hold: the time after which an operation is Unresolved
// (applier.DefaultUnresolvedAfter).
const applyHoldLimit = 5 * time.Minute

// applyHold is a round of applies the worker asked for, during which it pushes nothing.
type applyHold struct {
	// out are the attempts of the round that have not reported their end.
	out map[uint64]bool
	// commit is the tip the round asked for.
	commit string
	// startedAt is when the round was sent, and until when the hold ends at the latest.
	startedAt time.Time
	until     time.Time
}

// startHold holds the pushes for attempts, sent or followed for commit at now. A hold already running
// takes them in and keeps its limit; a round that sent nothing holds nothing. An attempt that follows
// an apply recorded on the applier claim, after a restart or started elsewhere, is held from when this
// process found it: when it was started is not known here.
func (l *branchWorkerEventLoop) startHold(attempts []uint64, commit string, now time.Time) {
	if len(attempts) == 0 {
		return
	}
	if l.hold == nil || !l.holdsPushes(now) {
		l.hold = &applyHold{out: map[uint64]bool{}, commit: commit, startedAt: now, until: now.Add(applyHoldLimit)}
	}
	for _, id := range attempts {
		l.hold.out[id] = true
	}
	l.w.Log.Info("Holding pushes while the applies asked for run", "branch", l.w.Branch, "commit", commit,
		"appliers", len(l.hold.out), "until", l.hold.until)
}

// holdsPushes reports whether a hold keeps the pushes back at now.
func (l *branchWorkerEventLoop) holdsPushes(now time.Time) bool {
	return l.hold != nil && len(l.hold.out) > 0 && now.Before(l.hold.until)
}

// holdEndsAt is when the hold ends at the latest, zero when none holds.
func (l *branchWorkerEventLoop) holdEndsAt() time.Time {
	if l.hold == nil {
		return time.Time{}
	}
	return l.hold.until
}

// attemptEnded takes an attempt that reported its end out of the hold.
func (l *branchWorkerEventLoop) attemptEnded(id uint64) {
	if l.hold != nil {
		delete(l.hold.out, id)
	}
}

// releaseHold ends the hold once every attempt of its round reported its end, or its limit passed,
// and publishes what it kept back. It reports whether a hold still keeps the pushes back.
func (l *branchWorkerEventLoop) releaseHold(now time.Time) bool {
	hold := l.hold
	if hold == nil {
		return false
	}
	if l.holdsPushes(now) {
		return true
	}
	if len(hold.out) > 0 {
		l.w.Log.Info("An apply did not end within the hold's limit; pushing what was held", "branch", l.w.Branch,
			"commit", hold.commit, "held", now.Sub(hold.startedAt).Round(time.Second).String(),
			"stillOut", slices.Sorted(maps.Keys(hold.out)))
	} else {
		l.w.Log.Info("Every apply asked for ended; pushing what was held", "branch", l.w.Branch,
			"commit", hold.commit, "held", now.Sub(hold.startedAt).Round(time.Millisecond).String(),
			"pendingWrites", len(l.pendingWrites))
	}
	l.hold = nil
	l.advance()
	return false
}
