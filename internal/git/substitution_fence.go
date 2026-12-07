// SPDX-License-Identifier: Apache-2.0

package git

import (
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The render-versus-live fence asks the graph which deployer substitutes a document, and what it
// lands (docs/future/dependency-graph-in-production.md, step 6). A Flux Kustomization's inline
// postBuild.substitute predicts the live value of every ${...} token it fills; a live field equal
// to that prediction is the substitution, not an edit. Variables from substituteFrom are the
// cluster's, and a token they fill keeps the fence as it was.

// substitutionPrediction is the object the deployers that apply the document at idx of filePath
// land, and the deployer's name, when the batch's view predicts it: every deployer that applies it
// is predicted (depgraph.Applied.Predicted), and they land the same object. Nil otherwise, which
// leaves every token divergence a refusal.
func (wb *writeBatch) substitutionPrediction(
	filePath string, gitRaw map[string]interface{}, idx int,
) (map[string]interface{}, string) {
	if wb.view == nil {
		return nil, ""
	}
	file := strings.TrimPrefix(path.Join(wb.renderBase, filePath), "./")
	applied := wb.view.graph.AppliedOf(file, &unstructured.Unstructured{Object: gitRaw}, idx)
	if len(applied) == 0 {
		return nil, ""
	}
	first := applied[0]
	for _, a := range applied {
		if !a.Predicted || !equality.Semantic.DeepEqual(a.Object.Object, first.Object.Object) {
			return nil, ""
		}
	}
	return first.Object.DeepCopy().Object, wb.view.graph.DeployerName(first.Deployer)
}
