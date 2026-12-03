// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

const (
	testNamespace = "shop"
	testTarget    = "shop-apps"
)

// testClock is a clock the test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	return scheme
}

func gitTarget() *v1alpha3.GitTarget {
	return &v1alpha3.GitTarget{ObjectMeta: metav1.ObjectMeta{
		Name: testTarget, Namespace: testNamespace, UID: types.UID("target-uid"),
	}}
}

// newTestWriter is a Writer over a fake API server holding the GitTarget, on a clock the test moves.
func newTestWriter(
	t *testing.T,
	funcs interceptor.Funcs,
	objects ...client.Object,
) (*Writer, client.Client, *testClock) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha3.CommitWindow{}).
		WithObjects(append([]client.Object{gitTarget()}, objects...)...).
		WithInterceptorFuncs(funcs).
		Build()
	w := NewWriter(c, c, logr.Discard())
	clock := &testClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	w.now = clock.Now
	return w, c, clock
}

func initMetrics(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	return reader
}

func writes(t *testing.T, reader *sdkmetric.ManualReader, outcome string) int64 {
	t.Helper()
	value, _ := telemetry.CollectInt64Sum(reader, "gitopsreverser_commit_window_record_writes_total",
		map[string]string{"outcome": outcome})
	return value
}

// configMapWrite is a write of ConfigMap name, linked to the request auditID.
func configMapWrite(name, auditID string) *git.WindowWriteRecord {
	return &git.WindowWriteRecord{
		Key:       git.WindowObjectKey{Resource: "configmaps", Namespace: testNamespace, Name: name},
		Version:   "v1",
		UID:       "uid-" + name,
		Operation: "UPDATE",
		Path:      testNamespace + "/configmaps/" + name + ".yaml",
		Requests: []git.ObservedRequest{{
			AuditID: auditID, Match: git.MatchUIDVersion, ResourceVersion: "1", UID: "uid-" + name,
		}},
	}
}

func update(kind git.WindowUpdateKind, name string, at time.Time) git.WindowUpdate {
	return git.WindowUpdate{Kind: kind, Name: name, ID: windowID(name), Namespace: testNamespace,
		GitTarget: testTarget, GitTargetUID: string(gitTarget().UID), At: at}
}

// windowID is the ID the tests give the window name.
func windowID(name string) string { return "id-" + name }

// open reports whether the writer holds a record under key, whatever its window's ID.
func (w *Writer) open(key types.NamespacedName) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.records[key]
	return ok
}

// condition is the status and reason of window's condition conditionType.
func condition(window *v1alpha3.CommitWindow, conditionType string) (metav1.ConditionStatus, string) {
	for _, c := range window.Status.Conditions {
		if c.Type == conditionType {
			return c.Status, c.Reason
		}
	}
	return "", ""
}

func opened(name string, at time.Time, write *git.WindowWriteRecord) git.WindowUpdate {
	u := update(git.WindowOpened, name, at)
	u.Branch, u.Author, u.Attribution = "main", "jane", git.AttributionResolved
	u.Write = write
	u.Timers = &git.WindowTimersRecord{
		Idle: 5 * time.Second, IdleSource: v1alpha3.CommitWindowTimerSourceGitTarget,
		Max: time.Minute, MaxSource: v1alpha3.CommitWindowTimerSourceDefault, ClosesAt: at.Add(5 * time.Second),
	}
	return u
}

func wrote(name string, at time.Time, write *git.WindowWriteRecord) git.WindowUpdate {
	u := update(git.WindowWrite, name, at)
	u.Write = write
	return u
}

func closed(name string, at time.Time) git.WindowUpdate {
	u := update(git.WindowClosed, name, at)
	u.CloseReason = v1alpha3.CommitWindowCloseIdleTimeout
	return u
}

