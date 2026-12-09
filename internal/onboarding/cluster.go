// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"errors"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/authz"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
	"github.com/ConfigButler/gitops-reverser/internal/watch"
)

// What a check reads from a cluster (design: "Resource names, and where they came from" and "The
// estimate of a first sync"). Discovery goes through the operator's own catalog and type registry,
// so a type is served, and followable, as the operator would find it. Every read is a get or a
// list, with the credential the person runs with: it may read more or less than the KubeProvider's.

// DiscoveryClient is the discovery a check reads: a cluster's, or a dump of one.
type DiscoveryClient interface {
	ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error)
}

// Cluster is a cluster a check reads.
type Cluster struct {
	// Name says which, for the report: "the cluster of kubeconfig context kind-dev", or "the
	// discovery dump api.json".
	Name string
	// Discovery is its API discovery.
	Discovery DiscoveryClient
	// Dynamic lists objects; nil for a discovery dump, which holds none.
	Dynamic dynamic.Interface
	// Reader reads the GitOps Reverser objects and namespaces the operator's admission reads; nil
	// for a discovery dump.
	Reader client.Reader
	// Captured says Discovery is a dump: what that cluster served when it was taken, nothing about
	// another cluster, or now.
	Captured bool
}

// ServedAnswer says whether the cluster serves a kind.
type ServedAnswer string

const (
	// ServedLive is a kind the connected cluster serves now, with list and watch.
	ServedLive ServedAnswer = "served"
	// ServedCaptured is a kind the cluster of a discovery dump served when the dump was taken.
	ServedCaptured ServedAnswer = "served when captured"
	// ServedNotMirrored is a kind the cluster serves and the operator does not mirror.
	ServedNotMirrored ServedAnswer = "served, not mirrored"
	// ServedNo is a kind the cluster does not serve, by discovery complete for its group: a rule for
	// it fails until its CRD is installed.
	ServedNo ServedAnswer = "not served"
	// ServedUnknown is a kind whose group's discovery failed.
	ServedUnknown ServedAnswer = "unknown"
)

// SourceDiscovery is a resource name the cluster's discovery gave, and no offline source.
const SourceDiscovery TypeSource = "cluster-discovery"

// ClusterSummary is the cluster a check read, for the report.
type ClusterSummary struct {
	Name string `json:"name"`
	// Captured says the answers come from a discovery dump.
	Captured bool `json:"captured,omitempty"`
	// Note says what the answers hold for.
	Note string `json:"note"`
}

// clusterView is a cluster as a check reads it: discovery once, through the operator's catalog.
type clusterView struct {
	c        *Cluster
	scan     typeset.Scan
	registry *typeset.Registry
	// served is the preferred top-level entry of each kind the cluster serves; versions holds every
	// group, version and kind it serves, as the operator's registry indexes them.
	served   map[schema.GroupKind]typeset.Entry
	versions map[schema.GroupVersionKind]bool
	// failedVersions are the group versions whose discovery failed.
	failedVersions map[schema.GroupVersion]bool
	// scanned and failed are the groups discovery answered for, and those it failed for.
	scanned, failed map[string]bool
	// elsewhere says why the types and objects the rules watch are in another cluster than this
	// one, "" when they are in this one, or when the KubeProvider could not be read to say.
	elsewhere string
}

// newClusterView reads the cluster's discovery. The error is a discovery that gave nothing.
func newClusterView(c *Cluster) (*clusterView, error) {
	catalog := watch.NewAPIResourceCatalog()
	if _, err := catalog.Refresh(c.Discovery); err != nil {
		return nil, err
	}
	scan, ok := catalog.Scan(types.SensitiveResourcePolicy{})
	if !ok {
		return nil, errors.New("discovery returned no API group")
	}
	v := &clusterView{
		c: c, scan: scan, registry: typeset.NewRegistry(), served: map[schema.GroupKind]typeset.Entry{},
		versions: map[schema.GroupVersionKind]bool{}, failedVersions: map[schema.GroupVersion]bool{},
		scanned: map[string]bool{}, failed: map[string]bool{},
	}
	v.registry.UpdateFromScan(scan)
	for _, gv := range scan.ScannedGroupVersions {
		v.scanned[gv.Group] = true
	}
	for _, gv := range scan.FailedGroupVersions {
		v.failed[gv.Group] = true
		v.failedVersions[gv] = true
	}
	for _, e := range scan.Entries {
		if !e.Subresource {
			v.versions[e.GVK] = true
		}
		if e.Subresource || !hasVerb(e.Verbs, "list") || !hasVerb(e.Verbs, "watch") {
			continue
		}
		gk := e.GVK.GroupKind()
		if have, seen := v.served[gk]; seen && (have.Preferred || !e.Preferred) {
			continue
		}
		v.served[gk] = e
	}
	return v, nil
}

