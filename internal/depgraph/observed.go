// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// An applier the tree does not declare: an object somebody created by hand, or one another
// repository or a platform team's cluster holds. A claim that read it says what it applies and how
// (Applier.Declaration), and the graph draws it from that as it draws a declared one: the same path,
// transforms and gaps. A declaration in the tree comes first, so nothing is drawn twice: one that runs
// whatever was observed (declares), and one another observed applier applies (coversObserved).

// observedEntry begins the key of the entry of an applier drawn from what its cluster runs.
const observedEntry = "observed:"

// observedDecl is the node an observed applier is drawn from: the applier itself.
func observedDecl(a Applier) string { return string(KindApplier) + ":" + a.nodeKey() }

// observedObject is the object a claim read, nil when it read none, or not one a deployer is.
func observedObject(a Applier) *unstructured.Unstructured {
	if a.Declaration == "" || fault(faultObservedNotDrawn) {
		return nil
	}
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(a.Declaration), &obj.Object); err != nil || obj.Object == nil {
		return nil
	}
	if applierKindOf(obj) != a.Kind || obj.GetNamespace() != a.Namespace || obj.GetName() != a.Name {
		return nil
	}
	return obj
}

// declares is the applier an instance of the tree declares, as Applier.nodeKey spells it with its
// path, "" for an instance that declares none, or that runs because of an observed applier: what the
// tree declares must not depend on what is drawn for want of a declaration.
func declares(f *frag) string {
	if f == nil || f.in == nil || f.in.obj == nil || strings.HasPrefix(f.in.entry, observedEntry) {
		return ""
	}
	return declaredKey(f.in.obj)
}

// declaredKey is the applier an object declares, as Applier.nodeKey spells it with its path, "" for an
// object that declares none.
func declaredKey(obj *unstructured.Unstructured) string {
	dir := appliesDir(obj)
	if dir == "" {
		return ""
	}
	return Applier{
		Kind: applierKindOf(obj), Namespace: obj.GetNamespace(), Name: obj.GetName(), Path: dir,
	}.nodeKey()
}

// coversObserved records the applier that in is, when an observed applier applies in from a declaration
// of the tree. The entry drawn from what that applier's own claim read is then not kept (keptEntries), as
// a document is no entry once a deployer applies it. It does not count in declares: the declaration runs
// only while the observed applier above it is drawn.
func (b *builder) coversObserved(in instance) {
	if !strings.HasPrefix(in.entry, observedEntry) || isObserved(in.decl) {
		return
	}
	if key := declaredKey(in.obj); key != "" {
		b.cur.f.covers = append(b.cur.f.covers, coverRec{
			key: string(KindApplier) + ":" + key, entry: in.entry, chain: in.chain, by: []string{in.decl},
		})
	}
}

// countDeclared moves the count of the instances declaring an applier from the instance replaced to
// the one replacing it.
func (b *builder) countDeclared(old, next *frag) {
	before, after := declares(old), declares(next)
	if before == after {
		return
	}
	if after != "" {
		b.s.declared = b.s.declared.set(after, b.s.declared.at(after)+1)
	}
	if before == "" {
		return
	}
	if n := b.s.declared.at(before) - 1; n > 0 {
		b.s.declared = b.s.declared.set(before, n)
	} else {
		b.s.declared = b.s.declared.del(before)
	}
}

// updateObserved draws each observed applier the tree does not declare from what its cluster runs,
// and takes away the ones it declares now, or that are no longer observed.
func (b *builder) updateObserved() {
	want := b.undeclared()
	for _, key := range sortedKeys(b.observedBefore()) {
		if _, kept := want[key]; !kept {
			b.replaceEntry(key, nil)
		}
	}
	for _, key := range sortedKeys(want) {
		in := want[key]
		old := b.s.frags.at(fragEntry + key)
		if old != nil && len(old.insts) == 1 && old.insts[0].sig == in.sig {
			continue
		}
		b.replaceEntry(key, b.drawFrag(fragEntry+key, old, func(e *frag) {
			// After the entries of the tree: of two entries that apply each other, both are kept.
			e.order = "2\x00" + key
			e.insts = []instance{in}
		}))
	}
	b.updateInstances()
}