func ended(name string, at time.Time, outcome v1alpha3.CommitWindowOutcome) git.WindowUpdate {
	u := update(git.WindowEnded, name, at)
	u.Outcome = outcome
	if outcome == v1alpha3.CommitWindowOutcomeCommitted {
		u.Commit = "9f3c2d1"
		u.Retained = map[git.WindowObjectKey]string{
			{Resource: "configmaps", Namespace: testNamespace, Name: "web"}: "2",
		}
	}
	return u
}

func get(t *testing.T, c client.Client, name string) *v1alpha3.CommitWindow {
	t.Helper()
	window := &v1alpha3.CommitWindow{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: name}, window))
	return window
}

// A window's updates become its record: the latest state, written once for a burst, with exact
// counts, the request that attached, the close and the outcome; the record is owned by its GitTarget
// and stamped with its delete-after time.
func TestWriter_RecordsAWindowFromOpenToOutcome(t *testing.T) {
	reader := initMetrics(t)
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	ctx := context.Background()
	name := testTarget + "-7k2xq"
	start := clock.Now()

	w.RecordWindow(opened(name, start, configMapWrite("web", "a1")))
	w.RecordWindow(wrote(name, start, configMapWrite("web", "a2")))
	w.RecordWindow(wrote(name, start, configMapWrite("web-config", "a2")))
	attach := update(git.WindowAttached, name, start)
	attach.Request = &git.WindowRequestRecord{Namespace: testNamespace, Name: "save-web", UID: "cr-uid"}
	attach.Timers = &git.WindowTimersRecord{NoIdle: true, IdleSource: v1alpha3.CommitWindowTimerSourceCommitRequest,
		Max: 2 * time.Second, MaxSource: v1alpha3.CommitWindowTimerSourceCommitRequest}
	w.RecordWindow(attach)
	w.writeDue(ctx)
	assert.Equal(t, int64(1), writes(t, reader, outcomeWritten), "a burst is one write")

	window := get(t, c, name)
	require.Len(t, window.OwnerReferences, 1)
	assert.Equal(t, types.UID("target-uid"), window.OwnerReferences[0].UID)
	assert.Equal(t, "GitTarget", window.OwnerReferences[0].Kind)
	assert.Equal(t, testTarget, window.Spec.GitTargetRef.Name)
	status := window.Status
	assert.Equal(t, "main", status.Branch)
	assert.Equal(
		t,
		v1alpha3.CommitWindowAuthor{Username: "jane", Attribution: v1alpha3.CommitWindowAttributionResolved},
		*status.Author,
	)
	assert.Equal(t, "a1", status.OpenedBy.AuditID)
	assert.Equal(t, int32(3), status.WriteCount)
	assert.Equal(t, int32(2), status.ObjectCount)
	assert.Equal(t, int32(2), status.RequestCount)
	require.Len(t, status.Objects, 2)
	assert.Equal(t, "web", status.Objects[0].Name)
	assert.Len(t, status.Objects[0].Requests, 2)
	assert.Equal(t, v1alpha3.CommitWindowRequestStrengthStrong, status.Objects[0].Requests[0].Strength)
	assert.Equal(t, v1alpha3.CommitWindowOperationUpdate, status.Objects[0].Operation)
	assert.Equal(t, "save-web", status.CommitRequest.Name)
	assert.Nil(t, status.Timers.IdleTimeout.Value, "a request that sets no idleTimeout has no idle close")
	assert.Equal(t, v1alpha3.CommitWindowTimerSourceCommitRequest, status.Timers.MaxDuration.Source)
	assert.Empty(t, status.Outcome)
	assert.NotContains(t, window.Annotations, v1alpha3.DeleteAfterAnnotation, "an open window is never stamped")
	assert.Equal(t, windowID(name), window.Annotations[v1alpha3.CommitWindowIDAnnotation],
		"the record carries its window's ID")
	ready, reason := condition(window, conditionReady)
	assert.Equal(t, metav1.ConditionUnknown, ready)
	assert.Equal(t, v1alpha3.CommitWindowReasonCollecting, reason)
	reconciling, _ := condition(window, conditionReconciling)
	assert.Equal(t, metav1.ConditionTrue, reconciling)

	clock.advance(3 * time.Second)
	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeCommitted))
	w.writeDue(ctx)

	window = get(t, c, name)
	assert.Equal(t, v1alpha3.CommitWindowCloseIdleTimeout, window.Status.CloseReason)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, window.Status.Outcome)
	assert.Equal(t, "9f3c2d1", window.Status.Commit)
	assert.NotNil(t, window.Status.PushedAt)
	assert.Equal(t, "2", window.Status.Objects[0].RetainedVersion)
	ready, reason = condition(window, conditionReady)
	assert.Equal(t, metav1.ConditionTrue, ready)
	assert.Equal(t, "Committed", reason)
	reconciling, _ = condition(window, conditionReconciling)
	assert.Equal(t, metav1.ConditionFalse, reconciling)
	stalled, _ := condition(window, conditionStalled)
	assert.Equal(t, metav1.ConditionFalse, stalled)
	assert.Equal(t, window.Generation, window.Status.ObservedGeneration)
	assert.Equal(t, clock.Now().Add(DefaultTTL).Format(time.RFC3339),
		window.Annotations[v1alpha3.DeleteAfterAnnotation])
	assert.False(t, w.open(client.ObjectKeyFromObject(window)), "a record written to its end is let go")
}

