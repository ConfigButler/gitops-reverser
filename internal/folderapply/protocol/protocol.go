// SPDX-License-Identifier: Apache-2.0

// Package protocol holds what the operator and folder-apply say to each other: the apply
// request, the describe answer and the report events, and the newline-delimited JSON that carries
// the report. Both sides import it, and nothing else in either does, so the two can move apart
// without a refactor. docs/future/folder-apply-protocol.md describes it.
package protocol

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Version is the protocol version a request and a describe answer carry. A rollout can run an old
// operator beside a new applier, so each side refuses a version it does not speak.
const Version = 1

// MaxRequestBytes is the longest apply request the applier reads. The content of the files it carries is
// base64, so they hold three quarters of it at most. Building a folder of many small values takes about
// fifty times its size in memory, and the applier builds for several requests in the memory its chart
// gives it (TestMemory_AsManyOfTheLargestRequestsAsThereArePlacesFitTheChartsLimit).
const MaxRequestBytes = 8 << 20

// PathPrefix is where the applier process serves each FolderApplier's calls:
// {PathPrefix}{namespace}/{name}.
const PathPrefix = "/appliers/"

// ApplierURL is where the applier process served at base answers for one FolderApplier. The namespace
// and name are one path segment each, whatever they hold.
func ApplierURL(base, namespace, name string) string {
	return strings.TrimRight(base, "/") + PathPrefix + url.PathEscape(namespace) + "/" + url.PathEscape(name)
}

// OwnerAnnotation names, on every object folder-apply writes, the FolderApplier that applies it, as
// <namespace>/<name>. A FolderApplier changes no object that carries another one's, unless its request hands
// that object over (Handover) or its spec.takeOverFrom names the owner. An object without it is anyone's to apply. It says who applies the object, which is
// no part of what the object should be: the operator keeps it out of Git, and Expected leaves it out, since
// the operator judges versions that no longer carry it.
const OwnerAnnotation = "configbutler.ai/folder-applier"

// Mode says what an apply request asks for.
type Mode string

const (
	// ModeApply applies and prunes.
	ModeApply Mode = "apply"
	// ModePlan dry-runs every object and every prune, and writes nothing.
	ModePlan Mode = "plan"
	// ModeRecover applies without force, after both processes died in the middle of an apply: a
	// field another manager owns by then was edited since, and is left as the edit made it.
	ModeRecover Mode = "recover"
)

