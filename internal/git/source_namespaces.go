// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"sort"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// resolveSourceNamespaces returns the source namespaces that reach a GitTarget, as
// docs/layout/model.md defines the set: the namespace each rules[] item of every WatchRule pointing
// at it watches, which is the WatchRule's own when the item names none. A target no WatchRule points
// at is reached by its own namespace. It reads the config cluster and nothing else — no scan, no
// repository state.
//
// Three things it deliberately is not:
//
//   - It is not an authorization fence. GitTarget.spec.allowedSourceNamespaces used to be one —
//     who MAY write here — and this has always been a question about what the folder MEANS. They
//     were computed from different inputs, which is why deleting that field left this untouched.
//   - It does not read ClusterWatchRules. Those watch cluster-scoped resources, which have no
//     namespace to contribute.
//   - It does not enumerate a wildcard. A rules[] item naming "*" makes the set unknowable from the
//     spec, so it is reported as such (wildcard=true) and the caller refuses rather than expands.
//     That held under the old reading of "*" (every namespace the target's policy admitted) and it
//     holds under the current one (every namespace the credential can read): neither is provably a
//     single namespace from the spec, which is all any caller of this needs.
//
// A rule that cannot be listed is an error, never an empty set: silently reading "one namespace"
// off a failed List is how a fence becomes a no-op.
func resolveSourceNamespaces(
	ctx context.Context,
	c client.Client,
	target *v1alpha3.GitTarget,
) ([]string, bool, error) {
	var rules v1alpha3.WatchRuleList
	if err := c.List(ctx, &rules, client.InNamespace(target.Namespace)); err != nil {
		return nil, false, fmt.Errorf("failed to list WatchRules for GitTarget %s/%s: %w",
			target.Namespace, target.Name, err)
	}

	namespaces, wildcard := SourceNamespacesOf(target, rules.Items)
	return namespaces, wildcard, nil
}

// SourceNamespacesOf is the decision of resolveSourceNamespaces over WatchRules already read: the
// source namespaces that reach target, sorted, and whether a rule names "*". The onboarding CLI asks
// it about the rules of a file, so its check and the writer cannot count them differently.
func SourceNamespacesOf(target *v1alpha3.GitTarget, rules []v1alpha3.WatchRule) ([]string, bool) {
	wildcard, ruled := false, false
	seen := map[string]struct{}{}
	for i := range rules {
		rule := &rules[i]
		if rule.Spec.GitTargetRef.Name != target.Name {
			continue
		}
		ruled = true
		for _, item := range rule.Spec.Rules {
			if item.IsSourceNamespaceWildcard() {
				wildcard = true
				continue
			}
			seen[item.EffectiveSourceNamespace(rule.Namespace)] = struct{}{}
		}
	}

	// Without a rule the folder may hold documents already, and they belong to some namespace: the
	// target's own, which a rule naming no sourceNamespace would watch.
	if !ruled {
		seen[target.Namespace] = struct{}{}
	}

	namespaces := make([]string, 0, len(seen))
	for ns := range seen {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	return namespaces, wildcard
}
