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

// sweepPass runs one whole sweep pass, a page at a time, as the loop does.
func sweepPass(w *Writer) error {
	for {
		if err := w.sweepPage(context.Background()); err != nil {
			return err
		}
		if !w.sweep.running {
			return nil
		}
	}
}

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

	require.NoError(t, sweepPass(w))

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

// A record somebody else finished after the sweep listed it, such as an earlier leader that had not
// stopped yet, is not marked Interrupted: the change is conditional on the version the list returned.
func TestSweep_NeverOverwritesAFresherRecord(t *testing.T) {
	w, c, _ := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			// Another writer's outcome lands between the list and the sweep's update.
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

	require.NoError(t, sweepPass(w))
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, get(t, c, "racing").Status.Outcome)
}

// A pass whose outcome write fails leaves the record stamped and without an outcome, so the next pass
// finishes it: an interrupted record is never left kept for good by accident. A record somebody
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

	require.NoError(t, sweepPass(w))
	orphaned := get(t, c, "orphaned")
	assert.Empty(t, orphaned.Status.Outcome)
	stamped := orphaned.Annotations[v1alpha3.DeleteAfterAnnotation]
	assert.NotEmpty(t, stamped, "the delete-after time goes first")

	failStatus.Store(false)
	clock.advance(time.Minute)
	require.NoError(t, sweepPass(w))
	orphaned = get(t, c, "orphaned")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, orphaned.Status.Outcome)
	assert.Equal(t, stamped, orphaned.Annotations[v1alpha3.DeleteAfterAnnotation], "the first stamp stands")

	clock.advance(DefaultTTL)
	require.NoError(t, sweepPass(w))
	err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: "orphaned"}, &v1alpha3.CommitWindow{})
	assert.True(t, apierrors.IsNotFound(err), "past its time, the interrupted record is deleted")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, get(t, c, "kept-on-purpose").Status.Outcome,
		"a record with an outcome and no delete-after time was kept on purpose")
}

// listCall is one list request the sweep made: the page size it asked for and the continue token it
// sent.
type listCall struct {
	limit int64
	token string
}

// pagedRecords is a fake list of CommitWindows served in explicit pages of sweepPageSize, by name,
// with continue tokens "page-2", "page-3" and so on: the fake client ignores Limit and Continue. It
// records every request, and fails the one whose token is failOn, once.
type pagedRecords struct {
	mu     sync.Mutex
	pages  [][]string
	calls  []listCall
	failOn string
}

// storedRecords are count records with an outcome and the delete-after time deleteAfter, and the
// pages they are served in.
func storedRecords(count int, deleteAfter string) ([]client.Object, *pagedRecords) {
	objects := make([]client.Object, 0, count)
	paged := &pagedRecords{}
	for i := range count {
		name := fmt.Sprintf("w-%03d", i)
		objects = append(objects, storedWindow(name, v1alpha3.CommitWindowOutcomeCommitted,
			map[string]string{v1alpha3.DeleteAfterAnnotation: deleteAfter}))
		if i%sweepPageSize == 0 {
			paged.pages = append(paged.pages, nil)
		}
		paged.pages[len(paged.pages)-1] = append(paged.pages[len(paged.pages)-1], name)
	}
	return objects, paged
}

// list serves the page the request's continue token names, as it stands now.
func (p *pagedRecords) list(
	ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption,
) error {
	listOpts := &client.ListOptions{}
	listOpts.ApplyOptions(opts)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, listCall{limit: listOpts.Limit, token: listOpts.Continue})
	if p.failOn != "" && listOpts.Continue == p.failOn {
		p.failOn = ""
		return apierrors.NewResourceExpired("the continue token expired")
	}
	page := 0
	if listOpts.Continue != "" {
		if _, err := fmt.Sscanf(listOpts.Continue, "page-%d", &page); err != nil {
			return err
		}
		page--
	}
	all := &v1alpha3.CommitWindowList{}
	if err := c.List(ctx, all); err != nil {
		return err
	}
	byName := map[string]v1alpha3.CommitWindow{}
	for _, window := range all.Items {
		byName[window.Name] = window
	}
	out := list.(*v1alpha3.CommitWindowList)
	out.Items = nil
	for _, name := range p.pages[page] {
		if window, ok := byName[name]; ok {
			out.Items = append(out.Items, window)
		}
	}
	out.Continue = ""
	if page+1 < len(p.pages) {
		out.Continue = fmt.Sprintf("page-%d", page+2)
	}
	return nil
}

