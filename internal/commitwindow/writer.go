// SPDX-License-Identifier: Apache-2.0

// Package commitwindow keeps a CommitWindow record of every commit window a branch worker opens:
// docs/configuration.md#commit-window-records. The worker hands each decision to the Writer without
// waiting. The Writer's one loop makes every change to a record: it writes the records, and, a page
// at a time between those writes, sweeps them, deleting the expired ones and marking Interrupted the
// ones whose outcome was never recorded.
package commitwindow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/retention"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// +kubebuilder:rbac:groups=configbutler.ai,resources=commitwindows,verbs=get;list;create;update;patch;delete
// +kubebuilder:rbac:groups=configbutler.ai,resources=commitwindows/status,verbs=get;update;patch

const (
	// DefaultTTL is how long a CommitWindow is kept once its outcome is recorded.
	DefaultTTL = retention.DefaultTTL
	// DefaultMaxUnwritten is how many windows the writer holds before it gives up the oldest that
	// ended: memory grows with windows, never with updates.
	DefaultMaxUnwritten = 1000
	// DefaultStatusInterval is how often, at most, an open window's status is written.
	DefaultStatusInterval = time.Second
	// DefaultSweepInterval is how long after one sweep pass ends the next starts. The first starts at
	// once.
	DefaultSweepInterval = time.Minute

	// retryBase and retryMax bound the backoff of a write that failed.
	retryBase = time.Second
	retryMax  = time.Minute
	// maxConflicts bounds how often one status write reads the record again after a conflict.
	maxConflicts = 3

	// interruptedMessage is the message of a window whose outcome was never recorded.
	interruptedMessage = "the outcome was never recorded: GitOps Reverser stopped, or gave up " +
		"updating this record; the commit may have reached the remote anyway"
)

// The values of gitopsreverser_commit_window_record_writes_total's outcome label.
const (
	outcomeWritten = "written"
	outcomeRetried = "retried"
	outcomeGivenUp = "given_up"
)

var (
	// errGone is a write whose CommitWindow, or GitTarget, is gone: nothing is left to record. A
	// GitTarget recreated under the same name is another one, and gone too.
	errGone = errors.New("the CommitWindow or its GitTarget is gone")
	// errNameTaken is a create whose name another window's record holds.
	errNameTaken = errors.New("another window's record holds the name")
	// errEnded is a status write whose record took another outcome meanwhile, such as the sweep's
	// Interrupted of an earlier leader that still ran: an outcome is final, and is never written over.
	errEnded = errors.New("the record holds another outcome")
	// errRecorded is a write whose record holds its outcome already: an earlier write of it landed,
	// and its answer was lost. The write is done, and nothing else of the record is touched.
	errRecorded = errors.New("the record holds this outcome already")
)

var (
	_ git.WindowRecorder             = (*Writer)(nil)
	_ manager.Runnable               = (*Writer)(nil)
	_ manager.LeaderElectionRunnable = (*Writer)(nil)
)

// Writer writes the CommitWindow records of the branch workers' windows. It implements
// git.WindowRecorder, and runs as a manager.Runnable beside the branch workers, on the leader as
// they are.
//
// It holds the latest state of each window until written. An open window is written at most once per
// StatusInterval; its close and its outcome are written as soon as they come. A write that fails is
// tried again with backoff, and a window that ended is held until it is written, unless the writer
// holds more than MaxUnwritten windows: then the oldest that ended are given up first, counted and
// logged. Nothing here ever reaches back into a worker.
//
// One goroutine, the loop Start runs, makes every API call: the record writes, and the sweep's list,
// deletes and Interrupted marks. RecordWindow only changes the records in memory, under mu, and wakes
// the loop. Every write is still conditional on the record's resourceVersion, because the writer is
// not the only one who changes records: somebody may edit one, or remove its delete-after time to keep
// it, and an earlier leader may not have stopped yet.
type Writer struct {
	// client creates, updates and deletes CommitWindows, and reads GitTargets from the cache.
	client client.Client
	// apiReader reads CommitWindows uncached: the sweep's list, and a re-read after a conflict. The
	// operator does not watch CommitWindows.
	apiReader client.Reader
	log       logr.Logger

	// TTL is how long a CommitWindow is kept once its outcome is recorded; zero keeps it. Set before
	// Start, as are the other exported fields.
	TTL            time.Duration
	MaxUnwritten   int
	StatusInterval time.Duration
	SweepInterval  time.Duration

	now func() time.Time

	mu      sync.Mutex
	records map[types.NamespacedName]*record
	seq     uint64
	wake    chan struct{}

	// sweep is where the sweep stands; only the loop reads or changes it.
	sweep sweepState
}

