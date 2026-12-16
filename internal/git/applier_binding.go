// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"sort"
	"strings"

	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/repourl"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// The applier binding (docs/spec/dependency-graph-on-the-write-path.md, step 4). Which applier
// applies which folder is something only a cluster observes: the applier claims read their
// appliers, and the worker hands what they observed to the graph as an option. The graph then
// binds each to the deployer the tree declares for it, and answers whether the applier a
// GitTarget's claim holds applies the GitTarget's folder.

// BindingReport is what the branch's tree says about the applier a GitTarget's claim holds.
type BindingReport struct {
	// Claim names the applier claim the GitTarget named when the report was made, "<Kind>/<name>":
	// a report about a claim the GitTarget no longer names says nothing of the one it names now.
	// Empty when it names none, or one that does not apply this repository and branch, which the
	// ApplierClaimReady condition reports on its own.
	Claim string
	// Verdict is whether the applier applies the GitTarget's folder; Message says why.
	Verdict depgraph.FolderVerdict
	Message string
	// Commit is the commit the verdict was read from.
	Commit string
}

// BindingReporter publishes a BindingReport to the layer that owns GitTarget status, as
// LayoutReporter publishes a layout: the verdict is reached on a branch-worker goroutine with no
// result channel back to the controller. The consumer republishes only on a change.
type BindingReporter func(target itypes.ResourceReference, report BindingReport)

// ClaimName names an applier claim as a BindingReport does.
func ClaimName(ref *v1alpha3.ApplierClaimReference) string {
	if ref == nil {
		return ""
	}
	return ref.Kind + "/" + ref.Name
}

// graphInputs are what the worker tells the graph about the cluster: the GitTargets that write
// through the branch, each with its folder, and the appliers their claims observe applying its
// repository and branch: the applier each claim holds, with the path it applies, and each object a
// FluxClaim lists as applying its GitRepository besides (status.source.alsoAppliedBy). A listing
// that fails keeps what was listed last: a view that forgot them would bind nothing, and would read
// every GitTarget's files as unconsumed.
func (w *BranchWorker) graphInputs() ([]depgraph.Target, []depgraph.Applier) {
	if w.Client == nil {
		return w.targets, w.appliers
	}
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var targets v1alpha3.GitTargetList
	if err := w.Client.List(ctx, &targets); err != nil {
		w.Log.V(1).Info("Cannot list the GitTargets for the graph; keeping the last", "error", err.Error())
		return w.targets, w.appliers
	}
	var branchTargets []depgraph.Target
	byKey := map[string]depgraph.Applier{}
	appliersKnown := true
	for i := range targets.Items {
		target := &targets.Items[i]
		if !target.DeletionTimestamp.IsZero() || !WritesThrough(target, w.GitBranch) {
			continue
		}
		branchTargets = append(branchTargets, depgraph.Target{
			Name: target.Namespace + "/" + target.Name, Path: sanitizePath(target.Spec.Path),
		})
		if appliersKnown {
			appliersKnown = w.addObservedAppliers(ctx, target, byKey)
		}
	}
	sort.Slice(branchTargets, func(i, j int) bool { return branchTargets[i].Name < branchTargets[j].Name })
	w.targets = branchTargets
	if appliersKnown {
		out := make([]depgraph.Applier, 0, len(byKey))
		for _, key := range sortedKeys(byKey) {
			out = append(out, byKey[key])
		}
		w.appliers = out
	}
	return w.targets, w.appliers
}

// addObservedAppliers adds to byKey the appliers target's claim observes, and reports whether its
// claim could be read: one that cannot keeps the appliers observed last.
func (w *BranchWorker) addObservedAppliers(
	ctx context.Context, target *v1alpha3.GitTarget, byKey map[string]depgraph.Applier,
) bool {
	if target.Spec.ApplierClaimRef == nil {
		return true
	}
	claim, err := ResolveApplierClaim(ctx, w.Client, target)
	if err != nil {
		w.Log.V(1).Info("Cannot read an applier claim; keeping the appliers observed last", "error", err.Error())
		return false
	}
	held, ok := w.observedApplier(claim)
	if !ok {
		return true
	}
	byKey[held.Key()+"\x00"+held.Path+"\x00"+held.Declaration] = held
	for _, other := range unheldAppliers(claim) {
		if _, known := byKey[other.Key()+"\x00"]; !known {
			byKey[other.Key()+"\x00"] = other
		}
	}
	return true
}

