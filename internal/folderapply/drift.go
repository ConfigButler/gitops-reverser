// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"github.com/fluxcd/pkg/ssa/normalize"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// drifted reports whether the write a dry run stood for would change the object it was compared with: live, the object
// as it was read, as JSON; nil for one that does not exist. It is Flux's rule, hasDrifted of fluxcd/pkg/ssa
// (manager_diff.go), which is not exported: the labels, the annotations, and the rest without metadata and status. Flux
// leaves out the finalizers, so a commit that only changes those is not applied there.
//
// The dry run's answer alone does not tell. Its resourceVersion never moves, and the time in its managedFields counts
// whole seconds, so a change within a second of the last apply looks like none.
func drifted(live []byte, dryRun *unstructured.Unstructured) bool {
	existing := &unstructured.Unstructured{}
	if live == nil || existing.UnmarshalJSON(live) != nil {
		return true
	}
	return !apiequality.Semantic.DeepEqual(dryRun.GetFinalizers(), existing.GetFinalizers()) ||
		!apiequality.Semantic.DeepEqual(dryRun.GetLabels(), existing.GetLabels()) ||
		!apiequality.Semantic.DeepEqual(dryRun.GetAnnotations(), existing.GetAnnotations()) ||
		!apiequality.Semantic.DeepEqual(withoutMetadata(dryRun).Object, withoutMetadata(existing).Object)
}

// withoutMetadata is an object without its metadata and status, normalized: an API server before 1.27 doubles the first
// metric of a HorizontalPodAutoscaler in a dry run.
func withoutMetadata(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	unstructured.RemoveNestedField(out.Object, "metadata")
	unstructured.RemoveNestedField(out.Object, "status")
	if normalize.DryRunUnstructured(out) != nil {
		return obj
	}
	return out
}
