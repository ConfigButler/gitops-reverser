// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// The applier queries: which deployers of the tree an applier observed on a cluster is, what they
// apply, and whether they apply a GitTarget's folder. An applier is an observation the tree cannot
// make (Options.Appliers); the tree says what each declaration of it does.

// Binding is the deployers of the tree one observed applier binds, and what they apply.
type Binding struct {
	// Deployers are the deployer nodes the applier binds, sorted: every instance the tree runs
	// under its kind, namespace and name, and under its path when that was observed.
	Deployers []string
	// Applies is what they apply (AppliedBy), sorted: the applier's apply scope.
	Applies []string
	// Unknown says why Applies may miss something: the tree declares no deployer for the
	// applier, or a deployer it binds carries a gap. Empty when the binding is proven.
	Unknown []Gap
}

// Complete reports a binding the tree proves: the applier is declared, and what it applies is
// all it applies.
func (b Binding) Complete() bool { return len(b.Unknown) == 0 }

// Bind is the binding of an applier of Options.Appliers. An applier the graph was not built with
// binds nothing.
func (g *Graph) Bind(a Applier) Binding {
	id := string(KindApplier) + ":" + a.Key()
	var out Binding
	for _, e := range g.outEdges(id) {
		if g.Kind(e.To) == KindDeployer {
			out.Deployers = append(out.Deployers, e.To)
		}
	}
	out.Deployers = dedupeSorted(sortedCopy(out.Deployers))
	if len(out.Deployers) == 0 && !fault(faultUnboundComplete) {
		out.Unknown = append(out.Unknown, Gap{Node: id, Reason: unboundReason(a)})
	}
	for _, dep := range out.Deployers {
		out.Applies = append(out.Applies, g.AppliedBy(dep)...)
		out.Unknown = append(out.Unknown, g.st.gaps.at(dep)...)
	}
	out.Applies = dedupeSorted(sortedCopy(out.Applies))
	out.Unknown = distinctGaps(out.Unknown)
	return out
}

// unboundReason says why an applier binds no deployer of the tree.
func unboundReason(a Applier) string {
	held := "an applier no claim holds"
	if a.Held {
		held = "an applier a claim holds"
	}
	path := ""
	if a.Path != "" {
		path = " that applies " + cleanPath(a.Path)
	}
	return fmt.Sprintf("%s %s %s/%s is %s, and the tree declares no %s of that name%s: what it applies is "+
		"not known", a.Kind, a.Namespace, a.Name, held, a.Kind, a.Namespace+"/"+a.Name, path)
}

// FolderVerdict is whether an applier applies a folder.
type FolderVerdict string

const (
	// FolderApplied means a deployer the applier binds applies a file of the folder, or would apply
	// one written there.
	FolderApplied FolderVerdict = "Applied"
	// FolderNotApplied means the applier is bound, what it applies is proven, and none of it comes
	// from the folder.
	FolderNotApplied FolderVerdict = "NotApplied"
	// FolderUnknown means the tree cannot say.
	FolderUnknown FolderVerdict = "Unknown"
)

// FolderAnswer is whether an applier applies a folder, why, and which deployers do apply it.
type FolderAnswer struct {
	Verdict FolderVerdict
	// Reason says why, for a condition message.
	Reason string
	// AppliedBy are the deployers that apply the folder, sorted: whoever applies it when the applier
	// asked about does not.
	AppliedBy []string
}

// AppliesFolder answers whether an observed applier applies what a GitTarget writes under dir:
// a document it applies, or a build it applies, comes from a file under dir, or a file written
// under dir would be applied (a Flux path generates its kustomization from every file under it).
// A folder that holds a deployer's declaration, or a file a deployer only reads (its source, a
// substitution object), is not a folder the deployer applies: applying the folder means
// publishing what is written there.
//
// It is Unknown when the tree declares no deployer for the applier, when a deployer it binds
// carries a gap, or when the folder holds no file yet and nothing generates from it: a proven
// "no" needs something to apply.
func (g *Graph) AppliesFolder(a Applier, dir string) FolderAnswer {
	dir = cleanPath(dir)
	binding := g.Bind(a)
	applying := g.deployersApplying(dir)
	answer := FolderAnswer{AppliedBy: applying}
	if len(binding.Deployers) == 0 {
		answer.Verdict, answer.Reason = FolderUnknown, unboundReason(a)
		return answer
	}
	for _, dep := range binding.Deployers {
		if contains(setOfStrings(applying), dep) {
			answer.Verdict = FolderApplied
			answer.Reason = fmt.Sprintf("%s %s/%s is declared at %s, and applies %s", a.Kind, a.Namespace, a.Name,
				declarationOf(g, dep), dir)
			return answer
		}
	}
	if !binding.Complete() {
		answer.Verdict, answer.Reason = FolderUnknown, binding.Unknown[0].Reason
		return answer
	}
	if len(g.FilesUnder(dir)) == 0 {
		answer.Verdict = FolderUnknown
		answer.Reason = fmt.Sprintf("%s holds no file yet, and nothing %s %s/%s applies generates from it", dir,
			a.Kind, a.Namespace, a.Name)
		return answer
	}
	answer.Verdict = FolderNotApplied
	answer.Reason = fmt.Sprintf("%s %s/%s is declared at %s, and applies nothing under %s", a.Kind, a.Namespace,
		a.Name, declarationOf(g, binding.Deployers[0]), dir)
	return answer
}

