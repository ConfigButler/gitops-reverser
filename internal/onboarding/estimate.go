// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/manifestreport"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The estimate of a first sync (design: "The estimate of a first sync"): the live objects of every
// collection the rules watch are the desired set, and the planner the operator's resync runs
// decides what the folder becomes, scoped as its sweep is. It is an object-level estimate:
// removals and changes by file, since they touch documents the folder holds, and additions by
// object, since where a new object lands is decided at write time.

// listPageSize is how many objects one list request asks for.
const listPageSize = 500

// EstimateStatus says whether an estimate is complete.
type EstimateStatus string

const (
	// EstimateComplete is an estimate whose every list came back whole.
	EstimateComplete EstimateStatus = "complete"
	// EstimateIncomplete is an estimate a list failed for: it is not given for that collection,
	// never an empty desired set that reads as removals.
	EstimateIncomplete EstimateStatus = "incomplete"
)

// Estimate is what a first sync under one prune mode would do to the folder.
type Estimate struct {
	Mode   configv1alpha3.PruneMode `json:"mode"`
	Status EstimateStatus           `json:"status"`
	// Removals are the documents it removes, by file.
	Removals []FileEstimate `json:"removals"`
	// Changes are the documents it rewrites, by file.
	Changes []FileEstimate `json:"changes"`
	// Additions are the live objects it adds, by object.
	Additions []string `json:"additions"`
	// Skipped are the documents it cannot edit in place, by file, each with why.
	Skipped []FileEstimate `json:"skipped,omitempty"`
	// Retained counts the documents the sweep would remove under "Always" and this mode keeps.
	Retained int `json:"retained,omitempty"`
}

// FileEstimate is one file and the documents of it an estimate touches.
type FileEstimate struct {
	Path      string   `json:"path"`
	Documents []string `json:"documents"`
}

// EstimateReport is the estimate under "Always", and under the file's mode when it differs.
type EstimateReport struct {
	Estimates []Estimate `json:"estimates"`
	// Incomplete are the collections a list failed for, each with the error.
	Incomplete []string `json:"incomplete,omitempty"`
	// Undecided are the live objects another applier owns: the operator's sync leaves such an object,
	// and its document, alone in a folder whose applier claim names another applier. Which applier
	// the claim holds is the cluster's to say, so the estimate does not decide them.
	Undecided []string `json:"undecided,omitempty"`
	// BeyondFolder counts, per collection, the live objects the rules watch that the folder does
	// not hold.
	BeyondFolder []string `json:"beyondFolder,omitempty"`
	// LiveLabels are the manifests whose live object's labels answer the selector otherwise than
	// their labels in Git.
	LiveLabels []string `json:"liveLabels,omitempty"`
	// Note says what the estimate holds for.
	Note string `json:"note"`
}

// collection is one collection the rules watch, with the selectors of the items that watch it.
type collection struct {
	key types.CollectionKey
	gvr schema.GroupVersionResource
	// selectors are the items' selectors; a nil one selects every object.
	selectors []labels.Selector
}

// estimateInput is what the estimate reads.
type estimateInput struct {
	view   *clusterView
	target *configv1alpha3.GitTarget
	rules  []*watchRule
	scan   manifestanalyzer.FolderScan
	graph  *folderGraph
	cov    []ManifestCoverage
	// resolver names the coverage rows' types.
	resolver *typeResolver
}