// A window of a keyed change records its key in status.changeKey and in the label a client selects the
// windows of its key with; a keyless window has neither.
func TestWriter_RecordsTheChangeKey(t *testing.T) {
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	keyed, keyless := testTarget+"-keyed", testTarget+"-plain"
	u := opened(keyed, clock.Now(), configMapWrite("web", "chg-edit-1.1"))
	u.ChangeKey = "edit-1"
	w.RecordWindow(u)
	w.RecordWindow(opened(keyless, clock.Now(), configMapWrite("db", "a1")))
	w.writeDue(context.Background())

	window := get(t, c, keyed)
	assert.Equal(t, "edit-1", window.Status.ChangeKey)
	assert.Equal(t, "edit-1", window.Labels[v1alpha3.CommitWindowChangeKeyLabel])
	window = get(t, c, keyless)
	assert.Empty(t, window.Status.ChangeKey)
	assert.NotContains(t, window.Labels, v1alpha3.CommitWindowChangeKeyLabel)
}

// A window without a key takes the key of its first keyed write. A record written before that gains the
// key in status.changeKey and in the label, so a client that selects its change's records by the label
// finds the window its change landed in. A window named before its record was first written is created
// with both.
func TestWriter_ARecordFollowsTheKeyItsWindowTakes(t *testing.T) {
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	ctx := context.Background()
	name, early := testTarget+"-named", testTarget+"-early"

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)
	window := get(t, c, name)
	require.Empty(t, window.Status.ChangeKey, "precondition: written while keyless")
	require.NotContains(t, window.Labels, v1alpha3.CommitWindowChangeKeyLabel)

	clock.advance(time.Second)
	named := wrote(name, clock.Now(), configMapWrite("web-config", "chg-edit-1.1"))
	named.ChangeKey = "edit-1"
	w.RecordWindow(named)
	w.writeDue(ctx)
	window = get(t, c, name)
	assert.Equal(t, "edit-1", window.Status.ChangeKey)
	assert.Equal(t, "edit-1", window.Labels[v1alpha3.CommitWindowChangeKeyLabel])
	assert.Equal(t, int32(2), window.Status.WriteCount, "the naming write is recorded as a write")

	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeCommitted))
	w.writeDue(ctx)
	window = get(t, c, name)
	assert.Equal(t, "edit-1", window.Labels[v1alpha3.CommitWindowChangeKeyLabel], "the label stays to the end")
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, window.Status.Outcome)

	w.RecordWindow(opened(early, clock.Now(), configMapWrite("db", "a1")))
	namedEarly := wrote(early, clock.Now(), configMapWrite("db", "chg-edit-2.1"))
	namedEarly.ChangeKey = "edit-2"
	w.RecordWindow(namedEarly)
	w.writeDue(ctx)
	window = get(t, c, early)
	assert.Equal(t, "edit-2", window.Status.ChangeKey)
	assert.Equal(t, "edit-2", window.Labels[v1alpha3.CommitWindowChangeKeyLabel])
}