// NewWriter returns a Writer that writes through c and lists through apiReader.
func NewWriter(c client.Client, apiReader client.Reader, log logr.Logger) *Writer {
	return &Writer{
		client:         c,
		apiReader:      apiReader,
		log:            log,
		TTL:            DefaultTTL,
		MaxUnwritten:   DefaultMaxUnwritten,
		StatusInterval: DefaultStatusInterval,
		SweepInterval:  DefaultSweepInterval,
		now:            time.Now,
		records:        map[types.NamespacedName]*record{},
		wake:           make(chan struct{}, 1),
	}
}

// NeedLeaderElection is true: the branch workers that record run only on the leader.
func (w *Writer) NeedLeaderElection() bool { return true }

// RecordWindow holds update for its window's record. It never blocks on the API server: it changes
// the record in memory and returns. An update of a window the writer holds no record of, other than
// its opening, is dropped: the record was given up, and the sweep marks it Interrupted. An update
// whose ID differs from the record held under its name is another window's, and is dropped too.
func (w *Writer) RecordWindow(update git.WindowUpdate) {
	key := types.NamespacedName{Namespace: update.Namespace, Name: update.Name}
	w.mu.Lock()
	r := w.records[key]
	switch {
	case r == nil && update.Kind == git.WindowOpened:
		w.seq++
		r = newRecord(update, w.seq)
		w.records[key] = r
	case r == nil:
		// Given up: the sweep marks it Interrupted.
		w.mu.Unlock()
		return
	case r.id != update.ID:
		// Another window drew the same name while this one's record is held: its updates never merge
		// into this record. The newcomer gets none, and the sweep never sees it.
		w.mu.Unlock()
		if update.Kind == git.WindowOpened {
			countWrite(outcomeGivenUp)
			w.log.Info("Gave up a CommitWindow record: another window's record holds its name",
				"commitWindow", key.String())
		}
		return
	}
	r.apply(update)
	w.limit()
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// limit gives up records until at most MaxUnwritten are held: the oldest that ended first, then the
// oldest. The caller holds mu.
func (w *Writer) limit() {
	for w.MaxUnwritten > 0 && len(w.records) > w.MaxUnwritten {
		var oldest, oldestEnded *record
		for _, r := range w.records {
			if oldest == nil || r.seq < oldest.seq {
				oldest = r
			}
			if r.terminal() && (oldestEnded == nil || r.seq < oldestEnded.seq) {
				oldestEnded = r
			}
		}
		victim := oldestEnded
		if victim == nil {
			victim = oldest
		}
		delete(w.records, victim.key)
		countWrite(outcomeGivenUp)
		w.log.Info("Gave up a CommitWindow record: too many are waiting to be written",
			"commitWindow", victim.key.String(), "outcome", string(victim.status.Outcome),
			"held", len(w.records), "limit", w.MaxUnwritten)
	}
}

// Start runs the loop that makes every change to a record, until ctx ends. Each turn writes every
// record that is due, then reads and handles one sweep page if a pass is under way or due. It waits
// for the next write or pass to fall due, or for RecordWindow, only once no pass is under way: the
// pages of one pass follow one another, with the writes that fell due in between.
func (w *Writer) Start(ctx context.Context) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		next := w.turn(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if w.sweep.running {
			continue
		}
		timer = resetTimer(timer, max(next.Sub(w.now()), 0))
		select {
		case <-ctx.Done():
			return nil
		case <-w.wake:
		case <-timer.C:
		}
	}
}

// turn is one turn of the loop: it writes every record that is due, then reads and handles one sweep
// page when a pass is under way or due. It returns when the next write or pass falls due.
func (w *Writer) turn(ctx context.Context) time.Time {
	next := w.writeDue(ctx)
	if ctx.Err() == nil && w.sweepDue() {
		if err := w.sweepPage(ctx); err != nil && ctx.Err() == nil {
			w.log.Error(err, "CommitWindow sweep could not list the records; the next pass starts over",
				"nextPass", w.sweep.nextPass)
		}
	}
	if next.IsZero() || w.sweep.nextPass.Before(next) {
		next = w.sweep.nextPass
	}
	return next
}

// resetTimer arms timer, or a new one, to fire after d.
func resetTimer(timer *time.Timer, d time.Duration) *time.Timer {
	if timer == nil {
		return time.NewTimer(d)
	}
	timer.Stop()
	timer.Reset(d)
	return timer
}

// job is one record's state as it is written, taken under mu and written without it.
type job struct {
	r        *record
	version  uint64
	status   v1alpha3.CommitWindowStatus
	terminal bool
	endedAt  time.Time
	current  *v1alpha3.CommitWindow
}

