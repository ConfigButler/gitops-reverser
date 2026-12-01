// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// record is what the writer holds of one window: the state its updates built, and how far that state
// was written. The record grows with the window's objects, never with its updates: a write to an
// object it holds changes that object in place.
type record struct {
	key       types.NamespacedName
	gitTarget string

	status v1alpha3.CommitWindowStatus
	// objects are the window's objects in the order they were first written; index finds one by key.
	objects []*v1alpha3.CommitWindowObject
	index   map[git.WindowObjectKey]int
	// auditIDs are the distinct audit IDs the window's writes carry.
	auditIDs map[string]bool
	// endedAt is when the window's outcome was decided: the delete-after time runs from it.
	endedAt time.Time

	// version counts the updates applied; written is the version last written, so a record is
	// clean when the two agree.
	version uint64
	written uint64
	// created says the CommitWindow exists; current is the object as the API server last returned
	// it, whose resourceVersion the next status write is conditional on.
	created bool
	current *v1alpha3.CommitWindow
	// lastWrite is when the status was last written: an open window is written at most once per
	// statusInterval.
	lastWrite time.Time
	// failures counts the writes that failed in a row, and retryAt is when the next may be tried.
	failures int
	retryAt  time.Time
	// seq is the record's place in the order records were opened, which gives up the oldest first.
	seq uint64
}

// terminal reports whether the window ended: its outcome is the last update it gets.
func (r *record) terminal() bool { return r.status.Outcome != "" }

// dirty reports whether the record holds an update not written yet.
func (r *record) dirty() bool { return r.version != r.written }

// newRecord is the record of a window that just opened.
func newRecord(update git.WindowUpdate, seq uint64) *record {
	r := &record{
		key:       types.NamespacedName{Namespace: update.Namespace, Name: update.Name},
		gitTarget: update.GitTarget,
		index:     map[git.WindowObjectKey]int{},
		auditIDs:  map[string]bool{},
		seq:       seq,
	}
	openedAt := metav1.NewTime(update.At)
	r.status.Branch = update.Branch
	r.status.Author = &v1alpha3.CommitWindowAuthor{
		Username: update.Author, Attribution: attribution(update.Attribution),
	}
	r.status.OpenedAt = &openedAt
	if write := update.Write; write != nil {
		r.status.OpenedBy = &v1alpha3.CommitWindowObjectRef{
			Group: write.Key.Group, Resource: write.Key.Resource, Namespace: write.Key.Namespace,
			Name: write.Key.Name, AuditID: firstAuditID(write.Requests),
		}
	}
	return r
}

// apply applies one update of the record's window.
func (r *record) apply(update git.WindowUpdate) {
	r.version++
	if update.Timers != nil {
		r.status.Timers = timers(update.Timers)
	}
	switch update.Kind {
	case git.WindowOpened, git.WindowWrite:
		if update.Write != nil {
			r.addWrite(update.Write)
		}
	case git.WindowAttached:
		if req := update.Request; req != nil {
			r.status.CommitRequest = &v1alpha3.CommitWindowRequestRef{
				Namespace: req.Namespace, Name: req.Name, UID: req.UID,
			}
		}
	case git.WindowClosed:
		closedAt := metav1.NewTime(update.At)
		r.status.ClosedAt = &closedAt
		r.status.CloseReason = update.CloseReason
	case git.WindowEnded:
		r.end(update)
	}
}

// end records the window's outcome.
func (r *record) end(update git.WindowUpdate) {
	r.endedAt = update.At
	r.status.Outcome = update.Outcome
	r.status.Message = update.Message
	if update.Outcome != v1alpha3.CommitWindowOutcomeCommitted {
		return
	}
	r.status.Commit = update.Commit
	pushedAt := metav1.NewTime(update.At)
	r.status.PushedAt = &pushedAt
	for key, version := range update.Retained {
		if i, ok := r.index[key]; ok {
			r.objects[i].RetainedVersion = version
		}
	}
}