// An open window is written at most once a second; its close is written at once.
func TestWriter_AnOpenWindowIsWrittenAtMostOnceASecond(t *testing.T) {
	reader := initMetrics(t)
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	ctx := context.Background()
	name := testTarget + "-pace1"

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)
	require.Equal(t, int64(1), writes(t, reader, outcomeWritten))

	w.RecordWindow(wrote(name, clock.Now(), configMapWrite("web", "a2")))
	next := w.writeDue(ctx)
	assert.Equal(t, int64(1), writes(t, reader, outcomeWritten), "within the second, nothing more is written")
	assert.Equal(t, clock.Now().Add(DefaultStatusInterval), next, "the writer wakes when the write is due")

	clock.advance(DefaultStatusInterval)
	w.writeDue(ctx)
	assert.Equal(t, int64(2), writes(t, reader, outcomeWritten))
	assert.Equal(t, int32(2), get(t, c, name).Status.WriteCount)

	w.RecordWindow(wrote(name, clock.Now(), configMapWrite("web", "a3")))
	w.RecordWindow(closed(name, clock.Now()))
	w.writeDue(ctx)
	assert.Equal(t, int64(3), writes(t, reader, outcomeWritten), "the close is written at once")
	assert.NotNil(t, get(t, c, name).Status.ClosedAt)
}

// A window that ended is held until its record is written, and a failed write is tried again with
// backoff.
func TestWriter_AnEndedWindowIsHeldUntilWritten(t *testing.T) {
	reader := initMetrics(t)
	var fail atomic.Bool
	fail.Store(true)
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if fail.Load() {
				return errors.New("the API server is away")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	name := testTarget + "-held1"

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeNoChange))
	next := w.writeDue(ctx)
	assert.Equal(t, int64(1), writes(t, reader, outcomeRetried))
	assert.Equal(t, clock.Now().Add(retryBase), next)
	assert.True(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))

	w.writeDue(ctx)
	assert.Equal(t, int64(1), writes(t, reader, outcomeRetried), "not tried again before its backoff")

	clock.advance(retryBase)
	fail.Store(false)
	w.writeDue(ctx)
	window := get(t, c, name)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeNoChange, window.Status.Outcome)
	assert.Contains(t, window.Annotations, v1alpha3.DeleteAfterAnnotation,
		"a window that ended before it was first written is stamped on creation")
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
}

func TestBackoff_DoublesToItsLimit(t *testing.T) {
	assert.Equal(t, retryBase, backoff(1))
	assert.Equal(t, 2*retryBase, backoff(2))
	assert.Equal(t, retryMax, backoff(30))
}

// Over its limit, the writer gives up the oldest window that ended first, counts it, and drops any
// later update of it.
func TestWriter_OverItsLimitTheOldestEndedWindowIsGivenUp(t *testing.T) {
	reader := initMetrics(t)
	w, _, clock := newTestWriter(t, interceptor.Funcs{})
	w.MaxUnwritten = 2
	now := clock.Now()

	w.RecordWindow(opened("w-open1", now, configMapWrite("a", "1")))
	w.RecordWindow(opened("w-ended", now, configMapWrite("b", "2")))
	w.RecordWindow(ended("w-ended", now, v1alpha3.CommitWindowOutcomeNoChange))
	w.RecordWindow(opened("w-open2", now, configMapWrite("c", "3")))

	assert.Equal(t, int64(1), writes(t, reader, outcomeGivenUp))
	key := func(name string) types.NamespacedName {
		return types.NamespacedName{Namespace: testNamespace, Name: name}
	}
	assert.False(t, w.open(key("w-ended")), "the window that ended goes first, though not the oldest")
	assert.True(t, w.open(key("w-open1")))
	assert.True(t, w.open(key("w-open2")))

	w.RecordWindow(opened("w-open3", now, configMapWrite("d", "4")))
	assert.Equal(t, int64(2), writes(t, reader, outcomeGivenUp))
	assert.False(t, w.open(key("w-open1")), "with none ended, the oldest goes")

	w.RecordWindow(closed("w-open1", now))
	assert.False(t, w.open(key("w-open1")), "a given-up window's later updates are dropped")
}

