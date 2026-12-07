// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/rand"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// This file hands what the loop decides about each commit window to a WindowRecorder, which keeps a
// CommitWindow record of it (docs/future/idea-commit-window-records.md). The record is a projection
// of the branch queue's decisions: the loop calls the recorder where it already decides, and never
// waits for it. Nothing the recorder does can change a window or a commit.

// WindowRecorder receives what a branch worker decides about its commit windows: one opens, a write
// joins, a CommitRequest attaches, it closes, and it ends in an outcome. RecordWindow is called on the
// worker's loop goroutine, so it must not block: it holds the update and returns.
type WindowRecorder interface {
	RecordWindow(update WindowUpdate)
}

// WindowUpdateKind is which decision a WindowUpdate reports.
type WindowUpdateKind string

const (
	// WindowOpened is a window opened by a write, which the update carries.
	WindowOpened WindowUpdateKind = "Opened"
	// WindowWrite is a write that joined an open window.
	WindowWrite WindowUpdateKind = "Write"
	// WindowAttached is a CommitRequest that attached to an open window, replacing its timers.
	WindowAttached WindowUpdateKind = "Attached"
	// WindowClosed is a window that stopped collecting, for CloseReason.
	WindowClosed WindowUpdateKind = "Closed"
	// WindowEnded is a window's outcome. It is the last update of a window.
	WindowEnded WindowUpdateKind = "Ended"
)

// WindowUpdate is one decision about one commit window. Name and Namespace identify the window's
// record; the other fields are set as Kind says.
type WindowUpdate struct {
	Kind WindowUpdateKind
	// Name is the window's record name, chosen when it opened. Namespace and GitTarget are its
	// GitTarget's. ID is a UUID drawn when the window opened: two windows can draw one name, never one
	// ID, so a record is the window's only when it carries its ID.
	Name      string
	ID        string
	Namespace string
	GitTarget string
	// GitTargetUID is the UID of the GitTarget the window opened under, set on WindowOpened; empty
	// when the worker could not read the GitTarget. When it is set, a GitTarget recreated under the
	// same name has another UID, and never owns this window's record; when it is empty, whichever
	// GitTarget holds the name when the record is created owns it.
	GitTargetUID string
	// At is when the worker decided, on its clock.
	At time.Time

	// Branch, Author and Attribution are set on WindowOpened. ChangeKey is set on WindowOpened, and on the
	// WindowWrite whose write gave a window without a key its key.
	Branch      string
	Author      string
	Attribution AttributionOutcome
	ChangeKey   string
	// Shared is set on WindowOpened for a window several people may write in (window_sharing.go): its
	// record names who made each request.
	Shared bool
	// CoAuthor is the person whose write just joined a shared window for the first time (WindowWrite):
	// the window's next co-author.
	CoAuthor string

	// Timers are the timers in force, set on WindowOpened, WindowWrite and WindowAttached.
	Timers *WindowTimersRecord

	// Write is the write that opened the window (WindowOpened) or joined it (WindowWrite).
	Write *WindowWriteRecord

	// Request is the CommitRequest that attached (WindowAttached).
	Request *WindowRequestRecord

	// CloseReason is why the window closed (WindowClosed).
	CloseReason configv1alpha3.CommitWindowCloseReason

	// Outcome and Message are how the window ended (WindowEnded). Commit is the pushed commit, and
	// Retained the resourceVersion the commit holds for each object it changed, for a Committed one.
	Outcome  configv1alpha3.CommitWindowOutcome
	Message  string
	Commit   string
	Retained map[WindowObjectKey]string
}

// WindowTimersRecord is the timers that close a window, each with its source, and when they close it.
type WindowTimersRecord struct {
	// Idle is the idle timeout; NoIdle says there is none, because the attached CommitRequest set no
	// idleTimeout.
	Idle       time.Duration
	NoIdle     bool
	IdleSource configv1alpha3.CommitWindowTimerSource
	// Max is the maximum duration.
	Max       time.Duration
	MaxSource configv1alpha3.CommitWindowTimerSource
	// ClosesAt is when the timers close the window.
	ClosesAt time.Time
}

// WindowObjectKey identifies a Kubernetes object in a window's record. The version is left out: one
// object watched at two versions is still one object.
type WindowObjectKey struct {
	Group     string
	Resource  string
	Namespace string
	Name      string
}

// WindowWriteRecord is one write a window took.
type WindowWriteRecord struct {
	Key     WindowObjectKey
	Version string
	UID     string
	// Operation is "CREATE", "UPDATE" or "DELETE", as the event carries it.
	Operation string
	// Path is the Git path the window grouped the write under.
	Path string
	// Requests are the commit account's records of the write.
	Requests []ObservedRequest
}

// WindowRequestRecord names a CommitRequest.
type WindowRequestRecord struct {
	Namespace string
	Name      string
	UID       string
}

// windowRef is what a decided write carries of the window it closed, so its outcome reaches the
// window's record.
type windowRef struct {
	name      string
	id        string
	namespace string
	gitTarget string
}