// writeDue writes every record that is due, and returns when the next one will be, or zero when
// none waits.
func (w *Writer) writeDue(ctx context.Context) time.Time {
	jobs, next := w.dueJobs()
	for _, j := range jobs {
		if ctx.Err() != nil {
			return time.Time{}
		}
		// Cut here rather than under mu: serializing a large window must not hold up RecordWindow.
		fitStatus(&j.status)
		current, err := w.write(ctx, j)
		if retryAt := w.settle(j, current, err); !retryAt.IsZero() && (next.IsZero() || retryAt.Before(next)) {
			next = retryAt
		}
	}
	return next
}

// dueJobs takes the records due to be written now, and when the next one is due.
func (w *Writer) dueJobs() ([]job, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	var jobs []job
	var next time.Time
	for _, r := range w.records {
		if !r.dirty() {
			continue
		}
		due := r.retryAt
		if r.status.ClosedAt == nil && !r.terminal() && !r.lastWrite.IsZero() {
			// An open window: at most one status write per interval. Its close and outcome are
			// written as soon as they come.
			if paced := r.lastWrite.Add(w.StatusInterval); paced.After(due) {
				due = paced
			}
		}
		if due.After(now) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		jobs = append(jobs, job{r: r, version: r.version, status: r.snapshot(), terminal: r.terminal(),
			endedAt: r.endedAt, current: r.current})
	}
	return jobs, next
}

// settle records what writing j did, and returns when the record is to be tried again, or zero.
func (w *Writer) settle(j job, current *v1alpha3.CommitWindow, err error) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := j.r
	if w.records[r.key] != r {
		// Given up while it was written.
		return time.Time{}
	}
	now := w.now()
	switch {
	case err == nil:
		countWrite(outcomeWritten)
		r.written, r.current, r.lastWrite, r.failures, r.retryAt = j.version, current, now, 0, time.Time{}
		if r.terminal() && !r.dirty() {
			delete(w.records, r.key)
		}
		return time.Time{}
	case errors.Is(err, errGone):
		delete(w.records, r.key)
		w.log.V(1).Info("CommitWindow record not written: it, or its GitTarget, is gone",
			"commitWindow", r.key.String())
		return time.Time{}
	case errors.Is(err, errEnded):
		delete(w.records, r.key)
		countWrite(outcomeGivenUp)
		w.log.Info("Gave up a CommitWindow record: it holds another outcome, which is final",
			"commitWindow", r.key.String(), "outcome", string(j.status.Outcome))
		return time.Time{}
	case errors.Is(err, errNameTaken):
		delete(w.records, r.key)
		countWrite(outcomeGivenUp)
		w.log.Info("Gave up a CommitWindow record: another window's record holds its name",
			"commitWindow", r.key.String())
		return time.Time{}
	default:
		countWrite(outcomeRetried)
		r.failures++
		r.retryAt = now.Add(backoff(r.failures))
		w.log.V(1).Info("Could not write a CommitWindow record; trying again",
			"commitWindow", r.key.String(), "failures", r.failures, "retryAt", r.retryAt, "error", err.Error())
		return r.retryAt
	}
}

// backoff is how long to wait after failures writes failed in a row.
func backoff(failures int) time.Duration {
	d := retryBase
	for i := 1; i < failures && d < retryMax; i++ {
		d *= 2
	}
	return min(d, retryMax)
}

// write writes one record: it creates the CommitWindow when it does not exist yet and writes its
// status. A window that ended has its delete-after time stamped BEFORE its outcome is written, so a
// record with an outcome and no delete-after time is one somebody kept on purpose: a failure between
// the two writes leaves a record without an outcome, which this writer, or the sweep, finishes later.
// It returns the CommitWindow as last written.
//
// A record that has an outcome is final, whichever write finds it: the create that finds the record
// there already, the delete-after stamp, or the status write. Its outcome, its conditions and its
// delete-after annotation, which someone may have removed to keep it, are never touched again.
func (w *Writer) write(ctx context.Context, j job) (*v1alpha3.CommitWindow, error) {
	current, err := w.writeSteps(ctx, j)
	if errors.Is(err, errRecorded) {
		return current, nil
	}
	return current, err
}