func (p *pagedRecords) requests() []listCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]listCall(nil), p.calls...)
}

// The sweep reads the records a page at a time, each request sending the continue token the page
// before it returned, so its memory is bounded by a page; the pass ends after the last page.
func TestSweep_ReadsAPageAtATime(t *testing.T) {
	objects, paged := storedRecords(2*sweepPageSize+1, "2026-11-01T00:00:00Z")
	w, c, clock := newTestWriter(t, interceptor.Funcs{List: paged.list}, objects...)

	require.NoError(t, sweepPass(w))
	assert.Equal(t, []listCall{
		{limit: sweepPageSize, token: ""},
		{limit: sweepPageSize, token: "page-2"},
		{limit: sweepPageSize, token: "page-3"},
	}, paged.requests(), "each page is asked for with the token of the page before it")
	assert.False(t, w.sweep.running, "the pass ends after its last page")
	assert.Equal(t, clock.Now().Add(DefaultSweepInterval), w.sweep.nextPass)
	left := &v1alpha3.CommitWindowList{}
	require.NoError(t, c.List(context.Background(), left))
	assert.Empty(t, left.Items, "every expired record on every page is deleted")
}

// A list that fails, as one with a continue token that expired does, ends the pass: the next pass
// starts from the first page, SweepInterval later.
func TestSweep_AFailedListStartsThePassOver(t *testing.T) {
	objects, paged := storedRecords(2*sweepPageSize, "2026-12-03T00:00:00Z")
	paged.failOn = "page-2"
	w, _, clock := newTestWriter(t, interceptor.Funcs{List: paged.list}, objects...)
	ctx := context.Background()

	require.True(t, w.sweepDue(), "the first pass starts at once")
	require.NoError(t, w.sweepPage(ctx))
	require.True(t, w.sweep.running)
	require.Error(t, w.sweepPage(ctx))
	assert.False(t, w.sweep.running, "a failed list ends the pass")
	assert.False(t, w.sweepDue(), "the next pass waits for its interval")

	clock.advance(DefaultSweepInterval)
	require.True(t, w.sweepDue())
	require.NoError(t, sweepPass(w))
	assert.Equal(t, []string{"", "page-2", "", "page-2"}, tokens(paged.requests()),
		"the next pass starts from the first page")
}

func tokens(calls []listCall) []string {
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.token
	}
	return out
}

// A pass of many pages never holds up a record: the loop writes what fell due between one page and
// the next.
func TestWriter_WritesBetweenSweepPages(t *testing.T) {
	objects, paged := storedRecords(2*sweepPageSize+1, "2026-12-03T00:00:00Z")
	var mu sync.Mutex
	var calls []string
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			mu.Lock()
			calls = append(calls, "list")
			mu.Unlock()
			return paged.list(ctx, c, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			mu.Lock()
			calls = append(calls, "create "+obj.GetName())
			mu.Unlock()
			return c.Create(ctx, obj, opts...)
		},
	}, objects...)
	ctx := context.Background()
	name := testTarget + "-live1"

	w.turn(ctx)
	require.True(t, w.sweep.running, "the pass has more pages")
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.turn(ctx)
	next := w.turn(ctx)

	assert.Equal(t, []string{"list", "create " + name, "list", "list"}, calls,
		"the record is written before the pass's next page")
	assert.False(t, w.sweep.running)
	assert.Equal(
		t,
		clock.Now().Add(DefaultSweepInterval),
		next,
		"with nothing left to write, the loop waits for the next pass",
	)
	assert.Empty(t, get(t, c, name).Status.Outcome)
}