// observedBefore are the entries of observed appliers the options before drew.
func (b *builder) observedBefore() map[string]struct{} {
	out := map[string]struct{}{}
	for _, a := range b.old.opts.Appliers {
		for n := 1; b.s.frags.has(fragEntry + observedKey(a, n)); n++ {
			out[observedKey(a, n)] = struct{}{}
		}
	}
	return out
}

// observedKey is the entry of the nth declaration observed for an applier of one name and path: two
// clusters may each run their own.
func observedKey(a Applier, n int) string {
	if n == 1 {
		return observedEntry + a.nodeKey()
	}
	return fmt.Sprintf("%s%s (%d)", observedEntry, a.nodeKey(), n)
}

// undeclared are the instances of the observed appliers the tree does not declare, by entry.
func (b *builder) undeclared() map[string]instance {
	byNode := map[string]map[string]Applier{}
	for _, a := range b.s.opts.Appliers {
		if a.Declaration == "" || a.Path == "" || b.s.declared.at(a.nodeKey()) > 0 {
			continue
		}
		if byNode[a.nodeKey()] == nil {
			byNode[a.nodeKey()] = map[string]Applier{}
		}
		byNode[a.nodeKey()][a.Declaration] = a
	}
	out := map[string]instance{}
	for _, node := range sortedKeys(byNode) {
		n := 0
		for _, declaration := range sortedKeys(byNode[node]) {
			a := byNode[node][declaration]
			obj := observedObject(a)
			if obj == nil {
				continue
			}
			n++
			key := observedKey(a, n)
			out[key] = withSig(instance{
				chain: key + " > " + identity(obj), entry: key, decl: observedDecl(a), obj: obj,
				idents: []string{identity(obj)},
			})
		}
	}
	return out
}

// carriesItsObject reports an instance whose declaration is no object of the tree: what its parent
// applies, or what its cluster runs. The instance holds the object itself.
func carriesItsObject(decl string) bool {
	return strings.HasPrefix(decl, string(KindApplied)+":") || isObserved(decl)
}

// isObserved reports the declaration of an applier drawn from what its cluster runs.
func isObserved(decl string) bool { return strings.HasPrefix(decl, string(KindApplier)+":") }

// bindsTo reports whether a deployer the node of an applier leads to is that applier's. One drawn from
// what a cluster runs is only the applier's whose claim read that very object: two clusters may run an
// applier of one name and path, each its own, and what one's claim read says nothing of the other.
func (g *Graph) bindsTo(a Applier, dep string) bool {
	if !g.observedDeployer(dep) {
		return true
	}
	read, drawn := observedObject(a), g.DeployerObject(dep)
	return read != nil && drawn != nil && contentDigest(read) == contentDigest(drawn)
}

// observedDeployer reports a deployer drawn from what its cluster runs.
func (g *Graph) observedDeployer(dep string) bool {
	for _, e := range g.inEdges(dep) {
		if e.Kind == EdgeProduces && isObserved(e.From) {
			return true
		}
	}
	return false
}

// whenFields are the fields of an applier's spec that decide when it applies, not what: GitOps Reverser
// itself writes the first two for every apply, and a declaration that followed them would have the
// graph draw the applier again each time.
func whenFields() []string {
	return []string{"suspend", "syncPolicy", "interval", "retryInterval", "timeout"}
}

// DeclarationOf is an applier's object as Applier.Declaration carries it: what names it, and the fields
// of its spec that can decide what it applies.
func DeclarationOf(obj *unstructured.Unstructured) string {
	spec, found, err := unstructured.NestedMap(obj.Object, "spec")
	if !found || err != nil {
		return ""
	}
	for _, field := range whenFields() {
		delete(spec, field)
	}
	raw, err := json.Marshal(map[string]any{
		"apiVersion": obj.GetAPIVersion(), "kind": obj.GetKind(),
		"metadata": map[string]any{"namespace": obj.GetNamespace(), "name": obj.GetName()},
		"spec":     spec,
	})
	if err != nil {
		return ""
	}
	return string(raw)
}