// ref is what a decided write carries of window.
func (w *openWindow) ref() *windowRef {
	return &windowRef{name: w.name, id: w.id, namespace: w.GitTargetNamespace, gitTarget: w.GitTarget}
}

// windowNameRandomLength is how many random characters end a window's record name.
const windowNameRandomLength = 5

// maxKubernetesNameLength is the longest name a Kubernetes object may have.
const maxKubernetesNameLength = 253

// newWindowName names a window of gitTarget that opened at openedAt, so the worker can refer to the
// record without waiting for the API server: the target's name, the opening time in base-36
// milliseconds, and 5 random characters. Two windows share a name only when they opened on one
// GitTarget in the same millisecond and drew the same characters, so a name is the window's for as
// long as its record is kept. The window's ID still guards the record should that ever happen
// (WindowUpdate.ID), but a CommitRequest names its window by name, so the name has to be unique on
// its own.
func newWindowName(gitTarget string, openedAt time.Time) string {
	suffix := strconv.FormatInt(openedAt.UnixMilli(), 36) + rand.String(windowNameRandomLength)
	prefix := gitTarget
	if maxPrefix := maxKubernetesNameLength - 1 - len(suffix); len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-.")
	}
	return prefix + "-" + suffix
}

// closeReasons is the record's spelling of each close reason: the metric label in PascalCase. The
// unspecified reason has none.
//
//nolint:gochecknoglobals // a fixed table
var closeReasons = map[windowFinalizeReason]configv1alpha3.CommitWindowCloseReason{
	windowFinalizeReasonIdleTimeout:         configv1alpha3.CommitWindowCloseIdleTimeout,
	windowFinalizeReasonMaxDuration:         configv1alpha3.CommitWindowCloseMaxDuration,
	windowFinalizeReasonAttachNext:          configv1alpha3.CommitWindowCloseAttachNext,
	windowFinalizeReasonPathConflict:        configv1alpha3.CommitWindowClosePathConflict,
	windowFinalizeReasonReaches:             configv1alpha3.CommitWindowCloseReaches,
	windowFinalizeReasonReachUnknown:        configv1alpha3.CommitWindowCloseReachUnknown,
	windowFinalizeReasonTargetChanged:       configv1alpha3.CommitWindowCloseTargetChanged,
	windowFinalizeReasonSingleWindow:        configv1alpha3.CommitWindowCloseSingleWindow,
	windowFinalizeReasonPlanFallback:        configv1alpha3.CommitWindowClosePlanFallback,
	windowFinalizeReasonMessageChanged:      configv1alpha3.CommitWindowCloseMessageChanged,
	windowFinalizeReasonChangeKeyChanged:    configv1alpha3.CommitWindowCloseChangeKeyChanged,
	windowFinalizeReasonJoinedAnotherWindow: configv1alpha3.CommitWindowCloseJoinedAnotherWindow,
	windowFinalizeReasonSerial:              configv1alpha3.CommitWindowCloseSerial,
	windowFinalizeReasonAuthorLimit:         configv1alpha3.CommitWindowCloseAuthorLimit,
	windowFinalizeReasonBufferLimit:         configv1alpha3.CommitWindowCloseBufferLimit,
	windowFinalizeReasonResyncBeforeApply:   configv1alpha3.CommitWindowCloseResyncBeforeApply,
	windowFinalizeReasonForeignCommit:       configv1alpha3.CommitWindowCloseForeignCommit,
	windowFinalizeReasonApplyDue:            configv1alpha3.CommitWindowCloseApplyDue,
	windowFinalizeReasonShutdown:            configv1alpha3.CommitWindowCloseShutdown,
	windowFinalizeReasonUnspecified:         "",
}

// closeReason is the record's spelling of a close reason, or empty for a reason the record does not
// name.
func (r windowFinalizeReason) closeReason() configv1alpha3.CommitWindowCloseReason {
	return closeReasons[r]
}

// windowObjectKey is the record's key for the object id names.
func windowObjectKey(id itypes.ResourceIdentifier) WindowObjectKey {
	return WindowObjectKey{Group: id.Group, Resource: id.Resource, Namespace: id.Namespace, Name: id.Name}
}

// windowWrite is the record of the write e a window took.
func windowWrite(e Event, path string) *WindowWriteRecord {
	uid := ""
	if e.Object != nil {
		uid = string(e.Object.GetUID())
	}
	for i := 0; uid == "" && i < len(e.Requests); i++ {
		uid = e.Requests[i].UID
	}
	return &WindowWriteRecord{
		Key:       windowObjectKey(e.Identifier),
		Version:   e.Identifier.Version,
		UID:       uid,
		Operation: e.Operation,
		Path:      path,
		Requests:  append([]ObservedRequest(nil), e.Requests...),
	}
}

// recordWindow hands update to the worker's recorder, if it has one.
func (w *BranchWorker) recordWindow(update WindowUpdate) {
	if w.windowRecorder == nil || update.Name == "" {
		return
	}
	update.At = w.now()
	w.windowRecorder.RecordWindow(update)
}

