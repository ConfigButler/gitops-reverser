// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// CoverageAnswer says which rule, if any, covers a manifest. Offline it is a fact about the labels in
// Git: the operator selects by the live object's labels, which can differ.
type CoverageAnswer string

const (
	// CoverageSelected is a manifest in a watched collection whose labels in Git match the selector.
	CoverageSelected CoverageAnswer = "selected"
	// CoverageNotSelected is a manifest in a watched collection whose labels in Git do not match the
	// selector: under "Always" its document may be removed.
	CoverageNotSelected CoverageAnswer = "not-selected"
	// CoverageOutside is a manifest no rule watches the type or namespace of: kept, never updated.
	CoverageOutside CoverageAnswer = "outside"
	// CoverageUnknown is a manifest this check lacks the evidence for: its kind has no resource
	// name, it has no namespace, or a kustomize build decides what it becomes.
	CoverageUnknown CoverageAnswer = "unknown"
)

// ManifestCoverage is the coverage of one manifest of the folder.
type ManifestCoverage struct {
	Path          string `json:"path"`
	DocumentIndex int    `json:"documentIndex"`
	APIVersion    string `json:"apiVersion"`
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name"`
	// Labels are the labels in Git, which the live object's may differ from.
	Labels map[string]string `json:"labels,omitempty"`
	Answer CoverageAnswer    `json:"answer"`
	// Rules names the rule items whose collection holds the manifest: "WatchRule ns/name rules[i]".
	Rules []string `json:"rules,omitempty"`
	// Effect is what the sync does with the document under the GitTarget's prune mode.
	Effect string `json:"effect,omitempty"`
	// PruneSensitive marks an answer whose effect the prune mode "Always" changes, under that mode.
	PruneSensitive bool `json:"pruneSensitive,omitempty"`
	// Reason says why the answer is unknown or outside.
	Reason string `json:"reason,omitempty"`
	// NotRendered says the folder holds the document and its build does not render it: the sweep
	// leaves it alone, whatever the rules say.
	NotRendered bool `json:"notRendered,omitempty"`
}

// coverageInput is what the coverage decision reads.
type coverageInput struct {
	store     *manifestanalyzer.ManifestStore
	files     map[string][]byte
	target    *configv1alpha3.GitTarget
	rules     []*watchRule
	resolver  *typeResolver
	pruneMode configv1alpha3.PruneMode
}

// coverage answers every manifest of the folder, sorted by file and document.
func coverage(in coverageInput) []ManifestCoverage {
	locations := in.store.DocumentLocations()
	declared := declaredNamespace(in.target, in.rules)
	var out []ManifestCoverage
	for _, fm := range in.store.FilesByPath {
		for _, dm := range fm.Documents {
			if in.store.IsDuplicate(dm) {
				continue // refused by the folder checks; the first copy answers for the identity
			}
			ref := locations[dm]
			out = append(out, in.answer(dm, ref, declared))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].DocumentIndex < out[j].DocumentIndex
	})
	return out
}

