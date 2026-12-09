// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"sort"
	"strings"
)

// What a commit arriving from the remote does to the appliers a cluster runs from this tree
// (docs/future/dependency-graph-plan-and-backlog.md, step 5). An applier the commit affects applies
// the new revision, and an apply writes everything the applier applies, not only what changed: a
// commit to one folder makes an applier that also applies another overwrite that folder's live
// edits with what Git holds.

// ApplyScope is what an applier's apply writes over on its cluster: the objects it applies, by
// identity, and every node that becomes one of them.
type ApplyScope struct {
	// Objects are the objects it applies, "<Kind>.<group>|<namespace>|<name>" ("<Kind>" for the
	// core group), each with the applied node that stands for it.
	Objects map[string]string
	// Nodes are the applied nodes and the documents and rendered objects that produce them: an
	// edit of one of them is an edit of what the applier applies.
	Nodes map[string]struct{}
}

// Holds names what of nodes the scope holds, in sorted order of nodes, or "" when it holds none.
func (s ApplyScope) Holds(nodes map[string]struct{}) string {
	var held []string
	for n := range nodes {
		if _, ok := s.Nodes[n]; ok {
			held = append(held, n)
		}
	}
	if len(held) == 0 {
		return ""
	}
	sort.Strings(held)
	return held[0]
}

// Overwrites names the applied node of an object the scope applies, by its identity as
// ObjectIdentity spells it, or "" when it applies none. An object applied without a namespace
// matches the identity in any namespace: what namespace it lands in is the cluster's.
func (s ApplyScope) Overwrites(identity string) string {
	if a, ok := s.Objects[identity]; ok {
		return a
	}
	kind, rest, _ := strings.Cut(identity, "|")
	_, name, _ := strings.Cut(rest, "|")
	return s.Objects[kind+"||"+name]
}

// ObjectIdentity spells an object's identity as ApplyScope keys it: its kind qualified by its
// group (the part of apiVersion before the slash), its namespace and its name.
func ObjectIdentity(apiVersion, kind, namespace, name string) string {
	if group, _, ok := strings.Cut(apiVersion, "/"); ok {
		kind += "." + group
	}
	return kind + "|" + namespace + "|" + name
}

// ApplyScope is what the binding's deployers apply in g, and what produces it.
func (g *Graph) ApplyScope(b Binding) ApplyScope {
	scope := ApplyScope{Objects: map[string]string{}, Nodes: map[string]struct{}{}}
	for _, a := range b.Applies {
		scope.Nodes[a] = struct{}{}
		if id, ok := appliedIdentity(a); ok {
			scope.Objects[id] = a
		}
		if fault(faultScopeWithoutProducers) {
			continue
		}
		for _, p := range g.Sources(a, EdgeProduces) {
			scope.Nodes[p] = struct{}{}
		}
	}
	return scope
}

// appliedIdentity reads the object's identity off an applied node ID,
// "applied:<deployer chain>|<Kind.group>|<namespace>|<name>".
func appliedIdentity(id string) (string, bool) {
	key, ok := cutKind(id, KindApplied)
	if !ok {
		return "", false
	}
	parts := strings.Split(key, "|")
	if len(parts) <= identityParts {
		return "", false
	}
	return strings.Join(parts[len(parts)-identityParts:], "|"), true
}

// identityParts is how many "|"-separated parts end an applied node ID: kind, namespace and name.
const identityParts = 3

// IncomingApplier is what a change does to one applier of Options.Appliers.
type IncomingApplier struct {
	Applier Applier
	// Deployers are the deployers it binds in the trees before and after the change, sorted.
	Deployers []string
	// Affected says the applier applies the change: it reaches a deployer the applier binds, the
	// applier is unheld and applies every revision the moment it arrives, or the tree cannot say.
	Affected bool
	// Why names the deployer reached, or why the applier is affected without one.
	Why string
	// Scope is what its apply overwrites, in the trees before and after the change. Empty when it
	// is not affected.
	Scope ApplyScope
	// Unknown says why Scope may miss something: the binding is not proven in one of the trees. A
	// caller takes everything as its scope.
	Unknown []Gap
}

// Incoming is what a change does to each applier the graphs were built with: reached is what the
// change reaches (Settle over before and after), and before and after are the graphs of the trees
// on either side of it, built with the same options. An applier is affected when the change reaches
// a deployer it binds in either tree, when no claim holds it (it applies every revision of its
// source), and when either tree cannot bind it. Its scope is the union of what it applies in both
// trees: the apply of the new revision overwrites what it applies after the change, and an object
// the change takes out of it is pruned, which overwrites a live edit as surely.
func Incoming(reached []string, before, after *Graph) []IncomingApplier {
	hit := setOfStrings(reached)
	graphs := []*Graph{before, after}
	if fault(faultIncomingBeforeOnly) {
		graphs = graphs[:1]
	}
	out := make([]IncomingApplier, 0, len(before.st.opts.Appliers))
	for _, a := range before.st.opts.Appliers {
		out = append(out, incomingFor(a, graphs, hit))
	}
	return out
}

// incomingFor is what a change reaching hit does to the applier a, bound in each of graphs.
func incomingFor(a Applier, graphs []*Graph, hit map[string]struct{}) IncomingApplier {
	in := IncomingApplier{Applier: a}
	bindings := make([]Binding, 0, len(graphs))
	for _, g := range graphs {
		b := g.Bind(a)
		bindings = append(bindings, b)
		in.Unknown = append(in.Unknown, b.Unknown...)
		in.Deployers = append(in.Deployers, b.Deployers...)
		if dep, ok := firstHit(b.Deployers, hit); ok && in.Why == "" {
			in.Affected, in.Why = true, "the change reaches "+g.DeployerName(dep)
		}
	}
	in.Unknown = distinctGaps(in.Unknown)
	in.Deployers = dedupeSorted(sortedCopy(in.Deployers))
	switch {
	case len(in.Unknown) > 0:
		in.Affected = true
		in.Why = fmt.Sprintf("what %s %s/%s applies is not known: %s", a.Kind, a.Namespace, a.Name,
			in.Unknown[0].Reason)
	case !a.Held && !in.Affected && !fault(faultUnheldOnlyWhenReached):
		in.Affected = true
		in.Why = fmt.Sprintf("%s %s/%s is held by no claim, and applies every revision the moment it arrives",
			a.Kind, a.Namespace, a.Name)
	}
	if in.Affected {
		in.Scope = ApplyScope{Objects: map[string]string{}, Nodes: map[string]struct{}{}}
		for i, b := range bindings {
			in.Scope.add(graphs[i].ApplyScope(b))
		}
	}
	return in
}

// firstHit is the first of nodes that hit holds.
func firstHit(nodes []string, hit map[string]struct{}) (string, bool) {
	for _, n := range nodes {
		if _, ok := hit[n]; ok {
			return n, true
		}
	}
	return "", false
}

// add adds another scope's objects and nodes to s.
func (s ApplyScope) add(other ApplyScope) {
	for id, n := range other.Objects {
		s.Objects[id] = n
	}
	for n := range other.Nodes {
		s.Nodes[n] = struct{}{}
	}
}

// boundTo reports whether the applier binds the deployer in either tree.
func (in IncomingApplier) boundTo(dep string) bool {
	i := sort.SearchStrings(in.Deployers, dep)
	return i < len(in.Deployers) && in.Deployers[i] == dep
}
