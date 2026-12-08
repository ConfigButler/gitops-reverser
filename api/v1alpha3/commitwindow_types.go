// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	meta "github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A CommitWindow is a record, written only by the operator from what a branch worker decided about one
// commit window: docs/future/idea-commit-window-records.md. Its spec is the GitTarget it belongs to,
// and never changes; everything else is status. Nothing in the operator watches it. Its conditions are
// the kstatus trio, monotonic like a Job's: collecting, then waiting for the push, then one terminal
// state; status.outcome stays the historical result.

// CommitWindowIDAnnotation carries the ID of the window a CommitWindow records, written when it is
// created. Two windows can draw one name, never one ID: GitOps Reverser writes a record only when it
// carries the ID of the window it is writing.
const CommitWindowIDAnnotation = "configbutler.ai/commit-window-id"

// CommitWindowChangeKeyLabel carries the change key of a window that collects a keyed change, written
// when the record is created, so a client watches the windows of its key with a label selector. A
// change key is a DNS label, so it is always a valid label value.
const CommitWindowChangeKeyLabel = "configbutler.ai/change-key"

// The condition reasons of a CommitWindow while it has no outcome. Once it has one, the reason is the
// outcome.
const (
	// CommitWindowReasonCollecting is a window still collecting writes.
	CommitWindowReasonCollecting = "CollectingWindow"
	// CommitWindowReasonWaitingForPush is a closed window whose commit is not pushed yet.
	CommitWindowReasonWaitingForPush = "WaitingForPush"
)

// CommitWindowSpec defines the desired state of CommitWindow.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type CommitWindowSpec struct {
	// GitTargetRef names the GitTarget whose writes the window collects, in
	// the CommitWindow's namespace.
	// Immutable: delete and recreate the CommitWindow to change it.
	// +required
	GitTargetRef meta.LocalObjectReference `json:"gitTargetRef"`
}

// CommitWindowAttribution is how the author of a window's writes was
// established.
// +kubebuilder:validation:Enum=Resolved;Unresolved;NotAttempted
type CommitWindowAttribution string

const (
	// CommitWindowAttributionResolved means an audit event named the author.
	CommitWindowAttributionResolved CommitWindowAttribution = "Resolved"
	// CommitWindowAttributionUnresolved means no audit event named an author.
	CommitWindowAttributionUnresolved CommitWindowAttribution = "Unresolved"
	// CommitWindowAttributionNotAttempted means author attribution is off.
	CommitWindowAttributionNotAttempted CommitWindowAttribution = "NotAttempted"
)

// CommitWindowAuthor is who made the writes a window collects.
type CommitWindowAuthor struct {
	// Username is the Kubernetes username of the writes' author. Empty when
	// no audit event named one.
	// +optional
	Username string `json:"username,omitempty"`

	// Attribution is how the author was established:
	//
	// - "Resolved": an audit event named the author.
	// - "Unresolved": no audit event named one.
	// - "NotAttempted": author attribution is off.
	// +required
	Attribution CommitWindowAttribution `json:"attribution"`
}

// CommitWindowTimerSource is where the timer in force came from.
// +kubebuilder:validation:Enum=GitTarget;CommitRequest;Default
type CommitWindowTimerSource string

const (
	// CommitWindowTimerSourceGitTarget is the GitTarget's spec.commit.window.
	CommitWindowTimerSourceGitTarget CommitWindowTimerSource = "GitTarget"
	// CommitWindowTimerSourceCommitRequest is the attached CommitRequest's spec.window, or the
	// hold for a CommitRequest GitOps Reverser filed to attach.
	CommitWindowTimerSourceCommitRequest CommitWindowTimerSource = "CommitRequest"
	// CommitWindowTimerSourceDefault is the built-in default.
	CommitWindowTimerSourceDefault CommitWindowTimerSource = "Default"
)

// CommitWindowTimer is one timer in force, and where it came from.
type CommitWindowTimer struct {
	// Value is the timer's duration. Omitted only for an idle timeout that
	// is not in force; see idleTimeout.
	// +optional
	// +kubebuilder:validation:Type=string
	Value *metav1.Duration `json:"value,omitempty"`

	// Source is where the value came from: the GitTarget's spec.commit.window,
	// the attached CommitRequest's spec.window, or the built-in default.
	// "CommitRequest" also marks the 5s hold of a window a write's message
	// opened, until the CommitRequest GitOps Reverser files for it attaches.
	// +required
	Source CommitWindowTimerSource `json:"source"`
}

