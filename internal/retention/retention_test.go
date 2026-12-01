// SPDX-License-Identifier: Apache-2.0

package retention

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

func annotated(value *string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "shop", UID: "uid-1"}}
	if value != nil {
		cm.Annotations = map[string]string{v1alpha3.DeleteAfterAnnotation: *value}
	}
	return cm
}

func ptr(s string) *string { return &s }

// An object without the annotation, or with one that is not an RFC 3339 time, is kept for good; one
// with a time is kept until that time, and may be deleted from it on.
func TestRead_KeepsWhatItCannotRead(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		value     *string
		kept      bool
		invalid   bool
		remaining time.Duration
	}{
		{name: "no annotation", kept: true},
		{name: "not a time", value: ptr("tomorrow"), kept: true, invalid: true},
		{name: "empty", value: ptr(""), kept: true, invalid: true},
		{name: "in the future", value: ptr("2026-12-01T11:00:00Z"), remaining: time.Hour},
		{name: "exactly now", value: ptr("2026-12-01T10:00:00Z")},
		{name: "in the past", value: ptr("2026-12-01T09:00:00Z"), remaining: -time.Hour},
		// The zero time is a time, long past: it deletes, never keeps.
		{name: "the zero time", value: ptr("0001-01-01T00:00:00Z"), remaining: time.Time{}.Sub(now)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := annotated(tt.value)
			expiry := Read(obj)
			assert.Equal(t, tt.kept, expiry.Kept())
			assert.Equal(t, tt.invalid, expiry.Invalid())
			assert.Equal(t, tt.value != nil, Stamped(obj), "a value of any kind is a stamp")
			if !tt.kept {
				assert.Equal(t, tt.remaining, expiry.Remaining(now))
				assert.Equal(t, *tt.value, expiry.Value)
			}
		})
	}
}

// The stamp is the time the object was done plus the TTL, in UTC, and reads back as that time.
func TestStamp_WritesTheTimeInUTC(t *testing.T) {
	doneAt := time.Date(2026, 12, 1, 11, 30, 0, 0, time.FixedZone("CET", 3600))
	obj := annotated(nil)
	Stamp(obj, doneAt, DefaultTTL)
	assert.Equal(t, "2026-12-03T10:30:00Z", obj.Annotations[v1alpha3.DeleteAfterAnnotation])
	assert.Equal(t, time.Duration(0), Read(obj).Remaining(doneAt.Add(DefaultTTL)))

	kept := annotated(nil)
	kept.Annotations = map[string]string{"other": "kept"}
	Stamp(kept, doneAt, time.Hour)
	assert.Equal(t, "kept", kept.Annotations["other"], "the other annotations stay")
}

func newClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// Delete deletes the object as it was judged; one changed since conflicts, and one already gone is
// not an error and was not deleted here.
func TestDelete_IsConditionalOnTheObjectJudged(t *testing.T) {
	ctx := context.Background()
	c := newClient(t, annotated(ptr("2026-12-01T09:00:00Z")))
	judged := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "shop", Name: "done"}, judged))

	// Somebody removes the delete-after time to keep it, after it was judged.
	edited := judged.DeepCopy()
	delete(edited.Annotations, v1alpha3.DeleteAfterAnnotation)
	require.NoError(t, c.Update(ctx, edited))
	deleted, err := Delete(ctx, c, judged)
	assert.True(t, apierrors.IsConflict(err), "an edit since it was judged fails the delete: %v", err)
	assert.False(t, deleted)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(judged), judged))
	deleted, err = Delete(ctx, c, judged)
	require.NoError(t, err)
	assert.True(t, deleted)

	deleted, err = Delete(ctx, c, judged)
	require.NoError(t, err, "an object already gone is not an error")
	assert.False(t, deleted)
}

// A precondition is sent only for what the object carries: an empty one would never match.
func TestPreconditions_LeaveOutWhatIsUnknown(t *testing.T) {
	full := Preconditions(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", ResourceVersion: "7"}})
	require.NotNil(t, full.UID)
	require.NotNil(t, full.ResourceVersion)
	assert.Equal(t, "uid-1", string(*full.UID))
	assert.Equal(t, "7", *full.ResourceVersion)

	empty := Preconditions(&corev1.ConfigMap{})
	assert.Nil(t, empty.UID)
	assert.Nil(t, empty.ResourceVersion)
}