// observedApplier is the applier a claim names, when the claim observed it applying this worker's
// repository and branch. It is held while the claim holds it: a claim that reports it does not
// (appliesOnItsOwn) leaves it reconciling every revision on its own interval. It keeps the path the
// claim observed either way: what it applies does not depend on who decides when. With the object the
// claim read (ObservedAppliers), the graph knows what an applier the repository does not declare
// applies.
func (w *BranchWorker) observedApplier(claim v1alpha3.ApplierClaim) (depgraph.Applier, bool) {
	if claim == nil || !claim.GetDeletionTimestamp().IsZero() {
		return depgraph.Applier{}, false
	}
	url, branch, known := claim.SourceBinding()
	if !known || !repourl.Same(url, w.repo.URL) || branch != w.Branch {
		return depgraph.Applier{}, false
	}
	ref := claim.Applier()
	applier := depgraph.Applier{
		Kind: graphKindOf(claim), Namespace: ref.Namespace, Name: ref.Name, Path: appliedPath(claim),
		Held: appliesOnItsOwn(claim) == "",
	}
	if declaration, path, ok := w.observed.Of(claim); ok {
		applier.Path, applier.Declaration = path, declaration
	}
	return applier, true
}

// appliedPath is the folder a claim observed its applier applying, "" when not observed.
func appliedPath(claim v1alpha3.ApplierClaim) string {
	switch c := claim.(type) {
	case *v1alpha3.FluxClaim:
		if c.Status.Source != nil {
			return c.Status.Source.Path
		}
	case *v1alpha3.ArgoCDClaim:
		if c.Status.Source != nil {
			return c.Status.Source.Path
		}
	case *v1alpha3.FolderApplyClaim:
		if c.Status.Source != nil {
			return c.Status.Source.Path
		}
	}
	return ""
}

// graphKindOf is the kind the dependency graph knows a claim's applier as. A FolderApplier
// applies its folder as a Flux Kustomization would, and its claim's declaration draws one
// (internal/applier, folderApplyDeclaration).
func graphKindOf(claim v1alpha3.ApplierClaim) string {
	if claim.ApplierKind() == v1alpha3.ApplierKindFolderApplier {
		return v1alpha3.ApplierKindKustomization
	}
	return claim.ApplierKind()
}

// unheldAppliers are the objects a FluxClaim lists as applying its GitRepository that no claim
// holds: each applies every new revision the moment it arrives.
func unheldAppliers(claim v1alpha3.ApplierClaim) []depgraph.Applier {
	flux, ok := claim.(*v1alpha3.FluxClaim)
	if !ok || flux.Status.Source == nil {
		return nil
	}
	out := make([]depgraph.Applier, 0, len(flux.Status.Source.AlsoAppliedBy))
	for _, ref := range flux.Status.Source.AlsoAppliedBy {
		out = append(out, depgraph.Applier{Kind: ref.Kind, Namespace: ref.Namespace, Name: ref.Name})
	}
	return out
}

// reportBinding publishes whether the applier a batch's GitTarget names applies its folder, read
// from the batch's view. Like reportLayout, an unattributable batch publishes nothing.
func (w *BranchWorker) reportBinding(ctx context.Context, batch *writeBatch, revision string) {
	if w.bindingReporter == nil || w.Client == nil || batch.view == nil ||
		batch.target.name == "" || batch.target.namespace == "" {
		return
	}
	var target v1alpha3.GitTarget
	key := k8stypes.NamespacedName{Namespace: batch.target.namespace, Name: batch.target.name}
	if err := w.Client.Get(ctx, key, &target); err != nil {
		return
	}
	report := w.bindingOf(ctx, &target, batch.view.graph, treeDir(batch.renderBase, batch.writeSubdir))
	report.Commit = revision
	w.bindingReporter(itypes.NewResourceReference(batch.target.name, batch.target.namespace), report)
}

// bindingOf is what a graph says about the applier a GitTarget's claim holds and its folder. The
// graph must have been built with the appliers observed (checkoutView): one it does not hold binds
// nothing.
func (w *BranchWorker) bindingOf(
	ctx context.Context, target *v1alpha3.GitTarget, g *depgraph.Graph, folder string,
) BindingReport {
	claim, err := ResolveApplierClaim(ctx, w.Client, target)
	if err != nil || claim == nil {
		return BindingReport{}
	}
	applier, observed := w.observedApplier(claim)
	if !observed {
		return BindingReport{}
	}
	answer := g.AppliesFolder(applier, folder)
	message := answer.Reason
	if answer.Verdict == depgraph.FolderNotApplied && len(answer.AppliedBy) > 0 {
		names := make([]string, 0, len(answer.AppliedBy))
		for _, dep := range answer.AppliedBy {
			names = append(names, g.DeployerName(dep))
		}
		sort.Strings(names)
		message += fmt.Sprintf("; the tree applies %s through %s", folder, strings.Join(names, ", "))
	}
	return BindingReport{Claim: ClaimName(target.Spec.ApplierClaimRef), Verdict: answer.Verdict, Message: message}
}