// locateSource reads where the GitTarget's source cluster is. The KubeProvider is in this cluster, and
// what it mirrors is too only under spec.inCluster: with spec.secretRef it is the cluster of a
// kubeconfig this check does not read, and this one says nothing about its types or objects. A read
// that fails decides nothing here: the admission reads the same KubeProvider and reports it.
func (v *clusterView) locateSource(ctx context.Context, target *configv1alpha3.GitTarget) {
	if v == nil || v.c.Reader == nil || target == nil {
		return
	}
	provider := &configv1alpha3.KubeProvider{}
	if err := v.c.Reader.Get(ctx, target.KubeProviderKey(), provider); err != nil || provider.IsInCluster() {
		return
	}
	v.elsewhere = fmt.Sprintf("the KubeProvider %s mirrors the cluster its spec.secretRef names, which this "+
		"check does not read", target.KubeProviderKey())
}

// source is the view when the rules watch this cluster, nil when they watch another.
func (v *clusterView) source() *clusterView {
	if v == nil || v.elsewhere != "" {
		return nil
	}
	return v
}

// hiddenFrom names each group version whose discovery failed that may serve what a rule item names:
// the collections the item watches are then not known. An item without apiGroups takes the one group
// that serves a name, so a failed group hides nothing of a name another group serves.
func (v *clusterView) hiddenFrom(item configv1alpha3.ResourceRule) []string {
	var out []string
	for gv := range v.failedVersions {
		if !groupAllowed(item.APIGroups, gv.Group) {
			continue
		}
		var names []string
		for _, r := range item.Resources {
			if len(item.APIGroups) == 0 && r != "*" && v.knowsResource(r, nil) &&
				!v.knowsResource(r, []string{gv.Group}) {
				continue
			}
			names = append(names, r)
		}
		if len(names) > 0 {
			out = append(out, fmt.Sprintf("%s: discovery failed, so the objects a rule watches there (%s) are "+
				"unknown", gv, strings.Join(names, ", ")))
		}
	}
	return out
}

// notServed names each resource a rule item names that the cluster serves in none of its groups, by a
// discovery that failed for none of them.
func (v *clusterView) notServed(item configv1alpha3.ResourceRule) []string {
	if len(v.hiddenFrom(item)) > 0 {
		return nil
	}
	var out []string
	for _, r := range item.Resources {
		if r != "*" && !v.knowsResource(r, item.APIGroups) {
			out = append(out, r+": the cluster does not serve it, so nothing is watched until its CRD is installed")
		}
	}
	return out
}

func hasVerb(verbs []string, verb string) bool {
	for _, v := range verbs {
		if v == verb {
			return true
		}
	}
	return false
}

// summary describes the cluster for the report.
func (v *clusterView) summary() *ClusterSummary {
	s := &ClusterSummary{Name: v.c.Name, Captured: v.c.Captured}
	switch {
	case v.elsewhere != "":
		s.Note = "read for the KubeProvider and the GitBranch only: " + v.elsewhere
	case v.c.Captured:
		s.Note = "what the cluster the dump came from served when the dump was taken; nothing about " +
			"another cluster, or now, and no object"
	default:
		s.Note = "read with your credential, which may read more or less than the KubeProvider's; it holds " +
			"for the cluster as it is now"
	}
	return s
}

// annotate adds what the cluster says of a kind to its answer: served or not, and, for a kind no
// offline source names, its resource name.
func (v *clusterView) annotate(a *TypeAnswer) {
	gv, err := schema.ParseGroupVersion(a.APIVersion)
	if err != nil {
		return
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: a.Kind}
	e, ok := v.served[gk]
	switch {
	case ok && !v.versions[gv.WithKind(a.Kind)]:
		// The operator's registry indexes the full group, version and kind: another version of the
		// kind does not serve this one.
		a.Served, a.ServedDetail = ServedNo, fmt.Sprintf("the cluster serves %s as %s, not %s", a.Kind,
			e.GVK.GroupVersion(), a.APIVersion)
		if v.failedVersions[gv] {
			a.Served, a.ServedDetail = ServedUnknown, fmt.Sprintf("discovery failed for %s", a.APIVersion)
		}
	case ok:
		v.annotateServed(a, e)
	case v.failed[gv.Group]:
		a.Served = ServedUnknown
		a.ServedDetail = fmt.Sprintf("discovery failed for the group %q", gv.Group)
	default:
		a.Served = ServedNo
		a.ServedDetail = "a rule for it fails until its CRD is installed"
	}
}