// windowUpdate is an update of kind about window.
func windowUpdate(kind WindowUpdateKind, window *openWindow) WindowUpdate {
	return WindowUpdate{Kind: kind, Name: window.name, ID: window.id, Namespace: window.GitTargetNamespace,
		GitTarget: window.GitTarget}
}

// windowTimersRecord is the record of window's timers as they stand.
func windowTimersRecord(window *openWindow) *WindowTimersRecord {
	closesAt, _ := window.closeAt()
	record := window.timerSources
	record.ClosesAt = closesAt
	return &record
}

// recordWindowWrite reports the write e, which opened window or joined it; coAuthor says it made its
// author a co-author of the shared window, and named that it gave the window its change key.
func (l *branchWorkerEventLoop) recordWindowWrite(window *openWindow, e Event, opened, coAuthor, named bool) {
	kind := WindowWrite
	if opened {
		kind = WindowOpened
	}
	update := windowUpdate(kind, window)
	update.Timers = windowTimersRecord(window)
	update.Write = windowWrite(e, windowPathKey(e, window.writer))
	if opened {
		update.Branch, update.Author, update.Attribution = l.w.Branch, window.Author, window.Attribution
		update.ChangeKey = window.ChangeKey
		update.GitTargetUID = window.gitTargetUID
		update.Shared = window.shared
	}
	if coAuthor {
		update.CoAuthor = e.UserInfo.Username
	}
	if named {
		update.ChangeKey = window.ChangeKey
	}
	l.w.recordWindow(update)
}

// recordWindowAttached reports the request pcr attached to window, with the timers it brought.
func (l *branchWorkerEventLoop) recordWindowAttached(window *openWindow, pcr *pendingCommitRequest) {
	update := windowUpdate(WindowAttached, window)
	update.Timers = windowTimersRecord(window)
	update.Request = &WindowRequestRecord{Namespace: pcr.id.Namespace, Name: pcr.id.Name, UID: pcr.id.UID}
	l.w.recordWindow(update)
}

// recordWindowClosed reports that window stopped collecting, for reason.
func (l *branchWorkerEventLoop) recordWindowClosed(window *openWindow, reason windowFinalizeReason) {
	update := windowUpdate(WindowClosed, window)
	update.CloseReason = reason.closeReason()
	l.w.recordWindow(update)
}

// recordWindowEnded reports the outcome of the window ref names.
func (w *BranchWorker) recordWindowEnded(
	ref *windowRef, outcome configv1alpha3.CommitWindowOutcome, message string,
) {
	if ref == nil {
		return
	}
	w.recordWindow(WindowUpdate{Kind: WindowEnded, Name: ref.name, ID: ref.id, Namespace: ref.namespace,
		GitTarget: ref.gitTarget, Outcome: outcome, Message: message})
}

// recordPushedWindows reports the outcome of every window whose write the push just published: its
// commit, or no change when a replay rebuilt it to nothing.
func (l *branchWorkerEventLoop) recordPushedWindows() {
	for i := range l.pendingWrites {
		pendingWrite := &l.pendingWrites[i]
		ref := pendingWrite.window
		if ref == nil || pendingWrite.replayRefusal != nil {
			continue
		}
		pendingWrite.window = nil
		if pendingWrite.CommitSHA.IsZero() {
			l.recordWindowEnded(ref, configv1alpha3.CommitWindowOutcomeNoChange, "")
			continue
		}
		l.filedClosed.noteEnded(ref, windowEndResult(configv1alpha3.CommitWindowOutcomeCommitted, "",
			pendingWrite.CommitSHA.String()))
		l.w.recordWindow(WindowUpdate{Kind: WindowEnded, Name: ref.name, ID: ref.id, Namespace: ref.namespace,
			GitTarget: ref.gitTarget, Outcome: configv1alpha3.CommitWindowOutcomeCommitted,
			Commit: pendingWrite.CommitSHA.String(), Retained: retainedVersions(pendingWrite)})
	}
}

// retainedVersions is the resourceVersion the write's commit holds for each object it changed.
func retainedVersions(pendingWrite *PendingWrite) map[WindowObjectKey]string {
	retained := make(map[WindowObjectKey]string, len(pendingWrite.Events))
	for i := range pendingWrite.Events {
		if len(pendingWrite.changedBy) == len(pendingWrite.Events) && !pendingWrite.changedBy[i] {
			continue
		}
		retained[windowObjectKey(pendingWrite.Events[i].Identifier)] = pendingWrite.Events[i].ResourceVersion
	}
	return retained
}

// interruptUnpushedWindows reports, at shutdown, every window whose write the last push could not
// publish: its outcome is unknown to the next process, which finds the record open.
func (l *branchWorkerEventLoop) interruptUnpushedWindows() {
	for i := range l.pendingWrites {
		if ref := l.pendingWrites[i].window; ref != nil {
			l.pendingWrites[i].window = nil
			l.recordWindowEnded(ref, configv1alpha3.CommitWindowOutcomeInterrupted,
				"GitOps Reverser stopped before the commit was pushed")
		}
	}
}
