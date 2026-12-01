// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// runSweep sweeps at once, and then every SweepInterval until ctx ends.
func (w *Writer) runSweep(ctx context.Context) {
	ticker := time.NewTicker(w.SweepInterval)
	defer ticker.Stop()
	for {
		if err := w.Sweep(ctx); err != nil && ctx.Err() == nil {
			w.log.Error(err, "CommitWindow sweep failed; it runs again on its interval")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweepPageSize is how many CommitWindows the sweep reads per list request, so its memory is bounded
// by a page, never by how many records retention keeps.
const sweepPageSize = 100

// Sweep reads every CommitWindow once, a page at a time. It deletes each whose delete-after time has
// passed, and marks each without an outcome that the writer does not hold Interrupted: its outcome is
// unknown, because an earlier process stopped, or this one gave up its record. A window the writer
// holds is open, or waits to be written, and is left alone.
//
// Each change is conditional on the resourceVersion the list returned, so a record the writer wrote in
// between is never overwritten: the change conflicts, and the next sweep reads it again.
func (w *Writer) Sweep(ctx context.Context) error {
	now := w.now()
	page := &v1alpha3.CommitWindowList{}
	for {
		if err := w.apiReader.List(ctx, page, client.Limit(sweepPageSize), client.Continue(page.Continue)); err != nil {
			return err
		}
		for i := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			w.sweepOne(ctx, &page.Items[i], now)
		}
		if page.Continue == "" {
			return nil
		}
		page = &v1alpha3.CommitWindowList{ListMeta: metav1.ListMeta{Continue: page.Continue}}
	}
}

// sweepOne expires or interrupts one listed CommitWindow, as Sweep describes.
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

// holds reports whether the writer holds the record of the window id under key.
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
// sweep finishes it. Both writes are conditional on the version the list returned.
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