// writeSteps is write's create, stamp and status write. A record found with an outcome ends it with
// errRecorded, and that record, or errEnded.
func (w *Writer) writeSteps(ctx context.Context, j job) (*v1alpha3.CommitWindow, error) {
	current := j.current
	if current == nil {
		created, err := w.create(ctx, j)
		if err != nil {
			return nil, err
		}
		current = created
	}
	if err := final(current, j.status.Outcome); err != nil {
		return current, err
	}
	if current.Labels[v1alpha3.CommitWindowChangeKeyLabel] != j.status.ChangeKey {
		labeled, err := w.labelChangeKey(ctx, current, j.r.id, j.status.ChangeKey)
		if err != nil {
			return labeled, err
		}
		current = labeled
	}
	if j.terminal {
		stamped, err := w.stampDeleteAfter(ctx, current, j.r.id, j.status.Outcome, j.endedAt)
		if err != nil {
			return stamped, err
		}
		current = stamped
	}
	return w.writeStatus(ctx, current, j.r.id, j.status)
}

// final is nil while window has no outcome. With one it is final: errRecorded when it is outcome,
// this write's own, and errEnded when it is another.
func final(window *v1alpha3.CommitWindow, outcome v1alpha3.CommitWindowOutcome) error {
	if window.Status.Outcome == "" {
		return nil
	}
	if window.Status.Outcome == outcome {
		return errRecorded
	}
	return errEnded
}

// create creates the CommitWindow, owned by its GitTarget, and carrying the window's ID. The GitTarget
// is read from the cache: one whose UID is not the one the window opened under was deleted and
// recreated under the same name since, and the window's is gone. A window that ended before it was
// first written gets its delete-after time on creation.
func (w *Writer) create(ctx context.Context, j job) (*v1alpha3.CommitWindow, error) {
	r := j.r
	target := &v1alpha3.GitTarget{}
	if err := w.client.Get(
		ctx,
		types.NamespacedName{Namespace: r.key.Namespace, Name: r.gitTarget},
		target,
	); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errGone
		}
		return nil, fmt.Errorf("read GitTarget %s/%s: %w", r.key.Namespace, r.gitTarget, err)
	}
	if !target.DeletionTimestamp.IsZero() || (r.gitTargetUID != "" && string(target.UID) != r.gitTargetUID) {
		return nil, errGone
	}
	window := &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{
			Name:        r.key.Name,
			Namespace:   r.key.Namespace,
			Annotations: map[string]string{v1alpha3.CommitWindowIDAnnotation: r.id},
			Labels:      changeKeyLabels(j.status.ChangeKey),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha3.GroupVersion.String(),
				Kind:       "GitTarget",
				Name:       target.Name,
				UID:        target.UID,
			}},
		},
		Spec: v1alpha3.CommitWindowSpec{},
	}
	window.Spec.GitTargetRef.Name = r.gitTarget
	if j.terminal && w.TTL > 0 {
		retention.Stamp(window, w.endedAt(j.endedAt), w.TTL)
	}
	err := w.client.Create(ctx, window)
	switch {
	case err == nil:
		return window, nil
	case apierrors.IsAlreadyExists(err):
		// An earlier create of this record landed and its answer was lost, or another window drew the
		// same name: only the ID tells the two apart.
		return w.reread(ctx, r.key, r.id)
	case apierrors.IsNotFound(err):
		// The namespace is gone.
		return nil, errGone
	default:
		return nil, fmt.Errorf("create %s: %w", r.key, err)
	}
}

// reread reads the CommitWindow key names, uncached, and returns it only when it records the window
// id: errNameTaken when it records another, or carries no ID at all, and errGone when it is gone.
func (w *Writer) reread(ctx context.Context, key types.NamespacedName, id string) (*v1alpha3.CommitWindow, error) {
	fresh := &v1alpha3.CommitWindow{}
	if err := w.apiReader.Get(ctx, key, fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errGone
		}
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	if !recordsWindow(fresh, id) {
		return nil, errNameTaken
	}
	return fresh, nil
}

// recordsWindow reports whether window is the record of the window id.
func recordsWindow(window *v1alpha3.CommitWindow, id string) bool {
	return id != "" && window.Annotations[v1alpha3.CommitWindowIDAnnotation] == id
}

// writeStatus replaces current's status with status, conditional on current's resourceVersion: a
// conflict reads the CommitWindow again, checks it is still the window id's record, and retries. A
// record that has an outcome is final, before any attempt (see final).
func (w *Writer) writeStatus(
	ctx context.Context, current *v1alpha3.CommitWindow, id string, status v1alpha3.CommitWindowStatus,
) (*v1alpha3.CommitWindow, error) {
	key := client.ObjectKeyFromObject(current)
	for range maxConflicts {
		if err := final(current, status.Outcome); err != nil {
			return current, err
		}
		next := current.DeepCopy()
		next.Status = *status.DeepCopy()
		stampGeneration(&next.Status, next.Generation)
		err := w.client.Status().Update(ctx, next)
		switch {
		case err == nil:
			return next, nil
		case apierrors.IsNotFound(err):
			return nil, errGone
		case !apierrors.IsConflict(err):
			return nil, fmt.Errorf("write the status of %s: %w", key, err)
		}
		fresh, err := w.reread(ctx, key, id)
		if err != nil {
			return nil, err
		}
		current = fresh
	}
	return nil, fmt.Errorf("write the status of %s: it kept changing under the write", key)
}