// A window of a GitTarget that is gone is let go without a record.
func TestWriter_AWindowOfAGoneGitTargetIsLetGo(t *testing.T) {
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	ctx := context.Background()
	require.NoError(t, c.Delete(ctx, gitTarget()))
	name := testTarget + "-gone1"

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
}

// A record whose name another window's record holds is given up, never written over it.
func TestWriter_ANameAnotherWindowHoldsIsGivenUp(t *testing.T) {
	reader := initMetrics(t)
	// The other record opened in the same second, so nothing but the window's ID tells them apart.
	sameSecond := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	name := testTarget + "-taken"
	w, c, clock := newTestWriter(t, interceptor.Funcs{}, &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace,
			Annotations: map[string]string{v1alpha3.CommitWindowIDAnnotation: "another-window"}},
		Status: v1alpha3.CommitWindowStatus{OpenedAt: &sameSecond, Commit: "keep",
			Outcome: v1alpha3.CommitWindowOutcomeCommitted},
	})

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(context.Background())
	assert.Equal(t, int64(1), writes(t, reader, outcomeGivenUp))
	kept := get(t, c, name).Status
	assert.Equal(t, "keep", kept.Commit)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, kept.Outcome)
}

// A record that carries no window ID is never taken for this window's either.
func TestWriter_ARecordWithoutAnIDIsNotAdopted(t *testing.T) {
	name := testTarget + "-noid1"
	w, c, clock := newTestWriter(t, interceptor.Funcs{}, &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Status:     v1alpha3.CommitWindowStatus{Commit: "keep"},
	})
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(context.Background())
	assert.Equal(t, "keep", get(t, c, name).Status.Commit)
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
}

// Two windows that draw one name in the same process never share a record: the second's updates are
// dropped, and the first's record is written as its own.
func TestWriter_TwoWindowsOfOneNameNeverMerge(t *testing.T) {
	reader := initMetrics(t)
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	name := testTarget + "-twins"
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))

	twin := opened(name, clock.Now(), configMapWrite("other", "b1"))
	twin.ID = "id-the-twin"
	w.RecordWindow(twin)
	twinWrite := wrote(name, clock.Now(), configMapWrite("other", "b2"))
	twinWrite.ID = twin.ID
	w.RecordWindow(twinWrite)
	twinEnd := ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeDropped)
	twinEnd.ID = twin.ID
	w.RecordWindow(twinEnd)

	w.writeDue(context.Background())
	assert.Equal(t, int64(1), writes(t, reader, outcomeGivenUp))
	window := get(t, c, name)
	assert.Equal(t, windowID(name), window.Annotations[v1alpha3.CommitWindowIDAnnotation])
	assert.Equal(t, int32(1), window.Status.WriteCount)
	assert.Empty(t, window.Status.Outcome, "the twin's outcome is not this window's")
	require.Len(t, window.Status.Objects, 1)
	assert.Equal(t, "web", window.Status.Objects[0].Name)
}

