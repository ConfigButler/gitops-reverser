// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/manifestreport"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
	"github.com/ConfigButler/gitops-reverser/internal/watch"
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
	// EstimateComplete is an estimate whose every collection was found and listed whole.
	EstimateComplete EstimateStatus = "complete"
	// EstimateIncomplete is an estimate a list or a discovery failed for: it is not given for that
	// collection, never an empty desired set that reads as removals.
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
	// Incomplete are the collections a list failed for, each with the error, and the group versions
	// whose discovery failed that may hold a collection a rule names.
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
	// NotWatched are the collections a rule names that the operator would not watch, with why: they
	// are left out of the estimate.
	NotWatched []string `json:"notWatched,omitempty"`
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
	// allowsNamespace says which source namespaces the KubeProvider grants: the operator refuses a
	// rule for another, so the estimate lists none of it. nil grants every one.
	allowsNamespace func(string) bool
}

// estimate lists every watched collection and plans the first sync. The error is a list that
// failed: the report names it, and the estimate is incomplete.
func estimate(ctx context.Context, in estimateInput) *EstimateReport {
	report := &EstimateReport{Note: "for this checkout, this file as written, and the cluster at the moment of " +
		"the lists, read with your credential; any of them can change before the GitTarget is applied"}
	colls, notWatched, undiscovered := in.collections()
	report.NotWatched, report.Incomplete = notWatched, undiscovered
	desired, listed, live := in.gather(ctx, colls, report)
	sort.Strings(report.Undecided)
	report.LiveLabels = in.liveLabels(live)
	store := manifestanalyzer.BuildStoreFromScan(ctx, in.scan, in.view.registry, manifestanalyzer.WriterAllowlist(),
		manifestanalyzer.WithDeclaredNamespace(declaredNamespace(in.target, in.rules)),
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
	generated, refused := in.generatorWrites(store, desired)
	for _, mode := range modes {
		plan := manifestanalyzer.BuildScopedPlan(store, in.scan.YAMLFiles, desired, in.planPolicy(store, mode), inScope)
		e := summarizePlan(plan, mode)
		e.Changes = mergeFiles(e.Changes, generated)
		e.Skipped = mergeFiles(e.Skipped, refused)
		e.Status = status
		report.Estimates = append(report.Estimates, e)
	}
	if len(report.Estimates) > 0 {
		report.BeyondFolder = beyondFolder(report.Estimates[0].Additions)
	}
	return report
}

// gather lists every collection and builds the desired set as the resync does. A list that fails is
// named in the report; listed says which collections came back whole, and live holds every listed
// object, by group, kind, namespace and name.
func (in estimateInput) gather(ctx context.Context, colls []collection, report *EstimateReport) (
	[]manifestanalyzer.DesiredResource, map[types.CollectionKey]bool, map[string]*unstructured.Unstructured,
) {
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
			live[liveKey(c.gvr.Group, obj.GetKind(), obj.GetNamespace(), obj.GetName())] = obj
			if !selectedByAny(c.selectors, obj.GetLabels()) {
				continue
			}
			// The resync's own rule: a Terminating object, or one the cluster generates, is no
			// part of what the folder should hold.
			d, ok := watch.DesiredFromObject(c.gvr, obj)
			if !ok {
				continue
			}
			desired = append(desired, d)
			if undecided := in.undecided(obj); undecided != "" {
				report.Undecided = append(report.Undecided, undecided)
			}
		}
	}
	return desired, listed, live
}

// undecided names an object another applier owns, in a folder with an applier claim: the sync
// leaves it alone unless that applier is the one the claim holds, which the cluster says.
func (in estimateInput) undecided(obj *unstructured.Unstructured) string {
	if in.target.Spec.ApplierClaimRef == nil {
		return ""
	}
	owner := git.AppliedByOf(obj)
	if owner.IsZero() {
		return ""
	}
	return fmt.Sprintf("%s %s is applied by %s %s: the sync leaves it and its document alone unless that is the "+
		"applier spec.applierClaimRef holds", obj.GetKind(), qualified(obj.GetNamespace(), obj.GetName()),
		owner.Kind, qualified(owner.Namespace, owner.Name))
}

