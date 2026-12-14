// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fieldWrite is one managedFields entry without its fields: the entry's identity, and when it was
// last written, to the second.
type fieldWrite struct {
	manager     string
	operation   metav1.ManagedFieldsOperationType
	apiVersion  string
	subresource string
	at          int64
}

// fieldWrites are the managedFields entries of one version of an object that write what Git holds.
//
// The API server moves the time of an entry when its manager's write set something
// (managedfields/internal/managedfieldsupdater.go): to now, for an apply and for an update alike. A
// write that only removes fields sets nothing, so it moves no entry, its author's included: it takes
// the fields out of the entries that held them, and drops an entry left empty. So the entries that
// differ between a version and the next name who made the next one, and no difference names a removal.
// One version alone cannot tell that: its latest entry is the last write that set something.
//
// The one write this misreads is a manager writing again within the second of its own entry: the time
// is the same, so the entry did not move. For the applier that takes two of its writes to one object
// in one second, with an edit between them. An apply writes each object once.
type fieldWrites []fieldWrite

// fieldWritesOf reads the entries of one version of an object. Status entries are left out, as in
// lastFieldManagers, and so are entries without a time.
func fieldWritesOf(u *unstructured.Unstructured) fieldWrites {
	var writes fieldWrites
	for _, entry := range u.GetManagedFields() {
		if entry.Subresource == "status" || entry.Time == nil {
			continue
		}
		writes = append(writes, fieldWrite{
			manager: entry.Manager, operation: entry.Operation, apiVersion: entry.APIVersion,
			subresource: entry.Subresource, at: entry.Time.Unix(),
		})
	}
	return writes
}

// movedSince returns the managers with an entry here that the version before did not hold at that
// time, in entry order. An entry with another time counts, not only a later one: API servers of one
// cluster do not share a clock. An entry that is gone does not: a write by another manager removes it.
func (w fieldWrites) movedSince(before fieldWrites) []string {
	var managers []string
	for _, write := range w {
		if !slices.Contains(before, write) && !slices.Contains(managers, write.manager) {
			managers = append(managers, write.manager)
		}
	}
	return managers
}
