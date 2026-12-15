// SPDX-License-Identifier: Apache-2.0

// Package protocol holds what the operator and folder-apply say to each other: the apply
// request, the describe answer and the report events, and the newline-delimited JSON that carries
// the report. Both sides import it, and nothing else in either does, so the two can move apart
// without a refactor.
//
// It is the spike's protocol (docs/future/folder-apply-plan.md, step 2): no API kind reads it yet.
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

// PathPrefix is where the applier process serves each FolderApplier's calls:
// {PathPrefix}{namespace}/{name}.
const PathPrefix = "/appliers/"

// ApplierURL is where the applier process served at base answers for one FolderApplier. The namespace
// and name are one path segment each, whatever they hold.
func ApplierURL(base, namespace, name string) string {
	return strings.TrimRight(base, "/") + PathPrefix + url.PathEscape(namespace) + "/" + url.PathEscape(name)
}

// OwnerAnnotation names, on every object folder-apply writes, the FolderApplier that applies it, as
// <namespace>/<name>. A FolderApplier changes and deletes no object that carries another one's, unless its
// request says TakeOver. An object without it is anyone's to apply. It says who applies the object, which is
// no part of what the object should be: the operator keeps it out of Git, and Expected leaves it out, since
// the operator judges versions that no longer carry it.
const OwnerAnnotation = "configbutler.ai/folder-applier"

// Mode says what an apply request asks for.
type Mode string

const (
	// ModeApply dry-runs, applies and prunes.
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
	// TakeOver makes the objects of the folder this FolderApplier's where another one applies them
	// (OwnerAnnotation). Without it such an object fails the run.
	TakeOver bool `json:"takeOver,omitempty"`
	// ExpectKey keys the hashes of the run's expected values: KeyBytes random bytes the operator
	// makes for each request and keeps. The applier uses it for the run and never stores it.
	ExpectKey []byte            `json:"expectKey"`
	Files     map[string][]byte `json:"files,omitempty"`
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
	// EventPlan follows each object's dry run: the action, the version read, the changed paths and
	// the values the write is expected to leave.
	EventPlan EventType = "plan"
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
	// Version is the resourceVersion the API server answered a write with.
	Version string `json:"version,omitempty"`
	// Paths are the field paths the dry run changes.
	Paths []string `json:"paths,omitempty"`
	// Expect maps each field path the folder sets to the value the dry run left there, as JSON: the
	// values a write of the applier's leaves, defaulting and normalizing included. The operator
	// decides a write whose answer was lost by them. A Secret's values, and long values, are held as
	// hashes keyed with the request's ExpectKey.
	Expect map[string]string `json:"expect,omitempty"`
	Result DeleteResult      `json:"result,omitempty"`
	Phase  Phase             `json:"phase,omitempty"`
}

// Operation is the applier's record of one run, as describe reports it.
type Operation struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Mode   Mode   `json:"mode"`
	Phase  Phase  `json:"phase"`
	Reason string `json:"reason,omitempty"`
}

// Describe is the answer to GET {url}: what the applier applies and where it stands.
type Describe struct {
	Protocol   int        `json:"protocol"`
	Repository string     `json:"repository"`
	Branch     string     `json:"branch"`
	Path       string     `json:"path"`
	Reports    bool       `json:"reports"`
	Operation  *Operation `json:"operation,omitempty"`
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
