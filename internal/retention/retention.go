// SPDX-License-Identifier: Apache-2.0

// Package retention is the delete-after time GitOps Reverser stamps on the objects it deletes once it
// is done with them: finished CommitRequests and CommitWindow records. It reads and writes the
// configbutler.ai/delete-after annotation, and makes the delete conditional on the version that was
// judged.
//
// Which objects are done, when to stamp one, when to look again, and through which client stay with
// each object's owner: a CommitRequest on a source cluster follows that cluster's delete mode, and the
// CommitWindow sweep also marks orphaned records Interrupted. One shared cleanup loop would put a
// second writer on objects their owners already write.
package retention

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// DefaultTTL is how long a finished object is kept by default.
const DefaultTTL = 48 * time.Hour

// Stamped reports whether obj carries a delete-after time, valid or not. A value already there wins
// over one this process would write: a creator may have set its own, and a person may have moved it.
func Stamped(obj metav1.Object) bool {
	_, ok := obj.GetAnnotations()[v1alpha3.DeleteAfterAnnotation]
	return ok
}

// Value is the delete-after time of an object done at doneAt and kept for ttl, as the annotation
// carries it: RFC 3339, in UTC.
func Value(doneAt time.Time, ttl time.Duration) string {
	return doneAt.Add(ttl).UTC().Format(time.RFC3339)
}

// Stamp sets obj's delete-after time to Value(doneAt, ttl), on obj only: the caller writes it.
func Stamp(obj metav1.Object, doneAt time.Time, ttl time.Duration) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[v1alpha3.DeleteAfterAnnotation] = Value(doneAt, ttl)
	obj.SetAnnotations(annotations)
}

// Expiry is what an object's delete-after annotation says.
type Expiry struct {
	// Value is the annotation as written, or empty when there is none.
	Value string
	set   bool
	// parsed is whether Value is an RFC 3339 time, at. Tracked on its own: "0001-01-01T00:00:00Z" is
	// one, and parses to the zero time.
	parsed bool
	at     time.Time
}

// Read reads obj's delete-after annotation.
func Read(obj metav1.Object) Expiry {
	value, set := obj.GetAnnotations()[v1alpha3.DeleteAfterAnnotation]
	expiry := Expiry{Value: value, set: set}
	if set {
		if at, err := time.Parse(time.RFC3339, value); err == nil {
			expiry.at, expiry.parsed = at, true
		}
	}
	return expiry
}

// Kept reports whether the annotation keeps the object for good: it has none, or one that is not an
// RFC 3339 time. A value somebody mistyped is not consent to delete.
func (e Expiry) Kept() bool { return !e.parsed }

// Invalid reports whether the object carries a value that is not an RFC 3339 time, which keeps it:
// worth a log line, since somebody may have meant a time.
func (e Expiry) Invalid() bool { return e.set && !e.parsed }

// Remaining is how long after now the object may be deleted; zero or less once it may. Only
// meaningful when the object is not Kept.
func (e Expiry) Remaining(now time.Time) time.Duration { return e.at.Sub(now) }

// Preconditions makes a delete conditional on the object as it was judged: its UID, so a recreated
// object of the same name is never the one deleted, and its resourceVersion, so an edit since (a
// delete-after time removed to keep it) fails the delete with a conflict. A value obj does not carry
// is left out, never sent empty: the API server would take an empty one as a mismatch.
func Preconditions(obj metav1.Object) *metav1.Preconditions {
	preconditions := &metav1.Preconditions{}
	if uid := obj.GetUID(); uid != "" {
		preconditions.UID = &uid
	}
	if resourceVersion := obj.GetResourceVersion(); resourceVersion != "" {
		preconditions.ResourceVersion = &resourceVersion
	}
	return preconditions
}

// Delete deletes obj under Preconditions, and reports whether this call deleted it. An object already
// gone is not an error, and was not deleted here. A conflict is returned as it is: the object changed
// since it was judged, and the caller reads it again before deciding anything.
func Delete(ctx context.Context, c client.Writer, obj client.Object) (bool, error) {
	preconditions := Preconditions(obj)
	err := c.Delete(ctx, obj, client.Preconditions(*preconditions))
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}
