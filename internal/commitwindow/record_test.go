// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
	"sync/atomic"
	"testing"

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

// A create whose earlier attempt landed adopts the record it finds: the same window, opened at the
// same second.
func TestWriter_AnEarlierCreateOfTheSameWindowIsAdopted(t *testing.T) {
	name := testTarget + "-again"
	w, c, clock := newTestWriter(t, interceptor.Funcs{})
	openedAt := metav1.NewTime(clock.Now())
	require.NoError(t, c.Create(context.Background(), &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
	}))
	stored := get(t, c, name)
	stored.Status.OpenedAt = &openedAt
	require.NoError(t, c.Status().Update(context.Background(), stored))

	w.RecordWindow(opened(name, clock.Now(), configMapWrite("web", "a1")))
	w.writeDue(context.Background())
	assert.Equal(t, int32(1), get(t, c, name).Status.WriteCount)
	assert.True(t, sameSecond(nil, nil))
	assert.False(t, sameSecond(&openedAt, nil))
}