// answer decides one manifest.
func (in coverageInput) answer(
	dm *manifestanalyzer.DocumentModel,
	ref manifestanalyzer.RecordRef,
	declared string,
) ManifestCoverage {
	id := dm.ManifestIdentity
	c := ManifestCoverage{
		Path: ref.FilePath, DocumentIndex: ref.DocumentIndex,
		APIVersion: id.APIVersion, Kind: id.Kind, Namespace: id.Namespace, Name: id.Name,
		Labels: gitLabels(in.files[ref.FilePath], ref.DocumentIndex),
	}
	if in.store.ListedByKustomization(ref.FilePath) {
		c.Answer = CoverageUnknown
		c.Reason = "a kustomize build renders it, and this check does not read the build's output: " +
			"its namespace, name and labels after the build are unknown"
		if !in.store.Renders(ref.FilePath, id.Kind, id.Name) {
			c.NotRendered = true
			c.Reason = "the folder's build does not render it, so the sweep leaves it alone"
		}
		return c
	}
	typ := in.resolver.resolve(id.APIVersion, id.Kind)
	switch {
	case !typ.Known:
		c.Answer, c.Reason = CoverageUnknown, "its kind has no known resource name: "+typ.Reason
		return c
	case !typ.Namespaced:
		c.Answer = CoverageOutside
		c.Reason = "a cluster-scoped type: a WatchRule selects namespaced types only, and a ClusterWatchRule " +
			"can watch it"
		c.Effect = effect(c.Answer, in.pruneMode)
		return c
	}
	namespace := id.Namespace
	if namespace == "" {
		namespace = declared
	}
	if namespace == "" {
		c.Answer = CoverageUnknown
		c.Reason = "it has no namespace and the folder sets none: the applier decides it"
		return c
	}
	c.Namespace = namespace
	in.match(&c, typ, namespace)
	c.Effect = effect(c.Answer, in.pruneMode)
	c.PruneSensitive = in.pruneMode == configv1alpha3.PruneAlways &&
		(c.Answer == CoverageSelected || c.Answer == CoverageNotSelected)
	return c
}

// match decides the manifest against every rule item that is not refused.
func (in coverageInput) match(c *ManifestCoverage, typ TypeAnswer, namespace string) {
	group := ""
	if gv, err := schema.ParseGroupVersion(typ.APIVersion); err == nil {
		group = gv.Group
	}
	var m ruleMatches
	for _, wr := range in.rules {
		if !wr.refused {
			m.add(wr, ruleNamespaceOf(wr, in.target), group, typ.Resource, namespace, labels.Set(c.Labels))
		}
	}
	switch {
	case len(m.selected) > 0:
		c.Answer, c.Rules = CoverageSelected, m.selected
	case len(m.collected) > 0:
		c.Answer, c.Rules = CoverageNotSelected, m.collected
		c.Reason = "its labels in Git do not match the selector; the live object's labels decide"
	case len(m.unknownNamespace) > 0:
		c.Answer, c.Rules = CoverageUnknown, m.unknownNamespace
		c.Reason = "the WatchRule names no namespace, so it watches the one it is applied into: " +
			"set metadata.namespace on the WatchRule or the GitTarget"
	default:
		c.Answer = CoverageOutside
		c.Reason = fmt.Sprintf("no rule watches %s in %q", typ.Resource, namespace)
	}
}

// ruleMatches are the rule items whose collection holds a manifest, by name: selected are those
// whose selector its labels in Git match, and unknownNamespace those whose namespace the file does
// not say.
type ruleMatches struct {
	selected, collected, unknownNamespace []string
}

// add records the items of one rule that watch the manifest's type, in its namespace.
func (m *ruleMatches) add(wr *watchRule, ruleNamespace, group, resource, namespace string, set labels.Set) {
	for i := range wr.rule.Spec.Rules {
		item := wr.rule.Spec.Rules[i]
		if !groupAllowed(item.APIGroups, group) || !resourceNamed(item.Resources, resource) {
			continue
		}
		name := fmt.Sprintf("%s rules[%d]", objectName("WatchRule", wr.rule.Namespace, wr.rule.Name), i)
		source := item.EffectiveSourceNamespace(ruleNamespace)
		switch {
		case source == "":
			m.unknownNamespace = append(m.unknownNamespace, name)
			continue
		case source != configv1alpha3.SourceNamespaceWildcard && source != namespace:
			continue
		}
		m.collected = append(m.collected, name)
		if wr.selectors[i] == nil || wr.selectors[i].Matches(set) {
			m.selected = append(m.selected, name)
		}
	}
}

// ruleNamespaceOf is the namespace a WatchRule lives in: its own, or, left out, the GitTarget's,
// since a rule names a GitTarget in its own namespace.
func ruleNamespaceOf(wr *watchRule, target *configv1alpha3.GitTarget) string {
	if wr.rule.Namespace != "" {
		return wr.rule.Namespace
	}
	return target.Namespace
}

