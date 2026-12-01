// SPDX-License-Identifier: Apache-2.0

package commitwindow

import (
	"context"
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
	return &v1alpha3.CommitWindow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Annotations: annotations},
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