// annotateServed records a kind the cluster serves in this version: mirrored or not, and the
// resource name discovery gives it when no offline source names it, or names it otherwise.
func (v *clusterView) annotateServed(a *TypeAnswer, e typeset.Entry) {
	a.Served = ServedLive
	if v.c.Captured {
		a.Served = ServedCaptured
	}
	if !e.Allowed {
		a.Served = ServedNotMirrored
		a.ServedDetail = e.PolicyReason
	}
	if a.Known && a.Resource == e.GVR.Resource && a.Namespaced == e.Namespaced {
		return
	}
	if a.Known {
		a.ServedDetail = strings.TrimPrefix(a.ServedDetail+fmt.Sprintf(
			"; the cluster names it %s, not %s as %s does", e.GVR.Resource, a.Resource, a.Source), "; ")
	} else {
		a.Source, a.SourcePath = SourceDiscovery, ""
	}
	a.Known, a.Resource, a.Namespaced, a.Reason = true, e.GVR.Resource, e.Namespaced, ""
}

// knowsResource reports a resource the cluster serves in one of groups.
func (v *clusterView) knowsResource(resource string, groups []string) bool {
	for _, e := range v.served {
		if strings.EqualFold(e.GVR.Resource, resource) && groupAllowed(groups, e.GVR.Group) {
			return true
		}
	}
	return false
}

// admit asks the operator's own admission (authz.GitTargetSourceScope) whether the KubeProvider and
// the GitBranch admit the GitTarget, and whether the KubeProvider grants every source namespace its
// rules read. allows says which source namespaces the scope grants; nil when the check read no
// object. The error is a read that failed.
func (v *clusterView) admit(ctx context.Context, target *configv1alpha3.GitTarget, rules []*watchRule) (
	CheckResult, func(string) bool, error,
) {
	c := CheckResult{Name: admissionCheckName}
	if v.c.Reader == nil {
		c.Status, c.Detail = CheckNotPerformed, "a discovery dump holds no object"
		return c, nil, nil
	}
	decision, scope, err := authz.GitTargetSourceScope(ctx, v.c.Reader, target)
	if err != nil {
		return c, nil, fmt.Errorf("read the KubeProvider, GitBranch and namespace of the GitTarget: %w", err)
	}
	if !decision.Allowed {
		c.Status, c.Detail = CheckFailed, fmt.Sprintf("%s: %s", decision.Reason, decision.Message)
		return c, func(string) bool { return false }, nil
	}
	var refused []string
	for _, ns := range sourceNamespaces(target, rules) {
		if !scope.AllowsSourceNamespace(ns) {
			refused = append(refused, ns)
		}
	}
	if len(refused) > 0 {
		c.Status = CheckFailed
		c.Detail = fmt.Sprintf("the KubeProvider %s grants no source namespace %s: the operator refuses the "+
			"rules that read it", target.KubeProviderKey(), strings.Join(quoteEach(refused), ", "))
		return c, scope.AllowsSourceNamespace, nil
	}
	c.Status = CheckPassed
	c.Detail = fmt.Sprintf("the KubeProvider %s and the GitBranch %s admit GitTargets in %s", target.KubeProviderKey(),
		target.GitBranchKey(), target.Namespace)
	return c, scope.AllowsSourceNamespace, nil
}

// admissionCheckName names the admission check.
const admissionCheckName = "the KubeProvider and GitBranch admit this GitTarget, and grant each source namespace"

// quoteEach quotes every value.
func quoteEach(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = fmt.Sprintf("%q", v)
	}
	return out
}

// sourceNamespaces are the namespaces the rules read, "*" for every one.
func sourceNamespaces(target *configv1alpha3.GitTarget, rules []*watchRule) []string {
	seen := map[string]struct{}{}
	for _, wr := range rules {
		if wr.refused {
			continue
		}
		for i := range wr.rule.Spec.Rules {
			if ns := wr.rule.Spec.Rules[i].EffectiveSourceNamespace(ruleNamespaceOf(wr, target)); ns != "" {
				seen[ns] = struct{}{}
			}
		}
	}
	return sortedSet(seen)
}