// A window that ended has its delete-after time stamped before its outcome is written: when the
// outcome's write fails, the record is left without one, and the next write finishes it.
func TestWriter_TheDeleteAfterTimeIsStampedBeforeTheOutcome(t *testing.T) {
	var failStatus atomic.Bool
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if failStatus.Load() {
				return errors.New("the API server is away")
			}
			return c.Status().Update(ctx, obj)
		},
	})
	ctx := context.Background()
	name := testTarget + "-order"
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)

	failStatus.Store(true)
	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeCommitted))
	w.writeDue(ctx)
	window := get(t, c, name)
	assert.Empty(t, window.Status.Outcome, "the outcome's write failed")
	assert.Contains(t, window.Annotations, v1alpha3.DeleteAfterAnnotation, "the stamp went first")

	failStatus.Store(false)
	clock.advance(retryBase)
	w.writeDue(ctx)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, get(t, c, name).Status.Outcome)
}

// interruptOutside marks the record name Interrupted as another process would: an earlier leader
// whose sweep still ran.
func interruptOutside(ctx context.Context, c client.Client, name string) error {
	window := &v1alpha3.CommitWindow{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, window); err != nil {
		return err
	}
	window.Status.Outcome = v1alpha3.CommitWindowOutcomeInterrupted
	window.Status.Message = interruptedMessage
	setConditions(&window.Status, time.Now())
	return c.Status().Update(ctx, window)
}

// assertInterrupted asserts the record name holds the outcome Interrupted, and terminal conditions.
func assertInterrupted(t *testing.T, c client.Client, name string) {
	t.Helper()
	window := get(t, c, name)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeInterrupted, window.Status.Outcome)
	ready, _ := condition(window, conditionReady)
	stalled, _ := condition(window, conditionStalled)
	assert.Equal(t, metav1.ConditionFalse, ready)
	assert.Equal(t, metav1.ConditionTrue, stalled)
}

// A status write in flight when another process marks the record Interrupted conflicts, and never
// writes its older state over the outcome: the conditions stay terminal, and the record is given up.
func TestWriter_AnInFlightWriteNeverUndoesAnInterruptedRecord(t *testing.T) {
	reader := initMetrics(t)
	ctx := context.Background()
	name := testTarget + "-evicted"
	var armed atomic.Bool
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if armed.CompareAndSwap(true, false) {
				if err := interruptOutside(ctx, c, obj.GetName()); err != nil {
					return err
				}
			}
			return c.Status().Update(ctx, obj)
		},
	})
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)

	clock.advance(w.StatusInterval)
	w.RecordWindow(wrote(name, clock.Now(), configMapWrite("api", "a2")))
	armed.Store(true)
	w.writeDue(ctx)

	assertInterrupted(t, c, name)
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
	assert.Equal(t, int64(1), writes(t, reader, outcomeGivenUp))
}

// A delete-after stamp in flight when another process marks the record Interrupted conflicts; the
// record it reads again is final, so the outcome the writer held never reaches it.
func TestWriter_AStampThatConflictsNeverUndoesAnInterruptedRecord(t *testing.T) {
	ctx := context.Background()
	name := testTarget + "-stamped"
	var armed atomic.Bool
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			if armed.CompareAndSwap(true, false) {
				if err := interruptOutside(ctx, c, obj.GetName()); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)

	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeCommitted))
	armed.Store(true)
	w.writeDue(ctx)

	assertInterrupted(t, c, name)
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
}

// A window given up while its write is in flight is written as it stood; the loop's next sweep pass
// then finds the record without an outcome, no longer held, and marks it Interrupted. The write and
// the mark never race: one goroutine makes both, one after the other.
func TestWriter_AWindowGivenUpMidWriteIsInterruptedByTheNextPass(t *testing.T) {
	ctx := context.Background()
	name := testTarget + "-given-up"
	var (
		w     *Writer
		clock *testClock
		armed atomic.Bool
	)
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if armed.CompareAndSwap(true, false) {
				// While this write is in flight: over the limit, the window is given up.
				w.MaxUnwritten = 1
				w.RecordWindow(opened(testTarget+"-newer", clock.Now(), configMapWrite("db", "b1")))
			}
			return c.Status().Update(ctx, obj)
		},
	})
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)

	clock.advance(w.StatusInterval)
	w.RecordWindow(wrote(name, clock.Now(), configMapWrite("api", "a2")))
	armed.Store(true)
	w.writeDue(ctx)
	require.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}))
	window := get(t, c, name)
	require.Empty(t, window.Status.Outcome)
	assert.Equal(t, int32(2), window.Status.WriteCount, "the write in flight landed")

	require.NoError(t, sweepPass(w))
	assertInterrupted(t, c, name)
}

