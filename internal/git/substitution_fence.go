// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// The render-versus-live fence asks the graph which deployer substitutes a document, and what it
// lands (docs/future/dependency-graph-plan-and-backlog.md, step 6). A Flux Kustomization's inline
// postBuild.substitute predicts the live value of every ${...} token it fills; a live field equal
// to that prediction is the substitution, not an edit. Variables from substituteFrom are the
// cluster's, and a token they fill keeps the fence as it was.

// substitutionPrediction is the object the deployers that apply the document at idx of filePath
// land, and the deployer's name, when the batch's view predicts it: the applier the GitTarget's claim
// observed is bound, completely, to a deployer of the tree that applies the document, every deployer
// that applies it is predicted (depgraph.Applied.Predicted), and they land the same object. Nil
// otherwise, which leaves every token divergence a refusal. Without a claim the tree cannot say which
// deployer runs in the GitTarget's cluster: one only that cluster holds, or another cluster's
// declaration, may substitute another value, and a live edit equal to the tree's would be lost.
func (wb *writeBatch) substitutionPrediction(
	filePath string, gitRaw map[string]interface{}, idx int,
) (map[string]interface{}, string) {
	if wb.view == nil || wb.applier == nil {
		return nil, ""
	}
	binding := wb.view.graph.Bind(*wb.applier)
	if !binding.Complete() {
		return nil, ""
	}
	file := strings.TrimPrefix(path.Join(wb.renderBase, filePath), "./")
	applied := wb.view.graph.AppliedOf(file, &unstructured.Unstructured{Object: gitRaw}, idx)
	if len(applied) == 0 {
		return nil, ""
	}
	first, bound := applied[0], false
	for _, a := range applied {
		if !a.Predicted || !equality.Semantic.DeepEqual(a.Object.Object, first.Object.Object) {
			return nil, ""
		}
		bound = bound || slices.Contains(binding.Deployers, a.Deployer)
	}
	if !bound {
		return nil, ""
	}
	return first.Object.DeepCopy().Object, wb.view.graph.DeployerName(first.Deployer)
}

// targetApplier is the applier the GitTarget's claim observed applying this branch, nil when the
// GitTarget names no claim, or its claim cannot be read or observed none.
func (w *BranchWorker) targetApplier(ctx context.Context, target placementTarget) *depgraph.Applier {
	if w.Client == nil || target.name == "" {
		return nil
	}
	var gt v1alpha3.GitTarget
	if err := w.Client.Get(ctx, client.ObjectKey{Namespace: target.namespace, Name: target.name}, &gt); err != nil {
		return nil
	}
	claim, err := ResolveApplierClaim(ctx, w.Client, &gt)
	if err != nil || claim == nil {
		return nil
	}
	applier, observed := w.observedApplier(claim)
	if !observed {
		return nil
	}
	return &applier
}
