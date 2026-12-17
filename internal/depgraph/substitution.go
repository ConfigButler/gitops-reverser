// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// What a deployer makes of one document (docs/spec/dependency-graph-on-the-write-path.md, step 6):
// the writer compares a live object with it before it writes the live value back over a ${...}
// token, which a Flux postBuild substitutes on its way to the cluster.

// Applied is one document as one deployer applies it.
type Applied struct {
	// Deployer is the deployer node.
	Deployer string
	// Object is the object as it lands: through the builds that render the document, the
	// deployer's namespace and its substitution.
	Object *unstructured.Unstructured
	// Predicted says the tree alone decides Object: every variable it reads is set inline or comes
	// from no source, the substitution is known to run or not, the deployer rewrites nothing the
	// graph does not compute (patches, images, commonMetadata, name prefixes), and no gap feeds it. A
	// variable from a substituteFrom source is the cluster's, whatever the tree holds of that name.
	Predicted bool
}

// AppliedOf lists how each deployer applies the document of file with obj's identity, index
// being its place in the file: directly, or through the builds that render it. Empty when no
// deployer applies it.
func (g *Graph) AppliedOf(file string, obj *unstructured.Unstructured, index int) []Applied {
	start := string(KindDocument) + ":" + docKey(file, obj, index)
	var out []Applied
	seen := map[string]struct{}{start: {}}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range g.outEdges(cur) {
			if e.Kind != EdgeProduces {
				continue
			}
			if _, ok := seen[e.To]; ok {
				continue
			}
			if kind := g.Kind(e.To); kind == KindRendered {
				seen[e.To] = struct{}{}
				queue = append(queue, e.To)
			} else if kind == KindApplied {
				seen[e.To] = struct{}{}
				out = append(out, g.appliedFrom(cur, e.To)...)
			}
		}
	}
	return out
}

// gapFeeds reports what makes an applied object a guess: a gap at the applied node a, at its
// deployer dep, or at a node with an edge into either (the set it is applied in, its source, the
// deployer's declaration), and the same up the chain of deployers that apply dep, since a parent
// that rewrites or fails to apply its child changes what the child lands. An object an Argo CD
// manifest generation applies is a guess too: the generation fails as one, and the graph does
// not compute whether it does.
func (g *Graph) gapFeeds(a, dep string) bool {
	if fault(faultPredictionIgnoresSets) {
		return len(g.st.gaps.at(dep)) > 0
	}
	seen := map[string]struct{}{}
	for a != "" {
		if _, again := seen[a]; again {
			return true
		}
		seen[a] = struct{}{}
		for _, n := range []string{a, dep} {
			if len(g.st.gaps.at(n)) > 0 {
				return true
			}
			for _, e := range g.inEdges(n) {
				if len(g.st.gaps.at(e.From)) > 0 || strings.HasSuffix(e.From, " (manifest generation)") {
					return true
				}
			}
		}
		a, dep = g.parentApplied(dep)
	}
	return false
}

// parentApplied is the applied node a deployer is declared by when a parent deployer applies it,
// and that parent: "" for a deployer declared by a document or a render.
func (g *Graph) parentApplied(dep string) (string, string) {
	for _, e := range g.inEdges(dep) {
		if e.Kind != EdgeProduces || g.Kind(e.From) != KindApplied {
			continue
		}
		for _, out := range g.outEdges(e.From) {
			if out.Kind == EdgeApplies {
				return e.From, out.To
			}
		}
	}
	return "", ""
}

// appliedFrom is what each deployer that applies node a made of the object o it applied.
func (g *Graph) appliedFrom(o, a string) []Applied {
	var out []Applied
	for _, e := range g.outEdges(a) {
		if e.Kind != EdgeApplies {
			continue
		}
		dep := e.To
		chain := strings.TrimPrefix(dep, string(KindDeployer)+":")
		f := g.st.frags.at(fragInst + chain)
		if f == nil {
			continue
		}
		for _, p := range f.pieces {
			if p.key != dep+"|"+o || p.t.eff == nil {
				continue
			}
			out = append(out, Applied{
				Deployer:  dep,
				Object:    p.t.eff,
				Predicted: p.t.ok && p.t.known && !p.t.fromCluster && !p.t.rewritten && !g.gapFeeds(a, dep),
			})
		}
	}
	return out
}

// AppliedObjects are the objects an applier applies, each as it lands, without those the tree does not decide.
func (g *Graph) AppliedObjects(a Applier) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, dep := range g.Bind(a).Deployers {
		f := g.st.frags.at(fragInst + strings.TrimPrefix(dep, string(KindDeployer)+":"))
		if f == nil {
			continue
		}
		for _, p := range f.pieces {
			if strings.HasPrefix(p.key, dep+"|") && p.t.eff != nil && p.t.ok {
				out = append(out, p.t.eff)
			}
		}
	}
	return out
}