// labelChangeKey sets the change-key label of a CommitWindow whose window took a key after its record was
// created, so a client that selects its change's records by the label finds it. The patch is conditional
// on current's resourceVersion; a conflict reads the record again, and one that took an outcome meanwhile
// is final (see final).
func (w *Writer) labelChangeKey(
	ctx context.Context, current *v1alpha3.CommitWindow, id, key string,
) (*v1alpha3.CommitWindow, error) {
	k := client.ObjectKeyFromObject(current)
	for range maxConflicts {
		next := current.DeepCopy()
		if next.Labels == nil {
			next.Labels = map[string]string{}
		}
		next.Labels[v1alpha3.CommitWindowChangeKeyLabel] = key
		err := w.client.Patch(ctx, next, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{}))
		switch {
		case err == nil:
			return next, nil
		case apierrors.IsNotFound(err):
			return nil, errGone
		case !apierrors.IsConflict(err):
			return nil, fmt.Errorf("label the change key of %s: %w", k, err)
		}
		fresh, err := w.reread(ctx, k, id)
		if err != nil {
			return nil, err
		}
		current = fresh
		if current.Status.Outcome != "" || current.Labels[v1alpha3.CommitWindowChangeKeyLabel] == key {
			return current, nil
		}
	}
	return nil, fmt.Errorf("label the change key of %s: it kept changing under the write", k)
}

// stampDeleteAfter writes the delete-after time onto a CommitWindow that ended, unless it carries one
// already: a value somebody set wins. The patch is conditional on current's resourceVersion; a conflict
// reads the record again, and a record that took a delete-after time meanwhile keeps it. One that took
// an outcome meanwhile is final (see final), stamped or not: somebody may have removed its time to
// keep it.
func (w *Writer) stampDeleteAfter(
	ctx context.Context, current *v1alpha3.CommitWindow, id string, outcome v1alpha3.CommitWindowOutcome,
	endedAt time.Time,
) (*v1alpha3.CommitWindow, error) {
	if w.TTL <= 0 {
		return current, nil
	}
	key := client.ObjectKeyFromObject(current)
	for range maxConflicts {
		next, err := w.stampOnce(ctx, current, endedAt)
		if err == nil || !apierrors.IsConflict(err) {
			return next, err
		}
		if current, err = w.reread(ctx, key, id); err != nil {
			return nil, err
		}
		if err := final(current, outcome); err != nil {
			return current, err
		}
	}
	return nil, fmt.Errorf("stamp the delete-after time of %s: it kept changing under the write", key)
}

// stampOnce is one conditional attempt of stampDeleteAfter. A conflict is returned as is.
func (w *Writer) stampOnce(
	ctx context.Context, current *v1alpha3.CommitWindow, endedAt time.Time,
) (*v1alpha3.CommitWindow, error) {
	if retention.Stamped(current) {
		return current, nil
	}
	next := current.DeepCopy()
	retention.Stamp(next, w.endedAt(endedAt), w.TTL)
	err := w.client.Patch(ctx, next, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{}))
	switch {
	case err == nil:
		return next, nil
	case apierrors.IsNotFound(err):
		return nil, errGone
	case apierrors.IsConflict(err):
		return nil, err
	default:
		return nil, fmt.Errorf("stamp the delete-after time of %s: %w", client.ObjectKeyFromObject(current), err)
	}
}

// endedAt is when a window that ended at endedAt did, for its delete-after time: now, when that is not
// known.
func (w *Writer) endedAt(endedAt time.Time) time.Time {
	if endedAt.IsZero() {
		return w.now()
	}
	return endedAt
}

// countWrite counts one record write by outcome.
func countWrite(outcome string) {
	if telemetry.CommitWindowRecordWritesTotal == nil {
		return
	}
	telemetry.CommitWindowRecordWritesTotal.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("outcome", outcome)))
}

// changeKeyLabels is the labels of the record of a window of the change key, or nil for a keyless one.
func changeKeyLabels(key string) map[string]string {
	if key == "" {
		return nil
	}
	return map[string]string{v1alpha3.CommitWindowChangeKeyLabel: key}
}