// resourceNamed reports whether a rule item's resources name the plural resource: exactly, case
// ignored, or by "*".
func resourceNamed(resources []string, resource string) bool {
	for _, r := range resources {
		if r == "*" || strings.EqualFold(r, resource) {
			return true
		}
	}
	return false
}

// effect says what the sync does with a document of the answer under mode.
func effect(answer CoverageAnswer, mode configv1alpha3.PruneMode) string {
	switch answer {
	case CoverageSelected:
		switch mode {
		case configv1alpha3.PruneAlways:
			return "mirrored; its document may be removed when the live object is gone"
		case configv1alpha3.PruneNever:
			return "mirrored; never removed"
		case configv1alpha3.PruneOnEvent:
			return "mirrored"
		default:
			return "mirrored"
		}
	case CoverageNotSelected:
		if mode == configv1alpha3.PruneAlways {
			return "may be removed, if the live object is not in the selected collection"
		}
		return "kept"
	case CoverageOutside:
		return "kept, never updated"
	case CoverageUnknown:
		return ""
	default:
		return ""
	}
}

// declaredNamespace is the namespace of a namespace-less document in a folder the GitTarget declares
// namespace-free (spec.serializeNamespace: false): the one source namespace its rules reach. It is
// empty when the folder keeps namespaces, or when the rules reach none or more than one, which the
// operator refuses.
func declaredNamespace(target *configv1alpha3.GitTarget, rules []*watchRule) string {
	if target.Spec.SerializeNamespace == nil || *target.Spec.SerializeNamespace {
		return ""
	}
	reached := map[string]struct{}{}
	for _, wr := range rules {
		if wr.refused {
			continue
		}
		ruleNamespace := ruleNamespaceOf(wr, target)
		for i := range wr.rule.Spec.Rules {
			reached[wr.rule.Spec.Rules[i].EffectiveSourceNamespace(ruleNamespace)] = struct{}{}
		}
	}
	if len(reached) != 1 {
		return ""
	}
	for ns := range reached {
		if ns != configv1alpha3.SourceNamespaceWildcard {
			return ns
		}
	}
	return ""
}

// gitLabels are the labels a document carries in Git.
func gitLabels(content []byte, index int) map[string]string {
	body, ok := manifestedit.DocumentBody(content, index)
	if !ok {
		return nil
	}
	var doc struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return nil
	}
	return doc.Metadata.Labels
}

// RuleScope is what one rule item watches, for the report.
type RuleScope struct {
	Index int `json:"index"`
	// APIGroups and Resources are as the item names them.
	APIGroups []string `json:"apiGroups,omitempty"`
	Resources []string `json:"resources"`
	// SourceNamespace is the namespace the item watches, "*" for every one, empty when the file does
	// not say.
	SourceNamespace string `json:"sourceNamespace,omitempty"`
	// Selector is the item's canonical objectSelector, empty for every object.
	Selector string `json:"selector,omitempty"`
	// UnknownResources are the resource names no known type has: a typo, or a type only the
	// cluster can name.
	UnknownResources []string `json:"unknownResources,omitempty"`
}

// scopes lists what each item of a rule watches.
func scopes(wr *watchRule, target *configv1alpha3.GitTarget, resolver *typeResolver) []RuleScope {
	ruleNamespace := ruleNamespaceOf(wr, target)
	out := make([]RuleScope, 0, len(wr.rule.Spec.Rules))
	for i := range wr.rule.Spec.Rules {
		item := wr.rule.Spec.Rules[i]
		s := RuleScope{
			Index: i, APIGroups: item.APIGroups, Resources: item.Resources,
			SourceNamespace: item.EffectiveSourceNamespace(ruleNamespace),
		}
		if !wr.refused {
			s.Selector, _ = types.CanonicalLabelSelector(item.ObjectSelector)
		}
		for _, r := range item.Resources {
			if r != "*" && !resolver.knowsResource(r, item.APIGroups) {
				s.UnknownResources = append(s.UnknownResources, r)
			}
		}
		out = append(out, s)
	}
	return out
}