// A GitTarget deleted and recreated under the same name while a record waits to be created again
// never owns it: the window's GitTarget is gone, and so is its record.
func TestWriter_ARecreatedGitTargetNeverOwnsAnEarlierWindow(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, record := obj.(*v1alpha3.CommitWindow); record && fail.Load() {
				return errors.New("the API server is away")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	name := testTarget + "-recreated"
	key := types.NamespacedName{Namespace: testNamespace, Name: name}
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)
	require.True(t, w.open(key), "held for a retry")

	require.NoError(t, c.Delete(ctx, gitTarget()))
	recreated := gitTarget()
	recreated.UID = "recreated-uid"
	require.NoError(t, c.Create(ctx, recreated))
	fail.Store(false)
	clock.advance(retryBase)
	w.writeDue(ctx)

	assert.False(t, w.open(key), "the window's GitTarget is gone")
	err := c.Get(ctx, key, &v1alpha3.CommitWindow{})
	assert.True(t, apierrors.IsNotFound(err), "the recreated GitTarget owns no record of the window")
}

// The loop Start runs writes the records and sweeps between them: a window recorded while it runs is
// written to its outcome, and a record an earlier process left without one is marked Interrupted.
func TestWriter_StartWritesAndSweeps(t *testing.T) {
	w, c, clock := newTestWriter(t, interceptor.Funcs{}, storedWindow("orphaned", "", nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()

	name := testTarget + "-live1"
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeNoChange))
	outcome := func(name string) v1alpha3.CommitWindowOutcome {
		window := &v1alpha3.CommitWindow{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, window); err != nil {
			return ""
		}
		return window.Status.Outcome
	}
	assert.Eventually(t, func() bool {
		return outcome(name) == v1alpha3.CommitWindowOutcomeNoChange &&
			outcome("orphaned") == v1alpha3.CommitWindowOutcomeInterrupted
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

// An outcome whose write landed with its answer lost is tried again. By then somebody removed the
// delete-after time to keep the record: the retry finds its own outcome, is done, and leaves the
// record as it is.
func TestWriter_ARetryOfALandedOutcomeKeepsARecordSomebodyKept(t *testing.T) {
	ctx := context.Background()
	name := testTarget + "-kept"
	var armed atomic.Bool
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if err := c.Status().Update(ctx, obj); err != nil || !armed.CompareAndSwap(true, false) {
				return err
			}
			// The outcome landed. Somebody keeps the record, and the answer is lost.
			kept := &v1alpha3.CommitWindow{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), kept); err != nil {
				return err
			}
			delete(kept.Annotations, v1alpha3.DeleteAfterAnnotation)
			if err := c.Update(ctx, kept); err != nil {
				return err
			}
			return errors.New("connection reset by peer")
		},
	})
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(ctx)

	w.RecordWindow(closed(name, clock.Now()))
	w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeCommitted))
	armed.Store(true)
	w.writeDue(ctx)
	require.True(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}), "held for a retry")

	clock.advance(retryBase)
	w.writeDue(ctx)
	window := get(t, c, name)
	assert.Equal(t, v1alpha3.CommitWindowOutcomeCommitted, window.Status.Outcome)
	assert.NotContains(t, window.Annotations, v1alpha3.DeleteAfterAnnotation, "the record somebody kept stays kept")
	assert.False(t, w.open(types.NamespacedName{Namespace: testNamespace, Name: name}), "the retry is done")
}

