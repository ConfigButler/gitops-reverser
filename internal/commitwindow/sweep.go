// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// sweepPageSize is how many CommitWindows the sweep reads per list request, so its memory is bounded
// by a page, never by how many records retention keeps.
const sweepPageSize = 100

// sweepState is where the sweep stands. Only the writer's loop reads or changes it.
type sweepState struct {
	// running is true while a pass is under way: its next page is read on the loop's next turn.
	running bool
	// continueToken is the list's continue token for the pass's next page.
	continueToken string
	// nextPass is when the next pass starts, once this one is done.
	nextPass time.Time
}

// sweepDue reports whether the loop reads a sweep page on this turn: a pass is under way, or the next
// one is due.
func (w *Writer) sweepDue() bool {
	return w.sweep.running || !w.now().Before(w.sweep.nextPass)
}

// sweepPage reads the sweep's next page of CommitWindows and handles each: it deletes each whose
// delete-after time has passed, and marks each without an outcome that the writer does not hold
// Interrupted. Its outcome is unknown, because an earlier process stopped, or this one gave up its
// record. A window the writer holds is open, or waits to be written, and is left alone.
//
// The loop calls it between write passes, one page per turn, so a large backlog of records never
// holds up the records being written. A pass ends after its last page, or on a list error (a continue
// token that expired included): the next pass starts SweepInterval later, from the first page.
//
// Each change is conditional on the resourceVersion the list returned, because the writer is not the
// only one who changes records: somebody may edit one, or remove its delete-after time to keep it.
// A change that conflicts is left for the next pass.
func (w *Writer) sweepPage(ctx context.Context) error {
	w.sweep.running = true
	page := &v1alpha3.CommitWindowList{}
	err := w.apiReader.List(ctx, page, client.Limit(sweepPageSize), client.Continue(w.sweep.continueToken))
	if err == nil {
		now := w.now()
		for i := range page.Items {
			if err = ctx.Err(); err != nil {
				break
			}
			w.sweepOne(ctx, &page.Items[i], now)
		}
	}
	if err != nil || page.Continue == "" {
		w.sweep = sweepState{nextPass: w.now().Add(w.SweepInterval)}
		return err
	}
	w.sweep.continueToken = page.Continue
	return nil
}

// sweepOne expires or interrupts one listed CommitWindow, as sweepPage describes.
func (w *Writer) sweepOne(ctx context.Context, window *v1alpha3.CommitWindow, now time.Time) {
	if !window.DeletionTimestamp.IsZero() {
		return
	}
	var err error
	switch {
	case window.Status.Outcome != "":
		err = w.expire(ctx, window, now)
	case !w.holds(client.ObjectKeyFromObject(window), window.Annotations[v1alpha3.CommitWindowIDAnnotation]):
		err = w.interrupt(ctx, window, now)
	}
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) && !errors.Is(err, errGone) {
		w.log.Error(err, "CommitWindow sweep could not update a record",
			"commitWindow", client.ObjectKeyFromObject(window).String())
	}
}

// holds reports whether the writer holds the record of the window id under key. Only the loop calls
// it, and only the loop writes records, so no write of that record is in flight while it is asked.
// The answer false stays true: the writer takes a window's record only when the window opens, and a
// window opens once, so a record it no longer holds never comes back.
func (w *Writer) holds(key types.NamespacedName, id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	r, ok := w.records[key]
	return ok && id != "" && r.id == id
}

// expire deletes window once its delete-after time has passed. No annotation, or one that is not an
// RFC 3339 time, keeps it.
func (w *Writer) expire(ctx context.Context, window *v1alpha3.CommitWindow, now time.Time) error {
	value, ok := window.Annotations[v1alpha3.DeleteAfterAnnotation]
	if !ok {
		return nil
	}
	deleteAfter, parsed := parseDeleteAfter(value)
	if !parsed {
		w.log.V(1).Info("CommitWindow delete-after annotation is not an RFC 3339 time; keeping it",
			"commitWindow", client.ObjectKeyFromObject(window).String(), "value", value)
		return nil
	}
	if now.Before(deleteAfter) {
		return nil
	}
	rv := window.ResourceVersion
	return w.client.Delete(ctx, window, client.Preconditions{ResourceVersion: &rv})
}

// interrupt marks window Interrupted. Its delete-after time is stamped first, as the writer stamps a
// window that ended: a failure between the two leaves the record without an outcome, and the next
// pass finishes it. Both writes are conditional on the version the list returned.
func (w *Writer) interrupt(ctx context.Context, window *v1alpha3.CommitWindow, now time.Time) error {
	next := window
	if w.TTL > 0 {
		stamped, err := w.stampOnce(ctx, window, now)
		if err != nil {
			return err
		}
		next = stamped
	}
	next = next.DeepCopy()
	next.Status.Outcome = v1alpha3.CommitWindowOutcomeInterrupted
	next.Status.Message = interruptedMessage
	setConditions(&next.Status, now)
	stampGeneration(&next.Status, next.Generation)
	if err := w.client.Status().Update(ctx, next); err != nil {
		return err
	}
	w.log.Info("Marked a CommitWindow Interrupted: its outcome was never recorded",
		"commitWindow", client.ObjectKeyFromObject(window).String())
	return nil
}

// parseDeleteAfter reads the annotation's RFC 3339 time, reporting false for anything else.
func parseDeleteAfter(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, value)
	return t, err == nil
}