// Request asks the applier to apply one folder at one commit. Files carries every file of the
// commit's tree under the applier's path, and the files outside it that the build reads, by slash
// path from the repository root.
type Request struct {
	Protocol   int    `json:"protocol"`
	ID         string `json:"id"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Commit     string `json:"commit"`
	Reason     string `json:"reason"`
	Mode       Mode   `json:"mode,omitempty"`
	// PlanOf, on a plan request, is the mode whose writes the plan's dry runs are sent as: with
	// ModeRecover they drop every field another manager owns with another value, as a recovery's
	// writes do, and expect only the fields those writes send. Empty plans an apply.
	PlanOf Mode `json:"planOf,omitempty"`
	// TakeOver hands objects over to this FolderApplier from the ones that apply them now: those the
	// operator knows to have moved, since the owner's folder no longer holds them in Git.
	TakeOver []Handover `json:"takeOver,omitempty"`
	// ExpectKey keys the hashes of the run's expected values: KeyBytes random bytes the operator
	// makes for each request and keeps. The applier uses it for the run and never stores it.
	ExpectKey []byte            `json:"expectKey"`
	Files     map[string][]byte `json:"files,omitempty"`
}

// Handover lets a run take one object from the FolderApplier that applies it.
type Handover struct {
	Object ObjectRef `json:"object"`
	// From is the owner it is taken from, as <namespace>/<name>. An object that names another by then is
	// refused.
	From string `json:"from"`
}

// OwnedObject is an object a run refused, since another FolderApplier applies it.
type OwnedObject struct {
	Object ObjectRef `json:"object"`
	// Owner is that FolderApplier, as <namespace>/<name>.
	Owner string `json:"owner"`
}

// ObjectRef names one object of an apply.
type ObjectRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// String is the form the report and the logs use: apiVersion/Kind/namespace/name, with an empty
// namespace for a cluster-scoped object.
func (r ObjectRef) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", r.APIVersion, r.Kind, r.Namespace, r.Name)
}

// EventType is the kind of one report line.
type EventType string

const (
	// EventPlan comes before each object's write or delete: the action and the version read. In plan mode
	// it also carries the changed paths and the values a write is expected to leave.
	EventPlan EventType = "plan"
	// EventTake follows the write that took the fields of another manager over, before the object's own
	// write. That version is the applier's too, and it changes no value. The object's write is still to
	// come, so its versions stay held.
	EventTake EventType = "take"
	// EventWrite follows each write the API server answered: that version is the applier's.
	EventWrite EventType = "write"
	// EventUnknown names an object whose write got no answer and may have landed.
	EventUnknown EventType = "unknown"
	// EventDelete follows each delete the API server accepted, or found gone.
	EventDelete EventType = "delete"
	// EventEnd is the last line of a run.
	EventEnd EventType = "end"
)

// Action is what a plan event says the apply does to an object.
type Action string

const (
	ActionCreate Action = "create"
	// ActionTake is an object whose fields another manager holds and the folder dropped: they are taken
	// over first, so the apply removes them.
	ActionTake Action = "take"
	// ActionApply is an object applied with no dry run first: the write's answer says whether it
	// changed anything.
	ActionApply     Action = "apply"
	ActionUpdate    Action = "update"
	ActionUnchanged Action = "unchanged"
	ActionPrune     Action = "prune"
	ActionSkip      Action = "skip"
)

// Phase is how a run ended, or that it is still running.
type Phase string

const (
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
	// PhaseInterrupted marks a run the applier found unfinished when it started: the process that
	// ran it died.
	PhaseInterrupted Phase = "Interrupted"
)

// Cause is the code of a run that did not succeed: what a program acts on, beside the reason in words.
type Cause string

const (
	// CauseBuildFailed says the folder does not build, or holds an object that is still encrypted.
	CauseBuildFailed Cause = "BuildFailed"
	// CauseTooLarge says the run's inventory and plan do not fit the FolderApplier's status.
	CauseTooLarge Cause = "TooLarge"
	// CauseOwnedByAnother says objects name another FolderApplier: the end lists them.
	CauseOwnedByAnother Cause = "OwnedByAnother"
	// CauseWriteRefused says the API server refused a write, or a read a write needs, or that an object
	// is being deleted and cannot be written yet.
	CauseWriteRefused Cause = "WriteRefused"
	// CauseNoAnswer says the API server did not answer a read or a write.
	CauseNoAnswer Cause = "NoAnswer"
	// CausePruneFailed says every write succeeded, and a delete did not.
	CausePruneFailed Cause = "PruneFailed"
	// CauseTimedOut says spec.timeout ran out, or a Namespace or CustomResourceDefinition of the folder
	// was not ready in time for the objects that need it.
	CauseTimedOut Cause = "TimedOut"
	// CauseStateNotStored says the plan or the inventory could not be stored before a write.
	CauseStateNotStored Cause = "StateNotStored"
	// CauseInterrupted says the applier stopped in the run.
	CauseInterrupted Cause = "Interrupted"
)

// DeleteResult says what a delete found.
type DeleteResult string

const (
	// DeleteAccepted says the API server took the delete; the object may linger behind a finalizer.
	DeleteAccepted DeleteResult = "accepted"
	// DeleteGone says the object was already gone.
	DeleteGone DeleteResult = "gone"
)

// Event is one line of a report.
type Event struct {
	Event  EventType  `json:"event"`
	Object *ObjectRef `json:"object,omitempty"`
	Action Action     `json:"action,omitempty"`
	// Reason says why an object is skipped or a run failed.
	Reason string `json:"reason,omitempty"`
	UID    string `json:"uid,omitempty"`
	// ReadVersion is the resourceVersion the applier read and sent its write at; empty for a create.
	ReadVersion string `json:"readVersion,omitempty"`
	// Version is the resourceVersion the API server answered a write or a take with.
	Version string `json:"version,omitempty"`
	// Paths are the field paths a plan's dry run changes.
	Paths []string `json:"paths,omitempty"`
	// Expect maps each field path the folder sets to the value the dry run left there, as JSON: the
	// values a write of the applier's leaves, defaulting and normalizing included. The operator
	// decides a write whose answer was lost by them. A Secret's values, and long values, are held as
	// hashes keyed with the request's ExpectKey.
	Expect map[string]string `json:"expect,omitempty"`
	Result DeleteResult      `json:"result,omitempty"`
	Phase  Phase             `json:"phase,omitempty"`
	// Cause is the code of an end that is no success, and OwnedByAnother the objects of a
	// CauseOwnedByAnother.
	Cause          Cause         `json:"cause,omitempty"`
	OwnedByAnother []OwnedObject `json:"ownedByAnother,omitempty"`
}

// Operation is the applier's record of one run, as describe reports it.
type Operation struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Mode   Mode   `json:"mode"`
	Phase  Phase  `json:"phase"`
	// Cause and OwnedByAnother are the end event's, and Reason says the same in words.
	Cause          Cause         `json:"cause,omitempty"`
	OwnedByAnother []OwnedObject `json:"ownedByAnother,omitempty"`
	Reason         string        `json:"reason,omitempty"`
}

// Describe is the answer to GET {url}: what the applier applies and where it stands.
type Describe struct {
	Protocol   int    `json:"protocol"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Path       string `json:"path"`
	// Prune says whether an apply deletes the objects that left the folder.
	Prune     bool       `json:"prune"`
	Reports   bool       `json:"reports"`
	Operation *Operation `json:"operation,omitempty"`
}