// CommitWindowTimersStatus is the timers that close the window.
type CommitWindowTimersStatus struct {
	// IdleTimeout closes the window this long after its last write. After a
	// CommitRequest attaches, the first interval runs from the attach, and
	// each later write starts it again. With source "CommitRequest" and no
	// value, the request set no idleTimeout: the window has no idle close.
	// +optional
	IdleTimeout *CommitWindowTimer `json:"idleTimeout,omitempty"`

	// MaxDuration closes the window this long after it opened, or after a
	// CommitRequest attached. When the idle timeout exceeds it, it fires
	// first.
	// +optional
	MaxDuration *CommitWindowTimer `json:"maxDuration,omitempty"`

	// ClosesAt is when the timers close the window, as of the last update:
	// the earlier of the idle deadline and the maximum duration's. A write
	// moves the idle deadline; the maximum duration's never moves.
	// +optional
	ClosesAt *metav1.Time `json:"closesAt,omitempty"`
}

// CommitWindowObjectRef names the object a write changed.
type CommitWindowObjectRef struct {
	// Group is the object's API group. Empty for the core group.
	// +optional
	Group string `json:"group,omitempty"`

	// Resource is the object's resource, in its plural form.
	// +required
	Resource string `json:"resource"`

	// Namespace is the object's namespace. Empty for a cluster-scoped object.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name is the object's name.
	// +required
	Name string `json:"name"`

	// AuditID is the audit ID of the request that made the write. Empty when
	// no audit event was linked to it.
	// +optional
	AuditID string `json:"auditID,omitempty"`
}

// CommitWindowOperation is what a write did to an object.
// +kubebuilder:validation:Enum=Create;Update;Delete
type CommitWindowOperation string

const (
	// CommitWindowOperationCreate created the object.
	CommitWindowOperationCreate CommitWindowOperation = "Create"
	// CommitWindowOperationUpdate changed it.
	CommitWindowOperationUpdate CommitWindowOperation = "Update"
	// CommitWindowOperationDelete deleted it.
	CommitWindowOperationDelete CommitWindowOperation = "Delete"
)

// CommitWindowRequestStrength is how strongly an audit event was linked to a
// write.
// +kubebuilder:validation:Enum=Strong;Weak;None
type CommitWindowRequestStrength string

const (
	// CommitWindowRequestStrengthStrong is a link by the object's UID.
	CommitWindowRequestStrengthStrong CommitWindowRequestStrength = "Strong"
	// CommitWindowRequestStrengthWeak is a link by weaker evidence.
	CommitWindowRequestStrengthWeak CommitWindowRequestStrength = "Weak"
	// CommitWindowRequestStrengthNone is no link.
	CommitWindowRequestStrengthNone CommitWindowRequestStrength = "None"
)

// CommitWindowObjectRequest is one request observed changing an object.
type CommitWindowObjectRequest struct {
	// AuditID is the request's audit ID. Empty when no audit event was
	// linked.
	// +optional
	AuditID string `json:"auditID,omitempty"`

	// Match is how the audit event was linked, as the commit's trailers name
	// it, such as "uid_version", "name_only" or "absent".
	// +optional
	Match string `json:"match,omitempty"`

	// Strength is how strong the link is:
	//
	// - "Strong": the event named the object's UID at this version, or
	//   deleted it.
	// - "Weak": weaker evidence, such as the name alone.
	// - "None": no event was linked.
	// +optional
	Strength CommitWindowRequestStrength `json:"strength,omitempty"`

	// ResourceVersion is the version of the object the request produced.
	// +optional
	ResourceVersion string `json:"resourceVersion,omitempty"`

	// Username is who made the request, when the window's GitTarget shares
	// windows (spec.commit.window.otherAuthors "Join"). Omitted on a window of one
	// author, where status.author made every request.
	// +optional
	Username string `json:"username,omitempty"`
}

// CommitWindowObject is one Kubernetes object the window's writes changed.
// Several objects can share one file in Git, so an object is never
// identified by its path.
type CommitWindowObject struct {
	// Group is the object's API group. Empty for the core group.
	// +optional
	Group string `json:"group,omitempty"`

	// Version is the API version the object was watched at.
	// +optional
	Version string `json:"version,omitempty"`

	// Resource is the object's resource, in its plural form.
	// +required
	Resource string `json:"resource"`

	// Namespace is the object's namespace. Empty for a cluster-scoped object.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name is the object's name.
	// +required
	Name string `json:"name"`

	// UID is the object's UID, when known.
	// +optional
	UID string `json:"uid,omitempty"`

	// Operation is what the latest write did to the object: "Create",
	// "Update" or "Delete".
	// +optional
	Operation CommitWindowOperation `json:"operation,omitempty"`

	// Path is the file the object is written to when the GitTarget's folder
	// holds no document for it yet. An object already in Git is written
	// where its document lives.
	// +optional
	Path string `json:"path,omitempty"`

	// RetainedVersion is the resourceVersion of the object the commit holds.
	// Set once the commit is pushed; empty when the commit leaves the object
	// unchanged.
	// +optional
	RetainedVersion string `json:"retainedVersion,omitempty"`

	// Requests are the requests observed changing the object, oldest first.
	// +optional
	// +listType=atomic
	Requests []CommitWindowObjectRequest `json:"requests,omitempty"`
}