// deployersApplying is the deployers that apply a file under dir, or would apply one written
// there, sorted.
func (g *Graph) deployersApplying(dir string) []string {
	deployers := map[string]struct{}{}
	g.applyingContent(dir, deployers)
	g.generatingFrom(dir, deployers)
	return sortedKeys(deployers)
}

// applyingContent adds the deployers the content of a file under dir reaches: its documents, the
// objects a build renders from them, and the objects a deployer applies of those, each an edge of
// kind produces; and through a build whose kustomization is under dir.
func (g *Graph) applyingContent(dir string, deployers map[string]struct{}) {
	var queue []string
	for _, f := range g.FilesUnder(dir) {
		queue = append(queue, string(KindFile)+":"+f)
		if d := dirOfKustomization(f); d != "" {
			queue = append(queue, string(KindBuild)+":"+d)
		}
	}
	seen := map[string]struct{}{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if _, ok := seen[cur]; ok {
			continue
		}
		seen[cur] = struct{}{}
		for _, e := range g.outEdges(cur) {
			switch {
			case g.Kind(cur) == KindApplied && e.Kind == EdgeApplies:
				deployers[e.To] = struct{}{}
			case g.Kind(e.To) == KindDeployer && !fault(faultFolderByDeclaration):
				// A declaration produces its deployer: declaring is not applying.
			case feedsWhatIsApplied(e.Kind):
				queue = append(queue, e.To)
			}
		}
	}
}

// feedsWhatIsApplied reports an edge along which a file's content becomes what a deployer applies.
func feedsWhatIsApplied(kind EdgeKind) bool {
	switch kind {
	case EdgeContains, EdgeProduces:
		return true
	case EdgeReads, EdgeMayInfluence, EdgeControlsDiscovery:
		return fault(faultFolderByDeclaration)
	case EdgeSupplies, EdgeApplies, EdgeWrites:
	}
	return false
}

// generatingFrom adds the deployers that would apply a file written under dir: Flux generates the
// kustomization of a path that holds none from every file under it, so a build generated at dir or
// above it lists the file.
func (g *Graph) generatingFrom(dir string, deployers map[string]struct{}) {
	for _, d := range ancestorDirs(path.Join(dir, "x")) {
		for _, e := range g.outEdges(dirNode(d)) {
			if g.Kind(e.To) != KindBuild || !strings.Contains(e.To, " (generated by ") {
				continue
			}
			for _, out := range g.outEdges(e.To) {
				if g.Kind(out.To) == KindDeployer {
					deployers[out.To] = struct{}{}
				}
			}
		}
	}
}

// dirOfKustomization is the directory of a kustomization file, "" for any other file.
func dirOfKustomization(p string) string {
	switch p[strings.LastIndex(p, "/")+1:] {
	case "kustomization.yaml", "kustomization.yml", "Kustomization":
		return slashDir(p)
	}
	return ""
}

// DeployerName names a deployer node as its cluster names the object, "<Kind> <namespace>/<name>",
// with where the tree declares it.
func (g *Graph) DeployerName(dep string) string {
	chain := strings.TrimPrefix(dep, string(KindDeployer)+":")
	identity := chain[strings.LastIndex(chain, " > ")+1:]
	if i := strings.LastIndex(identity, "#"); i >= 0 {
		identity = identity[i+1:]
	}
	identity = strings.TrimSpace(strings.TrimPrefix(identity, ">"))
	kindGroup, ref, _ := strings.Cut(identity, "/")
	kind, _, _ := strings.Cut(kindGroup, ".")
	return fmt.Sprintf("%s %s (declared at %s)", kind, ref, declarationOf(g, dep))
}

// declarationOf names where a deployer is declared: the file of its document, or the build that
// renders it.
func declarationOf(g *Graph, dep string) string {
	for _, e := range g.inEdges(dep) {
		if e.Kind == EdgeProduces && e.Evidence == "declares" {
			if g.Kind(e.From) == KindRendered {
				return strings.TrimSuffix(fileOf(e.From), "/") + " (rendered)"
			}
			return fileOf(e.From)
		}
	}
	return strings.TrimPrefix(dep, string(KindDeployer)+":")
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func setOfStrings(in []string) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, s := range in {
		out[s] = struct{}{}
	}
	return out
}
