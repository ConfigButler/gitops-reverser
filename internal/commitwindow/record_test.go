// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// The record spells the worker's values the way the CRD's enums do.
func TestRecordSpellings(t *testing.T) {
	assert.Equal(t, v1alpha3.CommitWindowAttributionResolved, attribution(git.AttributionResolved))
	assert.Equal(t, v1alpha3.CommitWindowAttributionUnresolved, attribution(git.AttributionUnresolved))
	assert.Equal(t, v1alpha3.CommitWindowAttributionNotAttempted, attribution(git.AttributionNotAttempted))
	assert.Equal(t, v1alpha3.CommitWindowAttributionUnresolved, attribution("garbled"))

	assert.Equal(t, v1alpha3.CommitWindowRequestStrengthStrong, strength(git.StrengthStrong))
	assert.Equal(t, v1alpha3.CommitWindowRequestStrengthWeak, strength(git.StrengthWeak))
	assert.Equal(t, v1alpha3.CommitWindowRequestStrengthNone, strength(git.StrengthNone))
	assert.Equal(t, v1alpha3.CommitWindowRequestStrengthWeak, strength("unknown"))

	assert.Equal(t, v1alpha3.CommitWindowOperationCreate, operation("CREATE"))
	assert.Equal(t, v1alpha3.CommitWindowOperationUpdate, operation("update"))
	assert.Equal(t, v1alpha3.CommitWindowOperationDelete, operation("DELETE"))
	assert.Empty(t, operation("PATCH"))

	assert.Empty(t, firstAuditID([]git.ObservedRequest{{Match: git.MatchAbsent}}))
	assert.Equal(t, "b", firstAuditID([]git.ObservedRequest{{}, {AuditID: "b"}}))
}

func TestWriter_RunsOnTheLeaderOnly(t *testing.T) {
	w, _, _ := newTestWriter(t, interceptor.Funcs{})
	assert.True(t, w.NeedLeaderElection())
}

// A status write that loses a race reads the record again and writes over the fresh version.
func TestWriter_AConflictedStatusWriteReadsAgain(t *testing.T) {
	var conflicts atomic.Int32
	w, c, clock := newTestWriter(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, obj client.Object,
			_ ...client.SubResourceUpdateOption) error {
			if conflicts.Add(1) == 1 {
				return apierrors.NewConflict(schema.GroupResource{Resource: "commitwindows"}, obj.GetName(), nil)
			}
			return c.Status().Update(ctx, obj)
		},
	})
	name := testTarget + "-race1"
	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(context.Background())

	assert.Equal(t, int32(2), conflicts.Load())
	assert.Equal(t, int32(1), get(t, c, name).Status.WriteCount)
}

// A create whose earlier attempt landed adopts the record it finds: it carries the window's ID.
func TestWriter_AnEarlierCreateOfTheSameWindowIsAdopted(t *testing.T) {
	name := testTarget + "-again"
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	openedAt := metav1.NewTime(clock.Now())
	require.NoError(t, c.Create(context.Background(), &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace,
			Annotations: map[string]string{v1alpha3.CommitWindowIDAnnotation: windowID(name)}},
	}))
	stored := get(t, c, name)
	stored.Status.OpenedAt = &openedAt
	require.NoError(t, c.Status().Update(context.Background(), stored))

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(context.Background())
	assert.Equal(t, int32(1), get(t, c, name).Status.WriteCount)
}

// The conditions follow the record: collecting, waiting for the push, then the outcome; a window that
// ended without success is Stalled, and Ready=False.
func TestSetConditions_FollowTheRecord(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	status := v1alpha3.CommitWindowStatus{}
	read := func(conditionType string) (metav1.ConditionStatus, string) {
		for _, c := range status.Conditions {
			if c.Type == conditionType {
				return c.Status, c.Reason
			}
		}
		return "", ""
	}

	setConditions(&status, at)
	ready, reason := read(conditionReady)
	assert.Equal(t, metav1.ConditionUnknown, ready)
	assert.Equal(t, v1alpha3.CommitWindowReasonCollecting, reason)

	closedAt := metav1.NewTime(at)
	status.ClosedAt = &closedAt
	setConditions(&status, at)
	_, reason = read(conditionReady)
	assert.Equal(t, v1alpha3.CommitWindowReasonWaitingForPush, reason)

	status.Outcome = v1alpha3.CommitWindowOutcomeNoChange
	setConditions(&status, at)
	ready, reason = read(conditionReady)
	assert.Equal(t, metav1.ConditionTrue, ready)
	assert.Equal(t, "NoChange", reason)

	for _, outcome := range []v1alpha3.CommitWindowOutcome{v1alpha3.CommitWindowOutcomeDropped,
		v1alpha3.CommitWindowOutcomeRefused, v1alpha3.CommitWindowOutcomeInterrupted} {
		status.Outcome = outcome
		setConditions(&status, at)
		ready, reason = read(conditionReady)
		assert.Equal(t, metav1.ConditionFalse, ready, string(outcome))
		assert.Equal(t, string(outcome), reason)
		stalled, _ := read(conditionStalled)
		assert.Equal(t, metav1.ConditionTrue, stalled, string(outcome))
		reconciling, _ := read(conditionReconciling)
		assert.Equal(t, metav1.ConditionFalse, reconciling, string(outcome))
	}
	assert.Len(t, status.Conditions, 3, "three conditions, never one per outcome")
}

// A reason of any length fits the record: status.message is cut, on a character boundary.
func TestBoundedMessage_CutsALongReason(t *testing.T) {
	assert.Equal(t, "short", boundedMessage("short"))
	long := strings.Repeat("é", maxMessageBytes)
	cut := boundedMessage(long)
	assert.LessOrEqual(t, len(cut), maxMessageBytes)
	assert.True(t, utf8.ValidString(cut))
	assert.True(t, strings.HasSuffix(cut, "…"))
}

// A client may send its own Audit-ID, so two requests can share one: they are still counted as two,
// told apart by when the API server completed each. One request that changed several objects, a
// delete of a collection, is counted once.
func TestRecord_RequestCountDoesNotTrustTheAuditID(t *testing.T) {
	at := time.Now()
	stamped := func(name, auditID, completed string) *git.WindowWriteRecord {
		write := configMapWrite(name, auditID)
		write.Requests[0].StageTimestamp = completed
		return write
	}
	r := newRecord(opened("shared", at, nil), 1)
	r.apply(opened("shared", at, stamped("web", "chg-demo.1", "2026-12-02T10:00:00.000001Z")))
	r.apply(wrote("shared", at, stamped("db", "chg-demo.1", "2026-12-02T10:00:00.000002Z")))
	assert.Equal(t, int32(2), r.snapshot().RequestCount, "one Audit-ID sent twice is two requests")

	for _, name := range []string{"a", "b", "c"} {
		r.apply(wrote("shared", at, stamped(name, "collection-delete", "2026-12-02T10:00:01.000000Z")))
	}
	assert.Equal(t, int32(3), r.snapshot().RequestCount, "a request that changed three objects is one")
}