// estimate lists every watched collection and plans the first sync. The error is a list that
// failed: the report names it, and the estimate is incomplete.
func estimate(ctx context.Context, in estimateInput) *EstimateReport {
	report := &EstimateReport{Note: "for this checkout, this file as written, and the cluster at the moment of " +
		"the lists, read with your credential; any of them can change before the GitTarget is applied"}
	colls := in.collections()
	var desired []manifestanalyzer.DesiredResource
	listed := map[types.CollectionKey]bool{}
	live := map[string]*unstructured.Unstructured{}
	for _, c := range colls {
		objects, err := in.list(ctx, c)
		if err != nil {
			report.Incomplete = append(report.Incomplete, fmt.Sprintf("%s: %v", c.key, err))
			continue
		}
		listed[c.key] = true
		for i := range objects {
			obj := &objects[i]
			live[liveKey(obj)] = obj
			if !selectedByAny(c.selectors, obj.GetLabels()) {
				continue
			}
			desired = append(desired, manifestanalyzer.DesiredResource{
				Resource: types.NewResourceIdentifier(c.gvr.Group, c.gvr.Version, c.gvr.Resource, obj.GetNamespace(),
					obj.GetName()),
				Object: obj,
			})
			if in.target.Spec.ApplierClaimRef != nil {
				if owner := git.AppliedByOf(obj); !owner.IsZero() {
					report.Undecided = append(report.Undecided, fmt.Sprintf("%s %s is applied by %s %s: the sync "+
						"leaves it and its document alone unless that is the applier spec.applierClaimRef holds",
						obj.GetKind(), qualified(obj.GetNamespace(), obj.GetName()), owner.Kind,
						qualified(owner.Namespace, owner.Name)))
				}
			}
		}
	}
	sort.Strings(report.Undecided)
	report.LiveLabels = in.liveLabels(live)
	store := manifestanalyzer.BuildStoreFromScan(ctx, in.scan, in.view.registry, manifestanalyzer.WriterAllowlist(),
		manifestanalyzer.WithBuilds(in.graph.storeBuilds()))
	inScope := in.scope(store, colls, listed)
	status := EstimateComplete
	if len(report.Incomplete) > 0 {
		status = EstimateIncomplete
	}
	modes := []configv1alpha3.PruneMode{configv1alpha3.PruneAlways}
	if mode := in.target.EffectivePruneMode(); mode != configv1alpha3.PruneAlways {
		modes = append(modes, mode)
	}
	for _, mode := range modes {
		plan := manifestanalyzer.BuildScopedPlan(store, in.scan.YAMLFiles, desired, planPolicy(mode), inScope)
		e := summarizePlan(plan, mode)
		e.Status = status
		report.Estimates = append(report.Estimates, e)
	}
	if len(report.Estimates) > 0 {
		report.BeyondFolder = beyondFolder(report.Estimates[0].Additions)
	}
	return report
}

// planPolicy is the planning policy a resync under mode runs with (resyncPlanPolicy in
// internal/git): the writer's projection and edit options, and the sweep the mode allows.
func planPolicy(mode configv1alpha3.PruneMode) manifestanalyzer.Policy {
	sweep := manifestanalyzer.SweepRetainOrphans
	if mode.SweepsOrphans() {
		sweep = manifestanalyzer.SweepDropOrphans
	}
	return manifestanalyzer.Policy{
		Project: manifestreport.Project, EditOptions: manifestreport.EditOptions(), Sweep: sweep,
	}
}

// collections are the collections the rules watch: every served, listable type an item names, in
// its source namespace, "" for every namespace.
func (in estimateInput) collections() []collection {
	set := collectionSet{byKey: map[types.CollectionKey]*collection{}}
	for _, wr := range in.rules {
		if wr.refused {
			continue
		}
		ruleNamespace := ruleNamespaceOf(wr, in.target)
		for i := range wr.rule.Spec.Rules {
			item := wr.rule.Spec.Rules[i]
			namespace := item.EffectiveSourceNamespace(ruleNamespace)
			if namespace == "" {
				continue
			}
			if namespace == configv1alpha3.SourceNamespaceWildcard {
				namespace = ""
			}
			for _, e := range in.view.served {
				if e.Allowed && e.Namespaced && groupAllowed(item.APIGroups, e.GVR.Group) &&
					resourceNamed(item.Resources, e.GVR.Resource) {
					set.add(e.GVR, namespace, wr.selectors[i])
				}
			}
		}
	}
	return set.sorted()
}

// collectionSet gathers collections, each with the selectors of every item that watches it.
type collectionSet struct {
	byKey map[types.CollectionKey]*collection
	order []types.CollectionKey
}

func (s *collectionSet) add(gvr schema.GroupVersionResource, namespace string, selector labels.Selector) {
	key := types.CollectionKeyFor(gvr, namespace)
	c := s.byKey[key]
	if c == nil {
		c = &collection{key: key, gvr: gvr}
		s.byKey[key] = c
		s.order = append(s.order, key)
	}
	c.selectors = append(c.selectors, selector)
}

func (s *collectionSet) sorted() []collection {
	sort.Slice(s.order, func(i, j int) bool { return s.order[i].String() < s.order[j].String() })
	out := make([]collection, 0, len(s.order))
	for _, k := range s.order {
		out = append(out, *s.byKey[k])
	}
	return out
}

