// SPDX-License-Identifier: Apache-2.0

package git

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// What an edit writes to Git in a folder that is applied back: the fields it changed, and no other
// (docs/architecture.md, "An edit writes the fields it changed"). An event that carries edits is written as those
// fields, put on the object as Git holds it. One without is written as the whole object: the folder is only mirrored,
// the version before the edit is not known (object_versions.go), or the document cannot be merged.

// MergeDeclarations is how the lists and maps of a kind merge in a source cluster, as its schema declares it. Nil when
// that is not known: every list is then one field.
type MergeDeclarations func(clusterID string, kind schema.GroupVersionKind) *fieldmerge.Declaration

// objectEdit is what one edit changed, or several with no other write of the object between them.
type objectEdit struct {
	// after is the object after the edit, and change the places in it that the edit changed.
	after  *unstructured.Unstructured
	change *fieldmerge.Change
	// from and to number the versions of the object before and after the edit (objectVersion.seq).
	from, to uint64
	// declared is how the object's lists merge, as it was known when the edit was made.
	declared *fieldmerge.Declaration
	// size is after's estimated serialized size.
	size int64
}

// onto is the object Git is to hold: the event's edits put on held, one after the other, or held as it is after the
// first of them when held is nil. An event without edits is the whole object.
func (e *Event) onto(held map[string]any) *unstructured.Unstructured {
	if len(e.edits) == 0 {
		return e.Object
	}
	for _, edit := range e.edits {
		if held == nil {
			held = edit.after.Object
			continue
		}
		held = edit.change.Apply(edit.after.Object, held)
	}
	return &unstructured.Unstructured{Object: held}
}

// foldEdits gives next, an event that takes the place of replaced in a commit window, the edits of both, so the window
// writes what a commit for each would have. A field that was set back is written, and one the applier reverted between
// the two edits is kept. One event stays one object: edits that follow each other become one.
func foldEdits(replaced, next Event) Event {
	if len(next.edits) == 0 {
		return next
	}
	if replaced.Operation == string(itypes.OperationDelete) || replaced.Object == nil {
		// The object was made again since: its document is written as a new one.
		next.edits = nil
		return next
	}
	if len(replaced.edits) == 0 {
		// Another object than the one that was measured.
		next.Object, next.edits, next.sized = next.onto(replaced.Object.Object), nil, false
		return next
	}
	last, first := replaced.edits[len(replaced.edits)-1], next.edits[0]
	if last.after.GetAPIVersion() != first.after.GetAPIVersion() {
		next.edits = nil
		return next
	}
	edits := append([]objectEdit(nil), replaced.edits...)
	if last.to == first.from && last.declared == first.declared {
		first.change, first.from = fieldmerge.Compose(last.change, first.change), last.from
		edits[len(edits)-1] = first
	} else {
		edits = append(edits, first)
	}
	next.edits = append(edits, next.edits[1:]...)
	return next
}

// editsCharge is what an event's edits hold beside its object: the versions of it that the applier wrote over.
func editsCharge(e *Event) int64 {
	var total int64
	for i := range e.edits {
		if e.edits[i].after != e.Object {
			total += e.edits[i].size
		}
	}
	return total
}

// writtenWhole has the events of objects written as whole objects from here on.
func writtenWhole(events []Event, objects map[versionKey]bool) {
	for i := range events {
		if len(events[i].edits) > 0 && objects[versionKeyOf(events[i])] {
			events[i].edits = nil
		}
	}
}

// objectsOf is the objects the events are of, each as its GitTarget holds it.
func objectsOf(events []Event) map[versionKey]bool {
	objects := make(map[versionKey]bool, len(events))
	for i := range events {
		objects[versionKeyOf(events[i])] = true
	}
	return objects
}