// addWrite records one write the window took.
func (r *record) addWrite(write *git.WindowWriteRecord) {
	r.status.WriteCount++
	i, ok := r.index[write.Key]
	if !ok {
		i = len(r.objects)
		r.index[write.Key] = i
		r.objects = append(r.objects, &v1alpha3.CommitWindowObject{
			Group: write.Key.Group, Resource: write.Key.Resource, Namespace: write.Key.Namespace,
			Name: write.Key.Name,
		})
	}
	object := r.objects[i]
	object.Version = write.Version
	if write.UID != "" {
		object.UID = write.UID
	}
	object.Operation = operation(write.Operation)
	object.Path = write.Path
	for _, observed := range write.Requests {
		request := v1alpha3.CommitWindowObjectRequest{
			AuditID: observed.AuditID, Match: string(observed.Match), Strength: strength(observed.Strength()),
			ResourceVersion: observed.ResourceVersion,
		}
		if !holdsRequest(object.Requests, request) {
			object.Requests = append(object.Requests, request)
		}
		if observed.AuditID != "" {
			r.auditIDs[observed.AuditID] = true
		}
	}
}

// holdsRequest reports whether requests holds the same request on the same version.
func holdsRequest(requests []v1alpha3.CommitWindowObjectRequest, request v1alpha3.CommitWindowObjectRequest) bool {
	for _, held := range requests {
		if held.AuditID == request.AuditID && held.ResourceVersion == request.ResourceVersion {
			return true
		}
	}
	return false
}

// snapshot is the record's status as it is written: a copy, with its counts. The caller cuts its lists
// to fit (fitStatus), outside the writer's lock.
func (r *record) snapshot() v1alpha3.CommitWindowStatus {
	status := *r.status.DeepCopy()
	status.ObjectCount = int32(len(r.objects))   //nolint:gosec // bounded by the worker's memory
	status.RequestCount = int32(len(r.auditIDs)) //nolint:gosec // bounded by the worker's memory
	status.Objects = make([]v1alpha3.CommitWindowObject, len(r.objects))
	for i, object := range r.objects {
		status.Objects[i] = *object.DeepCopy()
	}
	return status
}

// attribution is the record's spelling of a write's attribution outcome.
func attribution(outcome git.AttributionOutcome) v1alpha3.CommitWindowAttribution {
	switch outcome {
	case git.AttributionResolved:
		return v1alpha3.CommitWindowAttributionResolved
	case git.AttributionUnresolved:
		return v1alpha3.CommitWindowAttributionUnresolved
	case git.AttributionNotAttempted:
		return v1alpha3.CommitWindowAttributionNotAttempted
	default:
		return v1alpha3.CommitWindowAttributionUnresolved
	}
}

// strength is the record's spelling of a record's strength.
func strength(s git.RequestStrength) v1alpha3.CommitWindowRequestStrength {
	switch s {
	case git.StrengthStrong:
		return v1alpha3.CommitWindowRequestStrengthStrong
	case git.StrengthNone:
		return v1alpha3.CommitWindowRequestStrengthNone
	case git.StrengthWeak:
		return v1alpha3.CommitWindowRequestStrengthWeak
	default:
		return v1alpha3.CommitWindowRequestStrengthWeak
	}
}

// operation is the record's spelling of an event's operation, or empty for one it does not know.
func operation(op string) v1alpha3.CommitWindowOperation {
	switch strings.ToUpper(op) {
	case "CREATE":
		return v1alpha3.CommitWindowOperationCreate
	case "UPDATE":
		return v1alpha3.CommitWindowOperationUpdate
	case "DELETE":
		return v1alpha3.CommitWindowOperationDelete
	default:
		return ""
	}
}

// timers is the record's status of the timers in force.
func timers(t *git.WindowTimersRecord) *v1alpha3.CommitWindowTimersStatus {
	status := &v1alpha3.CommitWindowTimersStatus{
		IdleTimeout: &v1alpha3.CommitWindowTimer{Source: t.IdleSource},
		MaxDuration: &v1alpha3.CommitWindowTimer{Source: t.MaxSource, Value: &metav1.Duration{Duration: t.Max}},
	}
	if !t.NoIdle {
		status.IdleTimeout.Value = &metav1.Duration{Duration: t.Idle}
	}
	if !t.ClosesAt.IsZero() {
		closesAt := metav1.NewTime(t.ClosesAt)
		status.ClosesAt = &closesAt
	}
	return status
}

// firstAuditID is the first audit ID among records, or empty.
func firstAuditID(records []git.ObservedRequest) string {
	for _, r := range records {
		if r.AuditID != "" {
			return r.AuditID
		}
	}
	return ""
}
