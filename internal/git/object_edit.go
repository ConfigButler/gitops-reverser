// SPDX-License-Identifier: Apache-2.0

package git

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
)

// What an edit writes to Git in a folder that folder-apply applies: the fields it changed, and no other
// (docs/spec/merge-edits-by-field.md). An event that carries an edit is written as those fields, put on the object as Git
// holds it. One without is written as the whole object: another applier applies the folder or none does, Git does not
// have the object, or the document is encrypted.

// MergeDeclarations is how the lists and maps of a kind merge in a source cluster, as its schema declares it. Nil when
// that is not known: every list is then one field.
type MergeDeclarations func(clusterID string, kind schema.GroupVersionKind) *fieldmerge.Declaration

// objectEdit is what a commit changes of an object: after is the object with it, and change the places that it changed.
type objectEdit struct {
	after  *unstructured.Unstructured
	change *fieldmerge.Change
}

// onto is held, the object as Git holds it, with the event's edit in it. An event without one is the whole object, and so
// is one that Git holds nothing of.
func (e *Event) onto(held map[string]any) *unstructured.Unstructured {
	if e.edit == nil || held == nil {
		return e.Object
	}
	return &unstructured.Unstructured{Object: e.edit.change.Apply(e.edit.after.Object, held)}
}
