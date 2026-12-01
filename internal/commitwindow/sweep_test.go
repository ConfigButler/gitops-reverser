// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

func storedWindow(
	name string,
	outcome v1alpha3.CommitWindowOutcome,
	annotations map[string]string,
) *v1alpha3.CommitWindow {
	withID := map[string]string{v1alpha3.CommitWindowIDAnnotation: windowID(name)}
	for k, v := range annotations {
		withID[k] = v
	}
	return &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Annotations: withID},
		Spec:       v1alpha3.CommitWindowSpec{},
		Status:     v1alpha3.CommitWindowStatus{Outcome: outcome},
	}
}

// The sweep deletes the records past their delete-after time, marks the ones without an outcome that
// the writer does not hold Interrupted, and leaves the open ones and the ones not due alone.
func TestSweep_ExpiresAndInterrupts(t *testing.T) {
	past := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Format(time.RFC3339)
	future := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC).Format(time.RFC3339)
	after := map[string]string{v1alpha3.DeleteAfterAnnotation: past}
	w, c, clock := newTestWriter(t, interceptor.Funcs{},
		storedWindow("expired", v1alpha3.CommitWindowOutcomeCommitted, after),
		storedWindow("not-due", v1alpha3.CommitWindowOutcomeNoChange,
			map[string]string{v1alpha3.DeleteAfterAnnotation: future}),
		storedWindow("kept", v1alpha3.CommitWindowOutcomeDropped, nil),
		storedWindow("mistyped", v1alpha3.CommitWindowOutcomeDropped,
			map[string]string{v1alpha3.DeleteAfterAnnotation: "tomorrow"}),
		storedWindow("orphaned", "", nil),
		storedWindow("open", "", nil),
	)
	ctx := context.Background()
	w.RecordWindow(opened("open", clock.Now(), configMapWrite("web", "a1")))

	require.NoError(t, w.Sweep(ctx))

	err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: "expired"}, &v1alpha3.CommitWindow{})
	assert.True(t, apierrors.IsNotFound(err), "past its delete-after time, the record is deleted")
	for _, name := range []string{"not-due", "kept", "mistyped"} {
		assert.NotEmpty(t, get(t, c, name).Status.Outcome, "%s is kept", name)
	}

	orphaned := get(t, c, "orphaned")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, orphaned.Status.Outcome)
	assert.Equal(t, interruptedMessage, orphaned.Status.Message)
	assert.Equal(t, clock.Now().Add(DefaultTTL).Format(time.RFC3339),
		orphaned.Annotations[v1alpha3.DeleteAfterAnnotation])
	ready, reason := condition(orphaned, conditionReady)
	assert.Equal(t, metav1.ConditionFalse, ready, "an interrupted window cannot show it succeeded")
	assert.Equal(t, "Interrupted", reason)
	stalled, _ := condition(orphaned, conditionStalled)
	assert.Equal(t, metav1.ConditionTrue, stalled)

	assert.Empty(t, get(t, c, "open").Status.Outcome, "a window the writer holds is left alone")
}

// A record the writer finished after the sweep listed it is not marked Interrupted: the change is
// conditional on the version the list returned.
func TestSweep_NeverOverwritesAFresherRecord(t *testing.T) {
	w, c, _ := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			// The writer's own write of the outcome lands between the list and the sweep's update.
			fresh := &v1alpha3.CommitWindow{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
				return err
			}
			if fresh.Status.Outcome == "" {
				fresh.Status.Outcome = v1alpha3.CommitWindowOutcomeCommitted
				if err := c.Status().Update(ctx, fresh); err != nil {
					return err
				}
			}
			return c.Status().Update(ctx, obj)
		},
	}, storedWindow("racing", "", nil))

	require.NoError(t, w.Sweep(context.Background()))
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, get(t, c, "racing").Status.Outcome)
}

// A sweep whose outcome write fails leaves the record stamped and without an outcome, so the next
// sweep finishes it: an interrupted record is never left kept for good by accident. A record somebody
// took the delete-after time off is still kept.
func TestSweep_AFailedInterruptIsFinishedByTheNextSweep(t *testing.T) {
	var failStatus atomic.Bool
	failStatus.Store(true)
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if failStatus.Load() {
				return errors.New("the API server is away")
			}
			return c.Status().Update(ctx, obj)
		},
	}, storedWindow("orphaned", "", nil), storedWindow("kept-on-purpose", v1alpha3.CommitWindowOutcomeInterrupted, nil))
	ctx := context.Background()

	require.NoError(t, w.Sweep(ctx))
	orphaned := get(t, c, "orphaned")
	assert.Empty(t, orphaned.Status.Outcome)
	stamped := orphaned.Annotations[v1alpha3.DeleteAfterAnnotation]
	assert.NotEmpty(t, stamped, "the delete-after time goes first")

	failStatus.Store(false)
	clock.advance(time.Minute)
	require.NoError(t, w.Sweep(ctx))
	orphaned = get(t, c, "orphaned")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, orphaned.Status.Outcome)
	assert.Equal(t, stamped, orphaned.Annotations[v1alpha3.DeleteAfterAnnotation], "the first stamp stands")

	clock.advance(DefaultTTL)
	require.NoError(t, w.Sweep(ctx))
	err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: "orphaned"}, &v1alpha3.CommitWindow{})
	assert.True(t, apierrors.IsNotFound(err), "past its time, the interrupted record is deleted")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, get(t, c, "kept-on-purpose").Status.Outcome,
		"a record with an outcome and no delete-after time was kept on purpose")
}

// The sweep reads the records a page at a time, so its memory is bounded by a page.
func TestSweep_ReadsAPageAtATime(t *testing.T) {
	const records = 2*sweepPageSize + 1
	objects := make([]client.Object, 0, records)
	for i := range records {
		objects = append(objects, storedWindow(fmt.Sprintf("w-%03d", i), v1alpha3.CommitWindowOutcomeCommitted,
			map[string]string{v1alpha3.DeleteAfterAnnotation: "2026-11-01T00:00:00Z"}))
	}
	var mu sync.Mutex
	var limits []int64
	w, c, _ := newTestWriter(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listOpts := &client.ListOptions{}
			listOpts.ApplyOptions(opts)
			mu.Lock()
			limits = append(limits, listOpts.Limit)
			mu.Unlock()
			return c.List(ctx, list, opts...)
		},
	}, objects...)

	require.NoError(t, w.Sweep(context.Background()))
	require.NotEmpty(t, limits)
	for _, limit := range limits {
		assert.Equal(t, int64(sweepPageSize), limit, "every list the sweep makes asks for one page")
	}
	left := &v1alpha3.CommitWindowList{}
	require.NoError(t, c.List(context.Background(), left))
	assert.Empty(t, left.Items, "every expired record on every page is deleted")
}