// generatorWrites plans, as the writer does (writeGenerated in internal/git), the write of every
// desired object a configMapGenerator of the folder renders into that generator's inputs, which the
// planner does not plan: the files it rewrites are changes, and a write the writer refuses is a skip
// with its reason. An object its generator already renders as it lives plans nothing.
func (in estimateInput) generatorWrites(store *manifestanalyzer.ManifestStore,
	desired []manifestanalyzer.DesiredResource,
) ([]FileEstimate, []FileEstimate) {
	tree := manifestanalyzer.GeneratorTree{Read: in.readScanned()}
	changes, skipped := map[string][]string{}, map[string][]string{}
	for _, d := range desired {
		for _, gen := range store.GeneratedObjectsFor(d.Object) {
			name := fmt.Sprintf("%s %s (its generator's inputs)", d.Object.GetKind(),
				qualified(d.Object.GetNamespace(), d.Object.GetName()))
			want := manifestreport.Project(d.Object)
			for _, field := range []string{"data", "binaryData"} {
				if m, found, _ := unstructured.NestedMap(want.Object, field); found && len(m) == 0 {
					unstructured.RemoveNestedField(want.Object, field)
				}
			}
			if len(manifestanalyzer.RenderTokenDivergences(gen.Rendered.Object, want.Object)) > 0 {
				skipped[gen.GeneratedIn] = append(skipped[gen.GeneratedIn], name+": a substituted token would "+
					"be written back over its variable")
				continue
			}
			writes, err := manifestanalyzer.PlanGeneratedWrite(gen, want, tree)
			if err != nil {
				skipped[gen.GeneratedIn] = append(skipped[gen.GeneratedIn], fmt.Sprintf("%s: %v", name, err))
				continue
			}
			for _, w := range writes {
				changes[w.Path] = append(changes[w.Path], name)
			}
		}
	}
	return byFile(changes), byFile(skipped)
}

// readScanned reads a file of the folder's scan, by its path relative to the folder.
func (in estimateInput) readScanned() func(string) ([]byte, bool) {
	content := map[string][]byte{}
	for _, f := range in.scan.YAMLFiles {
		content[f.Path] = f.Content
	}
	for _, f := range in.scan.InputFiles {
		content[f.Path] = f.Content
	}
	return func(p string) ([]byte, bool) {
		c, ok := content[p]
		return c, ok
	}
}

// mergeFiles merges two lists of files, by path.
func mergeFiles(a, b []FileEstimate) []FileEstimate {
	m := map[string][]string{}
	for _, f := range append(append([]FileEstimate(nil), a...), b...) {
		m[f.Path] = append(m[f.Path], f.Documents...)
	}
	return byFile(m)
}

// planPolicy is the planning policy a resync under mode runs with (resyncPlanPolicy in
// internal/git): the writer's projection and edit options, and the sweep the mode allows. The
// projection leaves the namespace out where the writer does (patchExisting in internal/git): the
// resync plans a patch for a document whose file holds no namespace, and the writer then finds
// nothing to change, where the estimate has only the plan.
func (in estimateInput) planPolicy(store *manifestanalyzer.ManifestStore, mode configv1alpha3.PruneMode,
) manifestanalyzer.Policy {
	sweep := manifestanalyzer.SweepRetainOrphans
	if mode.SweepsOrphans() {
		sweep = manifestanalyzer.SweepDropOrphans
	}
	project := func(obj *unstructured.Unstructured) *unstructured.Unstructured {
		dm := store.ByManifestIdentity[manifestedit.Identity{
			APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(),
		}]
		omit := dm != nil && dm.NamespaceAbsentFromFile()
		if serialize := in.target.Spec.SerializeNamespace; serialize != nil {
			omit = !*serialize
		}
		if omit {
			obj = obj.DeepCopy()
			obj.SetNamespace("")
		}
		return manifestreport.Project(obj)
	}
	return manifestanalyzer.Policy{
		Project: project, EditOptions: manifestreport.EditOptions(), Sweep: sweep,
	}
}

// collections are the collections the rules watch: every served, listable type an item names, in
// its source namespace, "" for every namespace, with its selector. notWatched are those the operator
// refuses: a source namespace the KubeProvider does not grant, a name without apiGroups that more
// than one group serves, and every collection of a rule that selects collections overlapping each
// other or an older rule's (refuseCollectionOverlaps in internal/watch). undiscovered are the failed
// group versions that may hold a collection an item names, so what it watches is not known.
func (in estimateInput) collections() ([]collection, []string, []string) {
	set := collectionSet{byKey: map[types.CollectionKey]*collection{}}
	var notWatched, undiscovered []string
	var held []heldCollection
	for _, wr := range olderFirst(in.rules) {
		if wr.refused {
			continue
		}
		own := collectionSet{byKey: map[types.CollectionKey]*collection{}}
		ruleNamespace := ruleNamespaceOf(wr, in.target)
		name := objectName("WatchRule", wr.rule.Namespace, wr.rule.Name)
		for i := range wr.rule.Spec.Rules {
			item := wr.rule.Spec.Rules[i]
			namespace := item.EffectiveSourceNamespace(ruleNamespace)
			if namespace == "" {
				continue
			}
			if in.allowsNamespace != nil && !in.allowsNamespace(namespace) {
				notWatched = append(notWatched, fmt.Sprintf("%s rules[%d]: the KubeProvider grants no source "+
					"namespace %q", name, i, namespace))
				continue
			}
			if namespace == configv1alpha3.SourceNamespaceWildcard {
				namespace = ""
			}
			undiscovered = append(undiscovered, in.view.hiddenFrom(item)...)
			canonical, _ := types.CanonicalLabelSelector(item.ObjectSelector) // validated when the rule was read
			notWatched = append(notWatched, in.addItem(&own, item, namespace, wr.selectors[i], canonical)...)
		}
		if reason := overlapReason(own.order, held, wr); reason != "" {
			notWatched = append(notWatched, fmt.Sprintf("%s: %s, so the operator refuses the rule", name, reason))
			continue
		}
		for _, k := range own.order {
			c := own.byKey[k]
			set.add(c.gvr, k.Namespace, c.selectors[0], k.LabelSelector)
			held = append(held, heldCollection{key: k, rule: wr})
		}
	}
	sort.Strings(undiscovered)
	return set.sorted(), notWatched, slices.Compact(undiscovered)
}