// RecordWindow never waits for the API server: a create that hangs holds up the writer, never the
// caller.
func TestWriter_ASlowAPIServerNeverBlocksTheCaller(t *testing.T) {
	release := make(chan struct{})
	w, _, clock := newTestWriter(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer close(release)
	w.SweepInterval = time.Hour
	go func() { _ = w.Start(ctx) }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			name := testTarget + "-slow" + string(rune('a'+i%26))
			w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
			w.RecordWindow(ended(name, clock.Now(), v1alpha3.CommitWindowOutcomeNoChange))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RecordWindow blocked behind a hanging API server")
	}
}

// The size guard cuts the requests, then the objects, until the record fits; the counts stay exact.
func TestFitStatus_CutsListsAndKeepsCounts(t *testing.T) {
	r := newRecord(opened("big", time.Now(), nil), 1)
	long := strings.Repeat("x", 200)
	for i := range 3000 {
		write := configMapWrite("object-"+strings.Repeat("o", 40)+string(rune('a'+i%26))+itoa(i), long+itoa(i))
		for j := range 3 {
			write.Requests = append(write.Requests, git.ObservedRequest{AuditID: long + itoa(i) + "-" + itoa(j)})
		}
		r.apply(wrote("big", time.Now(), write))
	}
	status := r.snapshot()
	fitStatus(&status)
	assert.LessOrEqual(t, statusSize(&status), maxStatusBytes)
	require.NotNil(t, status.Truncated)
	assert.True(t, status.Truncated.Requests)
	assert.True(t, status.Truncated.Objects)
	assert.Equal(t, int32(3000), status.ObjectCount, "the count stays exact")
	assert.Equal(t, int32(12000), status.RequestCount)
	assert.Equal(t, int32(3000), status.WriteCount)
	assert.Less(t, len(status.Objects), 3000)

	small := newRecord(opened("small", time.Now(), configMapWrite("web", "a1")), 2)
	small.apply(wrote("small", time.Now(), configMapWrite("web", "a1")))
	fitted := small.snapshot()
	fitStatus(&fitted)
	assert.Nil(t, fitted.Truncated, "a record that fits is not cut")
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// A shared window's record names its co-authors, in the order they joined, and who made each request;
// a window of one person names neither, since its author made every request.
func TestWriter_RecordsWhoWroteInASharedWindow(t *testing.T) {
	by := func(write *git.WindowWriteRecord, user string) *git.WindowWriteRecord {
		write.Requests[0].Username = user
		return write
	}
	for _, shared := range []bool{true, false} {
		w, c, clock := newTestWriter(t, interceptor.Funcs{})
		name := testTarget + "-shared"
		if !shared {
			name = testTarget + "-alone"
		}
		start := clock.Now()
		open := opened(name, start, by(configMapWrite("web", "a1"), "jane"))
		open.Shared = shared
		w.RecordWindow(open)
		if shared {
			joined := wrote(name, start, by(configMapWrite("web", "a2"), "bob"))
			joined.CoAuthor = "bob"
			w.RecordWindow(joined)
			w.RecordWindow(wrote(name, start, by(configMapWrite("api", "a3"), "bob")))
		} else {
			w.RecordWindow(wrote(name, start, by(configMapWrite("web", "a2"), "jane")))
		}
		w.writeDue(context.Background())

		status := get(t, c, name).Status
		var users []string
		for _, object := range status.Objects {
			for _, request := range object.Requests {
				users = append(users, request.Username)
			}
		}
		if shared {
			assert.Equal(t, []v1alpha3.CommitWindowAuthor{
				{Username: "bob", Attribution: v1alpha3.CommitWindowAttributionResolved},
			}, status.CoAuthors)
			assert.Equal(t, []string{"jane", "bob", "bob"}, users)
		} else {
			assert.Empty(t, status.CoAuthors)
			assert.Equal(t, []string{"", ""}, users)
		}
		assert.Equal(t, "jane", status.Author.Username)
	}
}