// clusterChecks are the checks only the cluster can make: performed with what the check read of
// it, and listed as not performed offline.
func clusterChecks(view *clusterView, r *CheckReport, cfg configuration) []CheckResult {
	served := CheckResult{Name: "types served by the cluster", Status: CheckNotPerformed,
		Detail: "a resource name from the built-in table or a repository CRD says nothing about the cluster"}
	admission := CheckResult{Name: "the KubeProvider and GitBranch admit this GitTarget, and grant each source " +
		"namespace", Status: CheckNotPerformed}
	labelsCheck := CheckResult{Name: "the live objects' labels, which the selectors match", Status: CheckNotPerformed,
		Detail: "coverage here reads the labels in Git"}
	owned := CheckResult{Name: "objects another applier owns, which the sweep leaves alone", Status: CheckNotPerformed}
	beyond := CheckResult{Name: "the objects each rule watches beyond the folder", Status: CheckNotPerformed}
	first := CheckResult{Name: "an estimate of the first sync", Status: CheckNotPerformed}
	if view.source() != nil {
		served = servedCheck(r.Types, view.c.Captured)
	} else if view != nil {
		served.Detail = view.elsewhere
	}
	first.Detail = r.EstimateWithheld
	if r.admission != nil {
		admission = *r.admission
	}
	if e := r.Estimate; e != nil {
		labelsCheck = labelsCheckOf(e)
		owned = ownedCheck(e, cfg.target)
		beyond = CheckResult{Name: beyond.Name, Status: CheckPassed, Detail: "none"}
		if len(e.BeyondFolder) > 0 {
			beyond.Detail = strings.Join(e.BeyondFolder, ", ")
		}
		first = CheckResult{Name: first.Name, Status: CheckPassed, Detail: estimateDetail(e)}
		if len(e.Incomplete) > 0 {
			first.Status = CheckFailed
		}
	}
	return []CheckResult{served, admission, labelsCheck, owned, beyond, first}
}

// servedCheck is whether the cluster serves every kind the folder holds.
func servedCheck(typesHeld []TypeAnswer, captured bool) CheckResult {
	c := CheckResult{Name: "types served by the cluster", Status: CheckPassed}
	if captured {
		c.Name = "types served by the cluster, when the dump was taken"
	}
	var notServed, unknown []string
	for _, t := range typesHeld {
		switch t.Served {
		case ServedNo, ServedNotMirrored:
			notServed = append(notServed, fmt.Sprintf("%s (%s): %s", t.Kind, t.APIVersion, t.Served))
		case ServedUnknown:
			unknown = append(unknown, fmt.Sprintf("%s (%s): %s", t.Kind, t.APIVersion, t.ServedDetail))
		case ServedLive, ServedCaptured:
		}
	}
	switch {
	case len(notServed) > 0:
		c.Status, c.Detail = CheckFailed, strings.Join(append(notServed, unknown...), "; ")
	case len(unknown) > 0:
		c.Status, c.Detail = CheckUnknown, strings.Join(unknown, "; ")
	default:
		c.Detail = "every kind the folder holds"
	}
	return c
}

// labelsCheckOf is whether the live labels answer the selectors as the labels in Git do.
func labelsCheckOf(e *EstimateReport) CheckResult {
	c := CheckResult{Name: "the live objects' labels, which the selectors match", Status: CheckPassed,
		Detail: "the live labels answer every selector as the labels in Git do"}
	if len(e.LiveLabels) > 0 {
		c.Status = CheckUnknown
		c.Detail = fmt.Sprintf("%d manifests' live labels answer otherwise; under \"Always\" the live labels "+
			"decide: see the estimate", len(e.LiveLabels))
	}
	return c
}

// ownedCheck is whether the estimate decided every object: an object another applier owns, in a
// folder with an applier claim, is left to the cluster.
func ownedCheck(e *EstimateReport, target *configv1alpha3.GitTarget) CheckResult {
	c := CheckResult{Name: "objects another applier owns, which the sweep leaves alone", Status: CheckPassed}
	switch {
	case target == nil || target.Spec.ApplierClaimRef == nil:
		c.Detail = "the GitTarget names no applier claim, so the sync excludes no object"
	case len(e.Undecided) > 0:
		c.Status = CheckUnknown
		c.Detail = fmt.Sprintf("%d objects an applier owns are not decided by the estimate", len(e.Undecided))
	default:
		c.Detail = "no listed object carries another applier's ownership"
	}
	return c
}

// estimateDetail says what the first sync under "Always" does, in counts.
func estimateDetail(e *EstimateReport) string {
	if len(e.Estimates) == 0 {
		return ""
	}
	a := e.Estimates[0]
	docs := func(files []FileEstimate) int {
		n := 0
		for _, f := range files {
			n += len(f.Documents)
		}
		return n
	}
	text := fmt.Sprintf("under \"Always\": %s removed in %s, %s changed in %s, %s added",
		plural(docs(a.Removals), "document"), plural(len(a.Removals), "file"), plural(docs(a.Changes), "document"),
		plural(len(a.Changes), "file"), plural(len(a.Additions), "object"))
	if len(e.Incomplete) > 0 {
		text += fmt.Sprintf("; incomplete: %s could not be read", plural(len(e.Incomplete), "collection"))
	}
	return text
}