// heldCollection is a collection an admitted rule keeps, with that rule.
type heldCollection struct {
	key  types.CollectionKey
	rule *watchRule
}

// olderFirst orders the rules as the operator does when two conflict: the older creation timestamp,
// then the lower name, then namespace (selectingRule.olderThan in internal/watch).
func olderFirst(rules []*watchRule) []*watchRule {
	out := append([]*watchRule(nil), rules...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].rule.ObjectMeta, out[j].rule.ObjectMeta
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Namespace < b.Namespace
	})
	return out
}

// overlapReason says why a rule's collections cannot be watched beside those already held: two
// distinct collections that can hold one object, as the operator decides it. When the older rule is
// decided by name alone, because the file gives no creation times, the reason says the cluster's
// creation order decides.
func overlapReason(own []types.CollectionKey, held []heldCollection, rule *watchRule) string {
	for i, c := range own {
		for _, other := range own[i+1:] {
			if c != other && c.Overlaps(other) {
				return fmt.Sprintf("its items select overlapping collections, %s and %s", c, other)
			}
		}
		for _, h := range held {
			if c == h.key || !c.Overlaps(h.key) {
				continue
			}
			older := objectName("WatchRule", h.rule.rule.Namespace, h.rule.rule.Name)
			reason := fmt.Sprintf("it selects %s, which overlaps %s that %s selects", c, h.key, older)
			if h.rule.rule.CreationTimestamp.IsZero() || rule.rule.CreationTimestamp.IsZero() {
				reason += fmt.Sprintf("; the older rule keeps its collections, and with no creation times "+
					"the estimate takes %s, the lower name: in the cluster the one created first wins", older)
			}
			return reason
		}
	}
	return ""
}

// addItem adds the collections one rule item watches, and names the resources it names that the
// operator would not watch: one the cluster does not serve, and, without apiGroups, a name more than
// one group serves, which it refuses.
func (in estimateInput) addItem(set *collectionSet, item configv1alpha3.ResourceRule, namespace string,
	selector labels.Selector, canonical string,
) []string {
	byResource := map[string][]typeset.Entry{}
	for _, e := range in.view.served {
		if e.Allowed && e.Namespaced && groupAllowed(item.APIGroups, e.GVR.Group) &&
			resourceNamed(item.Resources, e.GVR.Resource) {
			byResource[e.GVR.Resource] = append(byResource[e.GVR.Resource], e)
		}
	}
	notWatched := in.view.notServed(item)
	for _, resource := range sortedKeys(byResource) {
		entries := byResource[resource]
		if len(item.APIGroups) == 0 && len(entries) > 1 {
			notWatched = append(notWatched, fmt.Sprintf("%s: %d groups serve it and the rule names no apiGroups, "+
				"so the operator refuses it", resource, len(entries)))
			continue
		}
		for _, e := range entries {
			set.add(e.GVR, namespace, selector, canonical)
		}
	}
	return notWatched
}

// sortedKeys are the keys of a map, sorted.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// collectionSet gathers collections, each with the selectors of every item that watches it.
type collectionSet struct {
	byKey map[types.CollectionKey]*collection
	order []types.CollectionKey
}

func (s *collectionSet) add(gvr schema.GroupVersionResource, namespace string, selector labels.Selector,
	canonical string,
) {
	key := types.CollectionKeyFor(gvr, namespace)
	key.LabelSelector = canonical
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
		group := ""
		if gv, err := schema.ParseGroupVersion(c.APIVersion); err == nil {
			group = gv.Group
		}
		obj := live[liveKey(group, c.Kind, c.Namespace, c.Name)]
		if obj == nil {
			continue
		}
		typ := in.resolver.resolve(c.APIVersion, c.Kind)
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

// liveKey keys a live object by group, kind, namespace and name.
func liveKey(group, kind, namespace, name string) string {
	return strings.Join([]string{group, kind, namespace, name}, "|")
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