// Run is the answer to GET {url}/runs/{id}: the run as the applier recorded it.
type Run struct {
	Operation Operation `json:"operation"`
	Events    []Event   `json:"events"`
}

// ContentType is the report stream's media type.
const ContentType = "application/x-ndjson"

// EventWriter writes a report, one event per line, flushing each line so the operator sees it as
// soon as it is sent.
type EventWriter struct {
	enc   *json.Encoder
	flush func()
}

// NewEventWriter writes to w, flushing after each event when w is an http.Flusher.
func NewEventWriter(w io.Writer) *EventWriter {
	ew := &EventWriter{enc: json.NewEncoder(w), flush: func() {}}
	if f, ok := w.(http.Flusher); ok {
		ew.flush = f.Flush
	}
	return ew
}

// Write sends one event.
func (w *EventWriter) Write(ev Event) error {
	if err := w.enc.Encode(ev); err != nil {
		return err
	}
	w.flush()
	return nil
}

// ReadEvents calls fn for each event of a report until the stream ends. It returns nil only when
// the stream ended right after an end event; a stream that breaks off before one returns
// ErrReportBroken, wrapping the read error if there was one.
func ReadEvents(r io.Reader, fn func(Event)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, initialLineBytes), maxLineBytes)
	ended := false
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return fmt.Errorf("%w: %w", ErrReportBroken, err)
		}
		fn(ev)
		if ev.Event == EventEnd {
			ended = true
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrReportBroken, err)
	}
	if !ended {
		return ErrReportBroken
	}
	return nil
}

// ErrReportBroken is a report stream that ended without an end event.
var ErrReportBroken = errors.New("report broke off before its end")

const (
	// initialLineBytes and maxLineBytes bound one report line: a plan event carries the expected
	// values of one object.
	initialLineBytes = 64 << 10
	maxLineBytes     = 16 << 20
)