// CommitWindowTruncation says which lists were cut to keep the object within
// its size limit. The counts stay exact.
type CommitWindowTruncation struct {
	// Objects is true when status.objects holds fewer objects than
	// status.objectCount.
	// +optional
	Objects bool `json:"objects,omitempty"`

	// Requests is true when requests were left out of status.objects.
	// +optional
	Requests bool `json:"requests,omitempty"`
}

// CommitWindowRequestRef names the CommitRequest that attached to a window.
type CommitWindowRequestRef struct {
	// Namespace is the CommitRequest's namespace.
	// +required
	Namespace string `json:"namespace"`

	// Name is the CommitRequest's name.
	// +required
	Name string `json:"name"`

	// UID is the CommitRequest's UID.
	// +optional
	UID string `json:"uid,omitempty"`
}

// CommitWindowCloseReason is why a window closed.
// +kubebuilder:validation:Enum=IdleTimeout;MaxDuration;AttachNext;PathConflict;Reaches;ReachUnknown;TargetChanged;SingleWindow;PlanFallback;MessageChanged;ChangeKeyChanged;AuthorLimit;JoinedAnotherWindow;Serial;BufferLimit;ResyncBeforeApply;ForeignCommit;ApplyDue;Shutdown
type CommitWindowCloseReason string

const (
	// CommitWindowCloseIdleTimeout means no write arrived for the idle timeout.
	CommitWindowCloseIdleTimeout CommitWindowCloseReason = "IdleTimeout"
	// CommitWindowCloseMaxDuration means the window reached its maximum duration.
	CommitWindowCloseMaxDuration CommitWindowCloseReason = "MaxDuration"
	// CommitWindowCloseAttachNext means a CommitRequest asked for the next window.
	CommitWindowCloseAttachNext CommitWindowCloseReason = "AttachNext"
	// CommitWindowClosePathConflict means another window's write changed a
	// file or an object it changes.
	CommitWindowClosePathConflict CommitWindowCloseReason = "PathConflict"
	// CommitWindowCloseReaches means its change reaches what another window's
	// write changes, or that write's change reaches its own: an overlay and
	// the base it reads.
	CommitWindowCloseReaches CommitWindowCloseReason = "Reaches"
	// CommitWindowCloseReachUnknown means what its change, or another
	// window's write, reaches could not be told.
	CommitWindowCloseReachUnknown CommitWindowCloseReason = "ReachUnknown"
	// CommitWindowCloseTargetChanged means its GitTarget's spec changed while
	// it was open.
	CommitWindowCloseTargetChanged CommitWindowCloseReason = "TargetChanged"
	// CommitWindowCloseSingleWindow means another author wrote while the branch
	// holds one window at a time.
	CommitWindowCloseSingleWindow CommitWindowCloseReason = "SingleWindow"
	// CommitWindowClosePlanFallback means the branch fell back to one window at
	// a time.
	CommitWindowClosePlanFallback CommitWindowCloseReason = "PlanFallback"
	// CommitWindowCloseMessageChanged means a write carried another commit
	// message than the one the window saves.
	CommitWindowCloseMessageChanged CommitWindowCloseReason = "MessageChanged"
	// CommitWindowCloseChangeKeyChanged means a write named another change key
	// than the window's, which starts the next window.
	CommitWindowCloseChangeKeyChanged CommitWindowCloseReason = "ChangeKeyChanged"
	// CommitWindowCloseAuthorLimit means a ninth person wrote in a shared
	// window, which names at most eight.
	CommitWindowCloseAuthorLimit CommitWindowCloseReason = "AuthorLimit"
	// CommitWindowCloseJoinedAnotherWindow means a person in the window wrote
	// into another person's window, by its change key or an object it holds,
	// and a person is in one window at a time.
	CommitWindowCloseJoinedAnotherWindow CommitWindowCloseReason = "JoinedAnotherWindow"
	// CommitWindowCloseSerial means a write needed another window while its
	// GitTarget collects one window at a time.
	CommitWindowCloseSerial CommitWindowCloseReason = "Serial"
	// CommitWindowCloseBufferLimit means the branch held as much as it may.
	CommitWindowCloseBufferLimit CommitWindowCloseReason = "BufferLimit"
	// CommitWindowCloseResyncBeforeApply means a resync of the GitTarget.
	CommitWindowCloseResyncBeforeApply CommitWindowCloseReason = "ResyncBeforeApply"
	// CommitWindowCloseForeignCommit means a commit made outside GitOps Reverser.
	CommitWindowCloseForeignCommit CommitWindowCloseReason = "ForeignCommit"
	// CommitWindowCloseApplyDue means an apply waited for the branch's writes.
	CommitWindowCloseApplyDue CommitWindowCloseReason = "ApplyDue"
	// CommitWindowCloseShutdown means GitOps Reverser stopped.
	CommitWindowCloseShutdown CommitWindowCloseReason = "Shutdown"
)