// list reads every object of a collection, page by page. A page that fails fails the list.
func (in estimateInput) list(ctx context.Context, c collection) ([]unstructured.Unstructured, error) {
	var out []unstructured.Unstructured
	opts := metav1.ListOptions{Limit: listPageSize}
	for {
		page, err := in.view.c.Dynamic.Resource(c.gvr).Namespace(c.key.Namespace).List(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if page.GetContinue() == "" {
			return out, nil
		}
		opts.Continue = page.GetContinue()
	}
}

// scope is the sweep's scope, as the resync's: a document of a collection that was listed whole,
// that the folder's builds render.
func (in estimateInput) scope(store *manifestanalyzer.ManifestStore, colls []collection,
	listed map[types.CollectionKey]bool,
) func(types.ResourceIdentifier) bool {
	unrendered := map[types.ResourceIdentifier]bool{}
	for p, fm := range store.FilesByPath {
		for _, dm := range fm.Documents {
			if dm.ResourceIdentity != nil && !store.Renders(p, dm.ManifestIdentity.Kind, dm.ManifestIdentity.Name) {
				unrendered[*dm.ResourceIdentity] = true
			}
		}
	}
	return func(ri types.ResourceIdentifier) bool {
		if unrendered[ri] {
			return false
		}
		for _, c := range colls {
			if listed[c.key] && c.key.Matches(ri) {
				return true
			}
		}
		return false
	}
}

// liveLabels names the manifests whose live object the selectors answer otherwise than its labels in
// Git: under "Always", the live labels decide.
func (in estimateInput) liveLabels(live map[string]*unstructured.Unstructured) []string {
	var out []string
	for _, c := range in.cov {
		if c.Answer != CoverageSelected && c.Answer != CoverageNotSelected {
			continue
		}
		obj := live[strings.Join([]string{c.Kind, c.Namespace, c.Name}, "|")]
		if obj == nil {
			continue
		}
		typ := in.resolver.resolve(c.APIVersion, c.Kind)
		group := ""
		if gv, err := schema.ParseGroupVersion(c.APIVersion); err == nil {
			group = gv.Group
		}
		var m ruleMatches
		for _, wr := range in.rules {
			if !wr.refused {
				m.add(wr, ruleNamespaceOf(wr, in.target), group, typ.Resource, c.Namespace, labels.Set(obj.GetLabels()))
			}
		}
		liveSelected := len(m.selected) > 0
		if liveSelected == (c.Answer == CoverageSelected) {
			continue
		}
		verb := "selects"
		if !liveSelected {
			verb = "does not select"
		}
		out = append(out, fmt.Sprintf("%s %s in %s: the selector %s its live labels, unlike its labels in Git",
			c.Kind, qualified(c.Namespace, c.Name), c.Path, verb))
	}
	return out
}

// liveKey keys a live object by kind, namespace and name.
func liveKey(obj *unstructured.Unstructured) string {
	return strings.Join([]string{obj.GetKind(), obj.GetNamespace(), obj.GetName()}, "|")
}

// selectedByAny reports labels one of the selectors selects; a nil selector selects every object.
func selectedByAny(selectors []labels.Selector, set map[string]string) bool {
	for _, s := range selectors {
		if s == nil || s.Matches(labels.Set(set)) {
			return true
		}
	}
	return false
}

// summarizePlan words a plan by file and by object.
func summarizePlan(plan manifestanalyzer.Plan, mode configv1alpha3.PruneMode) Estimate {
	e := Estimate{Mode: mode, Removals: []FileEstimate{}, Changes: []FileEstimate{}, Additions: []string{},
		Retained: plan.RetainedOrphans}
	removals, changes, skipped := map[string][]string{}, map[string][]string{}, map[string][]string{}
	for _, a := range plan.Actions {
		doc := fmt.Sprintf("%s %s", a.Identity.Kind, qualified(a.Identity.Namespace, a.Identity.Name))
		switch a.Kind {
		case manifestanalyzer.PlanCreate:
			e.Additions = append(e.Additions, doc)
		case manifestanalyzer.PlanPatch, manifestanalyzer.PlanReplace:
			changes[a.Ref.FilePath] = append(changes[a.Ref.FilePath], doc)
		case manifestanalyzer.PlanDropOrphan, manifestanalyzer.PlanDeleteDocument, manifestanalyzer.PlanDeleteFile:
			removals[a.Ref.FilePath] = append(removals[a.Ref.FilePath], doc)
		case manifestanalyzer.PlanSkip:
			skipped[a.Ref.FilePath] = append(skipped[a.Ref.FilePath], doc+": "+a.Reason)
		}
	}
	sort.Strings(e.Additions)
	e.Removals, e.Changes, e.Skipped = byFile(removals), byFile(changes), byFile(skipped)
	return e
}

// byFile lists the files of a map in path order.
func byFile(m map[string][]string) []FileEstimate {
	out := make([]FileEstimate, 0, len(m))
	for p, docs := range m {
		sort.Strings(docs)
		out = append(out, FileEstimate{Path: p, Documents: docs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// beyondFolder counts the additions by kind: the live objects the rules watch beyond what the folder
// holds.
func beyondFolder(additions []string) []string {
	counts := map[string]int{}
	for _, a := range additions {
		kind, _, _ := strings.Cut(a, " ")
		counts[kind]++
	}
	out := make([]string, 0, len(counts))
	for kind, n := range counts {
		out = append(out, fmt.Sprintf("%s: %d", kind, n))
	}
	sort.Strings(out)
	return out
}

// qualified is namespace/name, or name.
func qualified(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}
