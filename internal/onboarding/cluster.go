// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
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
	// Dynamic lists and gets objects; nil for a discovery dump, which holds none.
	Dynamic dynamic.Interface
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
	// served is the preferred top-level entry of each kind the cluster serves.
	served map[schema.GroupKind]typeset.Entry
	// scanned and failed are the groups discovery answered for, and those it failed for.
	scanned, failed map[string]bool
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
		scanned: map[string]bool{}, failed: map[string]bool{},
	}
	v.registry.UpdateFromScan(scan)
	for _, gv := range scan.ScannedGroupVersions {
		v.scanned[gv.Group] = true
	}
	for _, gv := range scan.FailedGroupVersions {
		v.failed[gv.Group] = true
	}
	for _, e := range scan.Entries {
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
	if v.c.Captured {
		s.Note = "what the cluster the dump came from served when the dump was taken; nothing about " +
			"another cluster, or now, and no object"
	} else {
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
	case ok:
		a.Served = ServedLive
		if v.c.Captured {
			a.Served = ServedCaptured
		}
		if !e.Allowed {
			a.Served = ServedNotMirrored
			a.ServedDetail = e.PolicyReason
		}
		if !a.Known || a.Resource != e.GVR.Resource || a.Namespaced != e.Namespaced {
			if a.Known {
				a.ServedDetail = strings.TrimPrefix(a.ServedDetail+fmt.Sprintf(
					"; the cluster names it %s, not %s as %s does", e.GVR.Resource, a.Resource, a.Source), "; ")
			} else {
				a.Source, a.SourcePath = SourceDiscovery, ""
			}
			a.Known, a.Resource, a.Namespaced, a.Reason = true, e.GVR.Resource, e.Namespaced, ""
		}
	case v.failed[gv.Group]:
		a.Served = ServedUnknown
		a.ServedDetail = fmt.Sprintf("discovery failed for the group %q", gv.Group)
	default:
		a.Served = ServedNo
		a.ServedDetail = "a rule for it fails until its CRD is installed"
	}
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

// admission checks that the KubeProvider and the GitBranch admit the GitTarget, and that the
// KubeProvider grants every source namespace its rules read. It reads both objects and the
// GitTarget's namespace from the cluster, as the operator reads them from the control cluster.
func (v *clusterView) admission(ctx context.Context, target *configv1alpha3.GitTarget,
	rules []*watchRule,
) CheckResult {
	c := CheckResult{Name: "the KubeProvider and GitBranch admit this GitTarget, and grant each source namespace"}
	if v.c.Dynamic == nil {
		c.Status, c.Detail = CheckNotPerformed, "a discovery dump holds no object"
		return c
	}
	nsLabels, err := v.namespaceLabels(ctx, target.Namespace)
	if err != nil {
		c.Status, c.Detail = CheckUnknown, err.Error()
		return c
	}
	var failures []string
	provider := &configv1alpha3.KubeProvider{}
	providerKey := target.KubeProviderKey()
	if err := v.get(ctx, "kubeproviders", "KubeProvider", providerKey, provider); err != nil {
		c.Status, c.Detail = CheckUnknown, err.Error()
		return c
	}
	scope, err := provider.AdmitsGitTarget(k8stypes.NamespacedName{Namespace: target.Namespace, Name: target.Name},
		nsLabels)
	switch {
	case err != nil:
		failures = append(failures, err.Error())
	case !scope.Admitted:
		failures = append(failures, fmt.Sprintf("the KubeProvider %s admits %s, not %s", providerKey,
			provider.DescribeAllowedGitTargets(), target.Namespace))
	default:
		for _, ns := range sourceNamespaces(target, rules) {
			if !scope.AllowsSourceNamespace(ns) {
				failures = append(failures, fmt.Sprintf("the KubeProvider %s grants no source namespace %q",
					providerKey, ns))
			}
		}
	}
	branch := &configv1alpha3.GitBranch{}
	branchKey := target.GitBranchKey()
	if err := v.get(ctx, "gitbranches", "GitBranch", branchKey, branch); err != nil {
		failures = append(failures, err.Error())
	} else if admitted, err := branch.AdmitsGitTarget(target.Namespace, nsLabels); err != nil || !admitted {
		failures = append(failures, fmt.Sprintf("the GitBranch %s admits %s, not %s", branchKey,
			branch.DescribeAllowedGitTargets(), target.Namespace))
	}
	if len(failures) > 0 {
		c.Status, c.Detail = CheckFailed, strings.Join(failures, "; ")
		return c
	}
	c.Status = CheckPassed
	c.Detail = fmt.Sprintf("the KubeProvider %s and the GitBranch %s admit GitTargets in %s", providerKey, branchKey,
		target.Namespace)
	return c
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

// namespaceLabels reads the labels of a namespace.
func (v *clusterView) namespaceLabels(ctx context.Context, name string) (map[string]string, error) {
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	obj, err := v.c.Dynamic.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the namespace %s: %w", name, err)
	}
	return obj.GetLabels(), nil
}

// get reads one GitOps Reverser object, of resource and kind, into out.
func (v *clusterView) get(ctx context.Context, resource, kind string, key k8stypes.NamespacedName, out any) error {
	gvr := configv1alpha3.GroupVersion.WithResource(resource)
	obj, err := v.c.Dynamic.Resource(gvr).Namespace(key.Namespace).Get(ctx, key.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("the %s %s is not in the cluster", kind, key)
	}
	if err != nil {
		return fmt.Errorf("read the %s %s: %w", kind, key, err)
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, out)
}

// clusterChecks are the checks only the cluster can make: performed with what the check read of
// it, and listed as not performed offline.
func clusterChecks(ctx context.Context, view *clusterView, r *CheckReport, cfg configuration) []CheckResult {
	served := CheckResult{Name: "types served by the cluster", Status: CheckNotPerformed,
		Detail: "a resource name from the built-in table or a repository CRD says nothing about the cluster"}
	admission := CheckResult{Name: "the KubeProvider and GitBranch admit this GitTarget, and grant each source " +
		"namespace", Status: CheckNotPerformed}
	labelsCheck := CheckResult{Name: "the live objects' labels, which the selectors match", Status: CheckNotPerformed,
		Detail: "coverage here reads the labels in Git"}
	owned := CheckResult{Name: "objects another applier owns, which the sweep leaves alone", Status: CheckNotPerformed}
	beyond := CheckResult{Name: "the objects each rule watches beyond the folder", Status: CheckNotPerformed}
	first := CheckResult{Name: "an estimate of the first sync", Status: CheckNotPerformed}
	if view != nil {
		served = servedCheck(r.Types, view.c.Captured)
		if cfg.target != nil {
			admission = view.admission(ctx, cfg.target, cfg.rules)
		}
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
		text += fmt.Sprintf("; incomplete: %s could not be listed", plural(len(e.Incomplete), "collection"))
	}
	return text
}