// CommitWindowOutcome is how a window ended.
// +kubebuilder:validation:Enum=Committed;NoChange;Dropped;Refused;Interrupted
type CommitWindowOutcome string

const (
	// CommitWindowOutcomeCommitted means its commit reached the remote.
	CommitWindowOutcomeCommitted CommitWindowOutcome = "Committed"
	// CommitWindowOutcomeNoChange means its writes already matched Git.
	CommitWindowOutcomeNoChange CommitWindowOutcome = "NoChange"
	// CommitWindowOutcomeDropped means no commit was made.
	CommitWindowOutcomeDropped CommitWindowOutcome = "Dropped"
	// CommitWindowOutcomeRefused means its commit was built and then refused.
	CommitWindowOutcomeRefused CommitWindowOutcome = "Refused"
	// CommitWindowOutcomeInterrupted means the outcome was never recorded.
	CommitWindowOutcomeInterrupted CommitWindowOutcome = "Interrupted"
)

// CommitWindowStatus defines the observed state of CommitWindow.
type CommitWindowStatus struct {
	// ObservedGeneration is the generation the status was written for. The
	// spec never changes, so it stays 1.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the latest observations of this CommitWindow's state.
	// Reconciling and Stalled follow kstatus. They move one way, as a Job's
	// do:
	//
	// - While the window collects writes: Ready=Unknown, Reconciling=True,
	//   reason "CollectingWindow".
	// - Closed, its commit not pushed yet: Ready=Unknown, Reconciling=True,
	//   reason "WaitingForPush".
	// - "Committed" or "NoChange": Ready=True, Reconciling=False.
	// - "Dropped", "Refused" or "Interrupted": Ready=False, Stalled=True.
	//   "Interrupted" means the record cannot show the window succeeded,
	//   not that Git refused the commit.
	//
	// Once the window ends, the reason is status.outcome.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Branch is the branch the window commits to.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Author is who made the window's writes, established from the audit
	// event of the write that opened it. In a shared window it is the first
	// writer, and status.coAuthors are the others.
	// +optional
	Author *CommitWindowAuthor `json:"author,omitempty"`

	// CoAuthors are the other people who wrote in the window, in the order of
	// their first write, when its GitTarget shares windows
	// (spec.commit.window.otherAuthors "Join"). The commit names each in a
	// Co-authored-by trailer, at most seven. Omitted when status.author made
	// every write.
	// +optional
	// +kubebuilder:validation:MaxItems=7
	// +listType=atomic
	CoAuthors []CommitWindowAuthor `json:"coAuthors,omitempty"`

	// ChangeKey is the change the window collects: the first key a write in
	// it carried, in its Audit-ID header or its configbutler.ai/change-key
	// annotation. A window opened without one takes it at its first keyed
	// write, and a write of another key closes it first. One change may have
	// several windows, when one closed before its author was done; the
	// configbutler.ai/change-key label selects them. Omitted while no write
	// named a key.
	// +optional
	ChangeKey string `json:"changeKey,omitempty"`

	// OpenedAt is when the write that opened the window arrived.
	// +optional
	OpenedAt *metav1.Time `json:"openedAt,omitempty"`

	// OpenedBy is the write that opened the window.
	// +optional
	OpenedBy *CommitWindowObjectRef `json:"openedBy,omitempty"`

	// Timers are the timers in force, each with its source. A CommitRequest
	// that attaches replaces them all.
	// +optional
	Timers *CommitWindowTimersStatus `json:"timers,omitempty"`

	// WriteCount is how many writes the window took, before writes to the
	// same object were combined.
	// +optional
	WriteCount int32 `json:"writeCount,omitempty"`

	// ObjectCount is how many distinct objects the window's writes changed.
	// Exact, even when status.objects is cut.
	// +optional
	ObjectCount int32 `json:"objectCount,omitempty"`

	// RequestCount is how many distinct requests the window's writes were
	// linked to. Two requests that send one Audit-ID count as two.
	// Exact, even when requests are left out of status.objects.
	// +optional
	RequestCount int32 `json:"requestCount,omitempty"`

	// Objects are the objects the window's writes changed, in the order they
	// were first written. Cut to keep the CommitWindow within its size
	// limit; status.truncated says so.
	// +optional
	// +listType=atomic
	Objects []CommitWindowObject `json:"objects,omitempty"`

	// Truncated says which lists were cut: requests first, then objects.
	// +optional
	Truncated *CommitWindowTruncation `json:"truncated,omitempty"`

	// CommitRequest names the CommitRequest that attached to the window and
	// gives its commit a message, from the moment it attached. Omitted when
	// none did. The request's status.commitWindow names this window once the
	// request ends, not when it attaches.
	// +optional
	CommitRequest *CommitWindowRequestRef `json:"commitRequest,omitempty"`

	// ClosedAt is when the window stopped collecting writes.
	// +optional
	ClosedAt *metav1.Time `json:"closedAt,omitempty"`

	// CloseReason is why the window closed:
	//
	// - "IdleTimeout", "MaxDuration": its timers ran out.
	// - "AttachNext": a CommitRequest asked for the next window.
	// - "PathConflict", "Reaches", "ReachUnknown", "SingleWindow",
	//   "PlanFallback": a write outside the window closed it early.
	// - "TargetChanged": its GitTarget's spec changed while it was open.
	// - "ResyncBeforeApply": a resync of its GitTarget, or of another one
	//   whose folder its change reaches, or that reaches it.
	// - "BufferLimit", "ForeignCommit", "ApplyDue", "Shutdown": the branch
	//   closed every window it held.
	// +optional
	CloseReason CommitWindowCloseReason `json:"closeReason,omitempty"`

	// Outcome is how the window ended. Empty while it collects, and while
	// its commit waits to be pushed.
	//
	// - "Committed": its commit reached the remote; status.commit names it.
	// - "NoChange": its writes already matched Git, so nothing was committed.
	// - "Dropped": no commit was made; status.message says why.
	// - "Refused": its commit was built and then refused, for example on a
	//   branch that moved; status.message says why.
	// - "Interrupted": the outcome was never recorded, because GitOps
	//   Reverser stopped or gave up updating this record. The commit may have
	//   reached the remote anyway.
	// +optional
	Outcome CommitWindowOutcome `json:"outcome,omitempty"`

	// Message says why the window ended "Dropped", "Refused" or
	// "Interrupted". At most 1024 bytes; a longer reason is cut.
	// +optional
	Message string `json:"message,omitempty"`

	// Commit is the hash of the window's commit. Set once it is pushed.
	// +optional
	Commit string `json:"commit,omitempty"`

	// PushedAt is when the commit reached the remote.
	// +optional
	PushedAt *metav1.Time `json:"pushedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Author",type=string,JSONPath=`.status.author.username`
// +kubebuilder:printcolumn:name="Outcome",type=string,JSONPath=`.status.outcome`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.closeReason`
// +kubebuilder:printcolumn:name="Writes",type=integer,JSONPath=`.status.writeCount`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.commit`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.status.branch`,priority=1
// +kubebuilder:printcolumn:name="Request",type=string,JSONPath=`.status.commitRequest.name`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// CommitWindow records one commit window of a GitTarget: the writes it
// collected, why it closed, and the commit it published, if any. GitOps
// Reverser creates one for every window it opens, keeps it current while
// the window collects, and deletes it 48 hours after its outcome by
// default. Only GitOps Reverser writes it. A CommitRequest that attaches
// to a window names it in status.commitWindow.
//
// A record is best effort and never holds a commit back. A window whose
// record could not be created before GitOps Reverser gave it up has none,
// so a missing record does not prove that no window opened; the commit's
// trailers are the permanent account.
type CommitWindow struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of CommitWindow.
	// +required
	Spec CommitWindowSpec `json:"spec"`

	// status defines the observed state of CommitWindow.
	// +optional
	Status CommitWindowStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// CommitWindowList contains a list of CommitWindow.
type CommitWindowList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []CommitWindow `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CommitWindow{}, &CommitWindowList{})
}
