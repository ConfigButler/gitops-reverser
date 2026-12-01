// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// Sweep lists every CommitWindow once. It deletes each whose delete-after time has passed, and marks
// each without an outcome that the writer does not hold Interrupted: its outcome is unknown, because
// an earlier process stopped, or this one gave up its record. A window the writer holds is open, or
// waits to be written, and is left alone.
//
// Each change is conditional on the resourceVersion the list returned, so a record the writer wrote in
// between is never overwritten: the change conflicts, and the next sweep reads it again.
func (w *Writer) Sweep(ctx context.Context) error {
	list := &v1alpha3.CommitWindowList{}
	if err := w.apiReader.List(ctx, list); err != nil {
		return err
	}
	now := w.now()
	for i := range list.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		window := &list.Items[i]
		if !window.DeletionTimestamp.IsZero() {
			continue
		}
		var err error
		if window.Status.Outcome != "" {
			err = w.expire(ctx, window, now)
		} else if !w.open(client.ObjectKeyFromObject(window)) {
			err = w.interrupt(ctx, window, now)
		}
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			w.log.Error(err, "CommitWindow sweep could not update a record",
				"commitWindow", client.ObjectKeyFromObject(window).String())
		}
	}
	return nil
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

// interrupt marks window Interrupted and stamps its delete-after time.
func (w *Writer) interrupt(ctx context.Context, window *v1alpha3.CommitWindow, now time.Time) error {
	next := window.DeepCopy()
	next.Status.Outcome = v1alpha3.CommitWindowOutcomeInterrupted
	next.Status.Message = interruptedMessage
	if err := w.client.Status().Update(ctx, next); err != nil {
		return err
	}
	w.log.Info("Marked a CommitWindow Interrupted: its outcome was never recorded",
		"commitWindow", client.ObjectKeyFromObject(window).String())
	_, err := w.stampDeleteAfter(ctx, next, now)
	if errors.Is(err, errGone) {
		return nil
	}
	return err
}

// parseDeleteAfter reads the annotation's RFC 3339 time, reporting false for anything else.
func parseDeleteAfter(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, value)
	return t, err == nil
}
