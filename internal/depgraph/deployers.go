// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// ---------------------------------------------------------------------------------------------
// Local Helm charts: their templates read cluster state the tree cannot hold.

var (
	helmLookup      = regexp.MustCompile(`\blookup\s+"`)
	helmAPIVersions = regexp.MustCompile(`\.Capabilities\.APIVersions`)
	helmKubeVersion = regexp.MustCompile(`\.Capabilities\.KubeVersion`)
)

// clusterStateUses maps a template construct to the cluster state it reads at render time.
func clusterStateUses() []struct {
	pattern *regexp.Regexp
	reads   string
} {
	return []struct {
		pattern *regexp.Regexp
		reads   string
	}{
		{helmLookup, "live objects (Helm lookup)"},
		{helmAPIVersions, "served API versions"},
		{helmKubeVersion, "Kubernetes version"},
	}
}

func (b *builder) addCharts() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if path.Base(p) != "Chart.yaml" {
			continue
		}
		dir := slashDir(p)
		chartID := b.g.node(KindChart, dir)
		for _, g := range b.files {
			q := filepathToSlash(g.Path)
			if !strings.HasPrefix(q, dir+"/") {
				continue
			}
			b.g.edge(b.g.node(KindFile, q), chartID, EdgeReads, "chart file")
			if !strings.Contains(q, "/templates/") {
				continue
			}
			for _, use := range clusterStateUses() {
				if use.pattern.Match(g.Content) {
					b.g.edge(b.g.node(KindCluster, use.reads), chartID, EdgeReads, q)
				}
			}
		}
		b.depsOfChart(dir, chartID)
	}
}

// depsOfChart records a chart's dependencies: fetched from a repository at build time.
func (b *builder) depsOfChart(dir, chartID string) {
	var chart struct {
		Dependencies []struct {
			Name, Version, Repository string
		} `json:"dependencies"`
	}
	if err := yaml.Unmarshal(b.tree[dir+"/Chart.yaml"], &chart); err != nil {
		return
	}
	for _, d := range chart.Dependencies {
		if rel, local := strings.CutPrefix(d.Repository, "file://"); local {
			b.g.edge(b.subtree(cleanPath(path.Join(dir, rel))), chartID, EdgeReads, "Chart.yaml dependencies (file://)")
			continue
		}
		ext := b.g.node(KindExternal, "helm:"+d.Repository+"/"+d.Name+"@"+d.Version)
		b.g.edge(ext, chartID, EdgeReads, "Chart.yaml dependencies")
	}
}

// ---------------------------------------------------------------------------------------------
// Deployers: the Flux and Argo CD objects that consume the tree.

const (
	groupFluxKustomize = "kustomize.toolkit.fluxcd.io"
	groupFluxSource    = "source.toolkit.fluxcd.io"
	groupFluxImage     = "image.toolkit.fluxcd.io"
	groupFluxOperator  = "fluxcd.controlplane.io"
	groupArgo          = "argoproj.io"
	fluxHelmGroup      = "helm.toolkit.fluxcd.io"
)

// deployerKind names the deployer an object declares, or "" for an object that declares none.
// A deployer applies, renders or generates objects: Flux Kustomizations, HelmReleases and
// ResourceSets, Argo CD Applications and ApplicationSets.
func deployerKind(obj *unstructured.Unstructured) string {
	switch k := groupOf(obj.GetAPIVersion()) + "/" + obj.GetKind(); k {
	case groupFluxKustomize + "/Kustomization", fluxHelmGroup + "/HelmRelease",
		groupFluxOperator + "/ResourceSet", groupArgo + "/Application", groupArgo + "/ApplicationSet":
		return k
	}
	return ""
}

// identity is an object as the cluster names it: "Kind.group/namespace/name".
func identity(obj *unstructured.Unstructured) string {
	return qualifiedKind(obj) + "/" + obj.GetNamespace() + "/" + obj.GetName()
}

// instance is one deployer as a cluster runs it (docs/future/spike-2-0-dependency-graph.md,
// rule 6).
//
// A deployer is not a document: it is an object some cluster holds, in the form it was applied.
// That form is the document only when someone applies the document by hand. When a build
// renders it, the rendered object is what lands; when another deployer applies it, the parent's
// own transforms (targetNamespace, substitution) apply first. The instance carries that form,
// and the node that holds it, so every field the deployer reads (its path, its source) is read
// from what the cluster actually runs.
type instance struct {
	// chain is the deployer's key: its entry, then the identity of every deployer on the way,
	// joined by " > ". The deployer node is "deployer:<chain>", what it applies
	// "applied:<chain>|<kind>|<namespace>|<name>".
	chain string
	// entry is the chain's first element: what is applied by hand.
	entry string
	// decl is the node holding the declaration: a document, a rendered object, or an object a
	// parent deployer applies.
	decl string
	obj  *unstructured.Unstructured
	// source is the node of the source the deployer applies from, once it runs.
	source string
	// near is the file references resolve near: a stand-in for the deployment context.
	near   string
	depth  int
	idents []string
}

// maxChainDepth bounds how many deployers deep a chain is followed.
const maxChainDepth = 8

// entryTree is the deployers one entry runs, drawn into a graph of their own. An entry that
// another entry's deployers apply is not applied by hand after all; its tree is dropped.
type entryTree struct {
	key string
	g   *Graph
	// builds and docs are what the tree's deployers apply, with the declarations of the
	// deployers that apply each: an entry among them is not one.
	builds, docs map[string][]string
	queue        []instance
	// roots are the declarations the entry starts from.
	roots []string
	// in is the instance running; sets maps each of its outputs to the set it is applied in,
	// when the deployer applies a set the graph does not build (a generated kustomization).
	in   instance
	sets map[string]string
}

// applies records that the running deployer applies key. What keeps key from being an entry is
// the deployer's declaration and, when it has one, the source it applies from: a deployer bound
// to another tree applies none of this one (addEntryPromotions).
func (t *entryTree) applies(m map[string][]string, key string) {
	m[key] = append(m[key], t.in.decl)
	if t.in.source != "" && !fault(faultNoSourceBinding) {
		m[key] = append(m[key], t.in.source)
	}
}

// addDeployers draws every deployer of the tree.
//
// Some objects describe themselves rather than deploy: sources, image automation, materialised
// Secrets, input providers. Those are read from their documents. The deployers are run as
// instances from their entries, the things applied by hand:
//
//   - every render target, as built: each deployer it renders starts a chain "build:<dir>";
//   - every deployer document no build reads: it starts a chain named by its document.
//
// An entry that the deployers of another entry apply is not applied by hand, and is dropped.
func (b *builder) addDeployers() {
	b.addDocumentDeployers()
	b.addEntryReads()
	var trees []*entryTree
	for _, e := range b.deployerEntries() {
		trees = append(trees, b.runEntry(e))
	}
	kept := keptEntries(trees)
	for _, t := range trees {
		if kept[t.key] {
			b.g.merge(t.g)
		}
	}
	b.addEntryPromotions(trees, kept)
	b.addArgoSourceOverrideGaps()
	b.addUnrenderedCharts()
}

// addUnrenderedCharts records a gap at a chart no deployer in the tree renders: whoever installs
// it does so from outside the tree, with values the graph cannot see.
func (b *builder) addUnrenderedCharts() {
	for _, id := range sortedKeys(b.g.Nodes) {
		if b.g.Nodes[id] != KindChart {
			continue
		}
		rendered := false
		for _, e := range b.g.Edges {
			if e.From == id && b.g.Nodes[e.To] == KindDeployer {
				rendered = true
				break
			}
		}
		if !rendered {
			b.g.gapf(id, "%s: no deployer in the tree renders this chart; it is installed from outside", id)
		}
	}
}

// addEntryPromotions draws, for every entry another entry's deployers apply, what keeps it from
// being applied by hand: the deployers that apply it. A change that stops them applying it makes
// it an entry again, with every deployer it starts; the edge is controls-discovery, since it
// decides whether those deployers run as an entry at all.
func (b *builder) addEntryPromotions(trees []*entryTree, kept map[string]bool) {
	if fault(faultNoEntryPromotion) {
		return
	}
	for _, e := range trees {
		if kept[e.key] {
			continue
		}
		var by []string
		for _, t := range trees {
			if !kept[t.key] {
				continue
			}
			if dir, ok := strings.CutPrefix(e.key, string(KindBuild)+":"); ok {
				by = append(by, t.builds[dir]...)
			} else {
				by = append(by, t.docs[string(KindDocument)+":"+e.key]...)
			}
		}
		for _, from := range by {
			for _, decl := range e.roots {
				b.g.edge(from, decl, EdgeControlsDiscovery, "applied by a deployer: applied by hand without it")
			}
		}
	}
}

// addEntryReads draws, for every deployer document a build reads, that the build decides whether
// the document is an entry: a document no build reads is applied by hand.
func (b *builder) addEntryReads() {
	if fault(faultNoEntryReads) {
		return
	}
	for _, d := range b.docs {
		if deployerKind(d.obj) == "" {
			continue
		}
		var dirs []string
		for _, r := range b.fileReads[d.file] {
			dirs = append(dirs, r.entry)
		}
		dirs = append(dirs, b.recordedBy[d.file]...)
		for _, dir := range dirs {
			b.g.edge(b.g.node(KindBuild, dir), d.id, EdgeControlsDiscovery,
				"read by the build: applied by hand without it")
		}
	}
}

// entry is one thing applied by hand, with the deployers it starts.
type entry struct {
	key       string
	instances []instance
}

func (b *builder) deployerEntries() []entry {
	var out []entry
	for _, d := range b.docs {
		if deployerKind(d.obj) == "" || b.readByBuild(d.file) {
			continue
		}
		key := strings.TrimPrefix(d.id, string(KindDocument)+":")
		out = append(out, entry{key: key, instances: []instance{{
			chain: key, entry: key, decl: d.id, obj: d.obj, near: d.file, idents: []string{identity(d.obj)},
		}}})
	}
	for _, dir := range b.targets {
		key := string(KindBuild) + ":" + dir
		e := entry{key: key}
		for _, id := range b.rendered[dir] {
			obj := b.objects[id]
			if deployerKind(obj) == "" {
				continue
			}
			e.instances = append(e.instances, instance{
				chain: key + " > " + identity(obj), entry: key, decl: id, obj: obj, near: dir + "/",
				idents: []string{identity(obj)},
			})
		}
		all := e.instances
		e.instances = selfApplying(dir, e.instances)
		b.bootstrapDecides(all, e.instances)
		if len(e.instances) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// selfApplying keeps, of the deployers a render target renders, the ones that apply the render
// target itself when there are any: a bootstrap. The cluster then runs the target as that
// deployer applies it, and every other deployer the target renders as that deployer's child,
// not a second time as applied by hand.
func selfApplying(dir string, instances []instance) []instance {
	var out []instance
	for _, in := range instances {
		if appliesDir(in.obj) == dir {
			out = append(out, in)
		}
	}
	if len(out) == 0 {
		return instances
	}
	return out
}

// bootstrapDecides draws, for a render target with a bootstrap, that the bootstrap decides how
// every other deployer the target renders runs: as the bootstrap's child, or without it as a root
// of its own. Removing the bootstrap, or pointing it elsewhere, changes the chain of each, and
// with it every object it applies, although no declaration changed.
func (b *builder) bootstrapDecides(all, kept []instance) {
	if len(kept) == len(all) || fault(faultNoBootstrapEdges) {
		return
	}
	for _, boot := range kept {
		for _, in := range all {
			if in.decl != boot.decl && appliesDir(in.obj) != appliesDir(boot.obj) {
				b.g.edge(boot.decl, in.decl, EdgeControlsDiscovery, "the bootstrap: a root of its own without it")
			}
		}
	}
}

// appliesDir is the directory of this tree a Flux Kustomization or an Argo CD Application names
// as its path, "" for any other object.
func appliesDir(obj *unstructured.Unstructured) string {
	var p string
	switch deployerKind(obj) {
	case groupFluxKustomize + "/Kustomization":
		p = nestedStr(obj.Object, "spec", "path")
	case groupArgo + "/Application":
		p = nestedStr(obj.Object, "spec", "source", "path")
	default:
		return ""
	}
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

// readByBuild reports a file some build reads, by its fields or as recorded while it built.
func (b *builder) readByBuild(file string) bool {
	return len(b.fileReads[file]) > 0 || len(b.recordedBy[file]) > 0
}

// runEntry runs the deployers of one entry, depth first, into a graph of its own.
func (b *builder) runEntry(e entry) *entryTree {
	t := &entryTree{key: e.key, g: newGraph(), builds: map[string][]string{}, docs: map[string][]string{}}
	for _, in := range e.instances {
		t.roots = append(t.roots, in.decl)
	}
	saved, savedTree := b.g, b.cur
	b.g, b.cur = t.g, t
	t.queue = append(t.queue, e.instances...)
	for len(t.queue) > 0 {
		in := t.queue[0]
		t.queue = t.queue[1:]
		t.in, t.sets = in, map[string]string{}
		b.run(in)
	}
	b.g, b.cur = saved, savedTree
	return t
}

func (b *builder) run(in instance) {
	b.near = in.near
	switch deployerKind(in.obj) {
	case groupFluxKustomize + "/Kustomization":
		b.fluxKustomization(in)
	case fluxHelmGroup + "/HelmRelease":
		b.fluxHelmRelease(in)
	case groupFluxOperator + "/ResourceSet":
		b.fluxResourceSet(in)
	case groupArgo + "/Application":
		dep := b.deployerOf(in)
		b.argoApplication(in, dep, in.obj.Object)
	case groupArgo + "/ApplicationSet":
		b.argoApplicationSet(in)
	}
}

// keptEntries decides which entries are applied by hand: every entry except one that another
// kept entry's deployers apply. Two entries that apply each other are both kept.
func keptEntries(trees []*entryTree) map[string]bool {
	covers := func(t *entryTree, key string) bool {
		if dir, ok := strings.CutPrefix(key, string(KindBuild)+":"); ok {
			return len(t.builds[dir]) > 0
		}
		return len(t.docs[string(KindDocument)+":"+key]) > 0
	}
	kept := map[string]bool{}
	for _, t := range trees {
		kept[t.key] = true
	}
	for changed := true; changed; {
		changed = false
		for _, t := range trees {
			if !kept[t.key] {
				continue
			}
			for _, other := range trees {
				if other.key != t.key && kept[other.key] && covers(other, t.key) && !covers(t, other.key) {
					kept[t.key] = false
					changed = true
					break
				}
			}
		}
	}
	return kept
}

// addDocumentDeployers reads the objects that describe themselves: what they read and what
// they write. They are facts of the tree, whichever entry applies them.
func (b *builder) addDocumentDeployers() {
	byKind := map[string]func(sourceDoc){
		groupFluxSource + "/*":                          b.fluxSource,
		groupFluxImage + "/*":                           b.fluxImage,
		groupFluxOperator + "/ResourceSetInputProvider": b.fluxInputProvider,
		"external-secrets.io/ExternalSecret":            b.materialisedSecret,
		"bitnami.com/SealedSecret":                      b.materialisedSecret,
	}
	for _, d := range b.docs {
		b.near = d.file
		group := groupOf(d.obj.GetAPIVersion())
		if read, ok := byKind[group+"/"+d.obj.GetKind()]; ok {
			read(d)
		} else if read, ok := byKind[group+"/*"]; ok {
			read(d)
		}
	}
}

// deployerOf draws the node of an instance, declared by the node that holds it.
func (b *builder) deployerOf(in instance) string {
	id := b.g.node(KindDeployer, in.chain)
	b.g.edge(in.decl, id, EdgeProduces, "declares")
	return id
}

// docDeployer is the deployer node of a document that acts on the tree itself, such as image
// automation writing it: it runs wherever it is applied, and writes the same files.
func (b *builder) docDeployer(d sourceDoc) string {
	id := b.g.node(KindDeployer, strings.TrimPrefix(d.id, string(KindDocument)+":"))
	b.g.edge(d.id, id, EdgeProduces, "declares")
	return id
}

// opaque draws output a deployer materialises with no file and no model: a chart release, a
// ResourceSet's objects. It is a completeness boundary, so it carries a gap: a change that
// reaches it has no complete answer, and the caller checks in full.
func (b *builder) opaque(dep, evidence string) string {
	exp := b.g.node(KindExpanded, strings.TrimPrefix(dep, string(KindDeployer)+":"))
	b.g.edge(dep, exp, EdgeProduces, evidence)
	if !fault(faultNoOpaqueGap) {
		b.g.gapf(exp, "%s materialises output the graph does not model (%s)", dep, evidence)
	}
	return exp
}

// isSelf reports whether a Git URL addresses this tree.
func (b *builder) isSelf(url string) bool {
	for _, s := range b.opts.SelfURLs {
		if strings.TrimSuffix(url, ".git") == strings.TrimSuffix(s, ".git") {
			return true
		}
	}
	return false
}

// objectRef resolves a reference to a ConfigMap, Secret or other object: to the document or
// rendered object that holds it when the tree has one, or to a cluster node when it does not.
// The tree holding it does not prove the cluster object is that one; it proves only that Git
// can supply it, and the evidence says so.
func (b *builder) objectRef(kind, namespace, name string) (string, bool) {
	var best string
	bestScore := -1
	for _, id := range b.named[kind+"/"+name] {
		obj := b.objects[id]
		if namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != namespace {
			continue
		}
		score := sharedDirDepth(b.near, b.fileOf(id))
		if score > bestScore || (score == bestScore && id < best) {
			best, bestScore = id, score
		}
	}
	if best != "" {
		return best, true
	}
	if namespace == "" {
		namespace = "<deployer namespace>"
	}
	return b.g.node(KindCluster, fmt.Sprintf("%s/%s/%s", kind, namespace, name)), false
}

// fileOf is the file a document or rendered object comes from: the document's own file, or for a
// rendered object the directory that was built.
func (b *builder) fileOf(id string) string {
	_, key, _ := strings.Cut(id, ":")
	if strings.HasPrefix(id, string(KindRendered)+":") {
		root, _, _ := strings.Cut(key, "|")
		return root + "/"
	}
	file, _, _ := strings.Cut(key, "#")
	return file
}

// sharedDirDepth counts the leading directories two paths share.
func sharedDirDepth(a, b string) int {
	as, bs := strings.Split(slashDir(a), "/"), strings.Split(slashDir(b), "/")
	n := 0
	for n < len(as) && n < len(bs) && as[n] == bs[n] {
		n++
	}
	return n
}

// nested reads a map without copying it: a rendered object holds Go ints, which the copying
// unstructured.NestedMap refuses. Callers only read it.
func nested(obj map[string]any, fields ...string) map[string]any {
	v, _, _ := unstructured.NestedFieldNoCopy(obj, fields...)
	m, _ := v.(map[string]any)
	return m
}

func nestedStr(obj map[string]any, fields ...string) string {
	s, _, _ := unstructured.NestedString(obj, fields...)
	return s
}

func nestedList(obj map[string]any, fields ...string) []map[string]any {
	raw, _, _ := unstructured.NestedSlice(obj, fields...)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// clusterRef draws a reference a deployer reads from the cluster, like a secretRef.
func (b *builder) clusterRef(deployer, kind, namespace, name, field string) {
	if name == "" {
		return
	}
	ref, inTree := b.objectRef(kind, namespace, name)
	b.g.edge(ref, deployer, EdgeReads, field+refNote(inTree))
}

func refNote(inTree bool) string {
	if inTree {
		return " (held in the tree)"
	}
	return " (not in the tree)"
}

// materialisedSecret: an ExternalSecret or a SealedSecret is committed intent for a Secret whose
// data the tree does not hold. The Secret exists only on the cluster; its values come from a
// secret store, or from a controller's private key.
func (b *builder) materialisedSecret(d sourceDoc) {
	spec := nested(d.obj.Object, "spec")
	name := nestedStr(spec, "target", "name")
	if name == "" {
		name = nestedStr(spec, "template", "metadata", "name")
	}
	if name == "" {
		name = d.obj.GetName()
	}
	secret := b.g.node(KindCluster, fmt.Sprintf("Secret/%s/%s", d.obj.GetNamespace(), name))
	b.g.edge(d.id, secret, EdgeProduces, d.obj.GetKind()+" (materialised on the cluster)")
	store := "sealed-secrets controller key"
	if d.obj.GetKind() == "ExternalSecret" {
		ref := nested(spec, "secretStoreRef")
		store = "secret store " + nestedStr(ref, "kind") + "/" + nestedStr(ref, "name")
	}
	b.g.edge(b.g.node(KindExternal, store), secret, EdgeSupplies, "Secret data")
}

// ---------------------------------------------------------------------------------------------
// What a deployer applies, as it applies it.

// transform is what a deployer does to each object between its build and the cluster, and what
// decides where the object lands.
type transform struct {
	// field names what applies the outputs, on the applies edges.
	field string
	// namespace is set on every namespaced object; with fillOnly, only on one without a
	// namespace (Argo CD's destination namespace).
	namespace string
	fillOnly  bool
	// substitute is a Flux postBuild: vars are the values the tree resolves, inline over every
	// substituteFrom source the tree holds. unresolved lists the sources it does not hold.
	substitute bool
	vars       map[string]string
	inline     map[string]string
	sources    []substSource
	unresolved []string
	// runs says whether the substitution runs at all, and switchable whether a substituteFrom
	// source can change that.
	runs       substitutionRuns
	switchable bool
	// decryptKey is the node of the SOPS key that decrypts encrypted objects.
	decryptKey string
	// source is the node of the source a deployer applies from: it decides whether each applied
	// object exists at all, since a source bound elsewhere applies none of this tree.
	source string
	// params are the transform's own inputs, beyond the object and the variables it uses: an
	// applied object is unchanged when its object, its variables and these are.
	params string
	// identityUnknown names a transform that renames objects in a way the graph does not
	// compute, such as a name prefix: the applied identities are then guesses, and a gap.
	identityUnknown string
	// childSpecUnknown names transforms that may rewrite a child deployer's own spec in a way
	// the graph does not compute.
	childSpecUnknown string
}

// substSource is one substituteFrom source: its node and the field that names it.
type substSource struct{ node, field string }

// substitutionRuns is whether kustomize-controller runs a postBuild substitution: only with
// substituteStrategy "Always", or when the variables it loaded are not empty. A Kustomization
// with a postBuild and no variable set leaves ${color:=red} as it is.
type substitutionRuns string

const (
	runsAlways  substitutionRuns = "runs"
	runsNever   substitutionRuns = "does not run"
	runsUnknown substitutionRuns = "runs if the cluster sets a variable"
)

// fluxVarName is the name Flux accepts for a variable. One source key that does not match fails
// the substitution of every object, and with it the whole apply.
var fluxVarName = regexp.MustCompile(`^[_[:alpha:]][_[:alpha:][:digit:]]*$`)

// The Flux the graph models is kustomize-controller as fluxcd/pkg/kustomize v1.46 describes it,
// with its default options: StrictPostBuildSubstitutions is off, so a variable no source sets
// becomes empty instead of failing the build. The output model runs Flux's own code with the
// same option, fluxStrictSubstitution.
const fluxStrictSubstitution = false

// recipe is how an applied object's fingerprint is made: from the fingerprint of what the
// deployer applied, its transform's inputs and the variables the object uses. Fingerprinting
// the inputs of a transform instead of its output needs no model of the transform: equal inputs
// give an equal output, whatever the deployer does with them.
type recipe struct {
	from, params string
	vars         map[string]string
	// runs is whether the substitution runs, for an object it can change: with a variable set
	// or not, the same object can come out different although no variable it uses changed.
	runs  substitutionRuns
	known bool
}

// applyAll draws what a deployer applies: one applied node per object, the object as it lands.
func (b *builder) applyAll(in instance, dep string, outputs []string, xf transform) {
	if xf.identityUnknown != "" {
		b.g.gapf(dep, "%s: %s renames what it applies; the applied names are not modeled", dep, xf.identityUnknown)
	}
	xfKey := xf.key()
	for _, o := range outputs {
		if src := b.objects[o]; src != nil {
			b.applyOne(in, dep, o, src, xf, b.transformOf(o, src, xf, xfKey))
		}
	}
}

// transformed is what a deployer's transform makes of one object: the object as it lands, and
// what the substitution reads. It depends on nothing but the object's content and the
// transform's settings, so Apply reuses it when both are the same, keyed by both: the object's
// content digest and transform.key. Rendering, not this, is where Apply checks the graph.
type transformed struct {
	eff   *unstructured.Unstructured
	ok    bool
	used  map[string]string
	runs  substitutionRuns
	known bool
}

// transformOf is what xf makes of the object o, reused from an earlier graph when it holds the
// same object under the same transform.
func (b *builder) transformOf(o string, src *unstructured.Unstructured, xf transform, xfKey string) transformed {
	sum, digested := b.digests[o]
	if !digested {
		return b.transform(src, xf)
	}
	key := sum + "|" + xfKey
	t, ok := b.reuseTransforms[key]
	if !ok {
		t = b.transform(src, xf)
	}
	b.base.transforms[key] = t
	return t
}

// transform is what xf makes of one object.
func (b *builder) transform(src *unstructured.Unstructured, xf transform) transformed {
	b.base.work.ObjectsTransformed++
	var t transformed
	t.eff, t.ok = b.effective(src, xf)
	t.used, t.runs, t.known = substitutionInputs(src, xf)
	return t
}

// key is every setting of the transform that changes what it makes of an object (effective,
// substitutionInputs). Two transforms with equal keys make the same of the same object.
func (xf transform) key() string {
	vars := xf.vars
	if fault(faultTransformKeyWithoutVars) {
		vars = nil
	}
	return canonicalJSON([]any{xf.namespace, xf.fillOnly, xf.substitute, vars, xf.unresolved, xf.runs})
}

// applyOne draws one object as a deployer applies it.
func (b *builder) applyOne(in instance, dep, o string, src *unstructured.Unstructured, xf transform, t transformed) {
	eff := t.eff
	if !t.ok {
		b.g.gapf(dep, "%s: substitution fails for %s; the whole apply fails", dep, o)
	}
	a := b.g.node(KindApplied, in.chain+"|"+qualifiedKind(eff)+"|"+eff.GetNamespace()+"|"+eff.GetName())
	b.addObject(a, eff, "")
	b.g.edge(o, a, EdgeProduces, "applied")
	b.g.edge(a, dep, EdgeApplies, xf.field)
	if set, ok := b.cur.sets[o]; ok && !fault(faultNoGeneratedSet) {
		b.g.edge(set, a, EdgeControlsDiscovery, "applied as one set")
	}
	if xf.source != "" && !fault(faultNoSourceBinding) {
		b.g.edge(xf.source, a, EdgeControlsDiscovery, "the source it applies from: this tree or another")
	}
	if !fault(faultTransformsOnRendered) {
		b.g.edge(in.decl, a, EdgeMayInfluence, "the deployer's definition")
	} else {
		b.g.edge(in.decl, o, EdgeMayInfluence, "the deployer's definition")
	}
	b.substitutionSourceEdges(a, t.used, t.runs != "", xf)
	if _, encrypted := src.Object["sops"]; encrypted && xf.decryptKey != "" {
		b.g.edge(xf.decryptKey, a, EdgeSupplies, "SOPS decryption key")
	}
	b.recipes[a] = recipe{from: o, params: xf.params, vars: t.used, runs: t.runs, known: t.known}
	b.child(in, a, eff, xf)
}

// substitutionSourceEdges draws every substituteFrom source onto an applied object whose
// variables it may supply: the ones not set inline, which overrides every source. When a source
// decides whether the substitution runs at all, it reaches every object the substitution can
// change, whether or not it supplies a variable the object uses.
func (b *builder) substitutionSourceEdges(a string, used map[string]string, changeable bool, xf transform) {
	if changeable && xf.switchable && !fault(faultNoSubstitutionActivation) {
		for _, from := range xf.sources {
			b.g.edge(from.node, a, EdgeSupplies, from.field+" (decides whether the substitution runs)")
		}
		return
	}
	var supplied []string
	for _, v := range sortedKeys(used) {
		if _, set := xf.inline[v]; !set {
			supplied = append(supplied, "${"+v+"}")
		}
	}
	if len(supplied) == 0 {
		return
	}
	for _, from := range xf.sources {
		b.g.edge(from.node, a, EdgeSupplies, from.field+" "+strings.Join(supplied, ","))
	}
}

// substitutionCanChange reports text a substitution can change: text without a "$" goes through
// Flux's envsubst as it is.
func substitutionCanChange(raw []byte) bool { return bytes.Contains(raw, []byte("$")) }

// substitutionInputs are what a substitution reads for one object: the variables it looks up,
// with the values the tree resolves for them, and, for an object it can change, whether it runs.
// known reports whether they are all in the tree: not when the transform reads beyond its
// parameters, nor when a variable it uses may come from the cluster.
func substitutionInputs(
	src *unstructured.Unstructured, xf transform,
) (map[string]string, substitutionRuns, bool) {
	if !xf.substitute || optedOut(src) {
		return nil, "", true
	}
	raw := substitutionText(src)
	lookups, parsed := substitutionLookups(raw)
	used := map[string]string{}
	known := parsed && (xf.runs != runsUnknown || !substitutionCanChange(raw))
	for _, v := range lookups {
		value, set := xf.vars[v]
		used[v] = value
		if !set && len(xf.unresolved) > 0 {
			known = false // a variable the cluster may supply
		}
	}
	if !substitutionCanChange(raw) || fault(faultNoSubstitutionActivation) {
		return used, "", known
	}
	return used, xf.runs, known
}

// child starts the instance of a deployer that a deployer applies.
func (b *builder) child(parent instance, a string, eff *unstructured.Unstructured, xf transform) {
	if deployerKind(eff) == "" || fault(faultSourceDeclarations) {
		return
	}
	id := identity(eff)
	for _, seen := range parent.idents {
		if seen == id {
			return // the deployer applies itself: the bootstrap's own definition
		}
	}
	in := instance{
		chain: parent.chain + " > " + id, entry: parent.entry, decl: a, obj: eff, near: parent.near,
		depth: parent.depth + 1, idents: append(append([]string(nil), parent.idents...), id),
	}
	dep := string(KindDeployer) + ":" + in.chain
	if in.depth > maxChainDepth {
		b.g.gapf(dep, "%s: deployers nested deeper than %d are not followed", dep, maxChainDepth)
		return
	}
	if xf.childSpecUnknown != "" {
		b.g.gapf(dep, "%s: the parent's %s may rewrite this deployer's spec", dep, xf.childSpecUnknown)
	}
	if spec, err := yaml.Marshal(nested(eff.Object, "spec")); err == nil && len(lookupsOf(spec)) > 0 {
		b.g.gapf(dep, "%s: its spec carries variables the tree does not resolve", dep)
	}
	b.cur.queue = append(b.cur.queue, in)
}

// effective is an object as a deployer applies it: the namespace it lands in and the variables
// substituted, as far as the tree resolves them. A child deployer's spec and every applied
// identity are read from it.
func (b *builder) effective(src *unstructured.Unstructured, xf transform) (*unstructured.Unstructured, bool) {
	eff := &unstructured.Unstructured{Object: copyObject(src.Object)}
	xf.setNamespace(eff)
	if xf.substitute && xf.runs != runsNever && !optedOut(eff) && holdsDollar(eff.Object) {
		out, ok := substituteVars(eff, xf.vars, len(xf.unresolved) == 0)
		if !ok {
			return eff, false
		}
		eff = out
	}
	return eff, true
}

// setNamespace sets the transform's namespace on an object: on every namespaced one, or with
// fillOnly on one without a namespace. kustomize's namespace transformer, which
// kustomize-controller's targetNamespace runs, also renames a Namespace object to the namespace it
// sets; Argo CD's destination (fillOnly) does not.
func (xf transform) setNamespace(eff *unstructured.Unstructured) {
	if xf.namespace == "" {
		return
	}
	if namespaced(eff) && (!xf.fillOnly || eff.GetNamespace() == "") {
		eff.SetNamespace(xf.namespace)
	}
	if !xf.fillOnly && eff.GetKind() == "Namespace" && eff.GetAPIVersion() == "v1" && !fault(faultNamespaceObjectKept) {
		eff.SetName(xf.namespace)
	}
}

// fluxKustomization: a Flux Kustomization builds spec.path of its source, then substitutes,
// decrypts and applies the result, possibly to another cluster.
func (b *builder) fluxKustomization(in instance) {
	dep := b.deployerOf(in)
	spec := nested(in.obj.Object, "spec")
	ns := in.obj.GetNamespace()
	srcKind := nestedStr(spec, "sourceRef", "kind")
	srcName := nestedStr(spec, "sourceRef", "name")
	srcNS := nestedStr(spec, "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = ns
	}
	src, inTree := b.objectRef(srcKind, srcNS, srcName)
	b.g.edge(src, dep, EdgeReads, "spec.sourceRef"+refNote(inTree))
	b.cur.in.source = src

	var outputs []string
	if b.sourceIsSelf(srcKind, srcNS, srcName) {
		if filters := sourceFilters(b.objects[src]); filters != "" {
			b.g.gapf(dep, "%s: source %s filters the files it serves (%s)", dep, srcName, filters)
		}
		ignoreMissing, _, _ := unstructured.NestedBool(spec, "ignoreMissingComponents")
		outputs = b.applyFluxPath(dep, strings.TrimPrefix(path.Clean(nestedStr(spec, "path")), "/"),
			nestedStringList(spec, "components"), ignoreMissing)
	} else {
		b.g.gapf(dep, "%s: source %s/%s is not bound to this tree", dep, srcKind, srcName)
		b.opaque(dep, "out-of-tree source")
	}
	xf := b.fluxTransform(dep, spec, ns)
	xf.source = src
	b.remoteCluster(dep, spec, ns)
	b.applyAll(in, dep, outputs, xf)
}

// sourceFilters names the fields of a GitRepository that change which files it serves.
func sourceFilters(src *unstructured.Unstructured) string {
	if src == nil {
		return ""
	}
	var out []string
	for _, f := range []string{"ignore", "include"} {
		if _, ok := nested(src.Object, "spec")[f]; ok {
			out = append(out, "spec."+f)
		}
	}
	return strings.Join(out, ", ")
}

// fluxTransform reads what a Flux Kustomization does to each object it builds.
func (b *builder) fluxTransform(dep string, spec map[string]any, ns string) transform {
	xf := transform{field: "spec.path", namespace: nestedStr(spec, "targetNamespace")}
	if postBuild := nested(spec, "postBuild"); postBuild != nil {
		b.fluxVariables(dep, spec, ns, &xf)
	}
	if name := nestedStr(spec, "decryption", "secretRef", "name"); name != "" {
		key, inTree := b.objectRef("Secret", ns, name)
		b.g.edge(key, dep, EdgeReads, "spec.decryption.secretRef"+refNote(inTree))
		xf.decryptKey = key
	}
	fluxParams(spec, &xf)
	return xf
}

// fluxVariables resolves a postBuild's variables: every substituteFrom source the tree holds, in
// order, then the inline map over them all.
func (b *builder) fluxVariables(dep string, spec map[string]any, ns string, xf *transform) {
	xf.substitute = true
	xf.vars = map[string]string{}
	for i, ref := range nestedList(spec, "postBuild", "substituteFrom") {
		from, inTree := b.objectRef(nestedStr(ref, "kind"), ns, nestedStr(ref, "name"))
		field := fmt.Sprintf("spec.postBuild.substituteFrom[%d]", i)
		if opt, _, _ := unstructured.NestedBool(ref, "optional"); opt {
			field += " optional"
		}
		b.g.edge(from, dep, EdgeReads, field+refNote(inTree))
		xf.sources = append(xf.sources, substSource{node: from, field: field})
		if !inTree {
			xf.unresolved = append(xf.unresolved, field)
			continue
		}
		for k, v := range objectData(b.objects[from]) {
			xf.vars[k] = strings.ReplaceAll(v, "\n", "")
		}
	}
	inline, _, _ := unstructured.NestedStringMap(spec, "postBuild", "substitute")
	xf.inline = inline
	for k, v := range inline {
		xf.vars[k] = strings.ReplaceAll(v, "\n", "")
	}
	b.substitutionActivation(dep, spec, xf)
}

// substitutionActivation decides whether a postBuild substitution runs, and whether a source can
// change that; an invalid variable name fails every object, a gap.
func (b *builder) substitutionActivation(dep string, spec map[string]any, xf *transform) {
	always := nestedStr(spec, "postBuild", "substituteStrategy") == "Always"
	xf.switchable = !always && len(xf.inline) == 0
	switch {
	case always || len(xf.vars) > 0:
		xf.runs = runsAlways
	case len(xf.unresolved) > 0:
		xf.runs = runsUnknown
	default:
		xf.runs = runsNever
	}
	if xf.runs == runsAlways {
		for _, k := range sortedKeys(xf.vars) {
			if !fluxVarName.MatchString(k) {
				b.g.gapf(dep, "%s: variable name %q is invalid; the substitution of every object fails", dep, k)
				break
			}
		}
	}
}

// fluxParams reads the transform's own inputs, and what of it the graph does not compute.
func fluxParams(spec map[string]any, xf *transform) {
	params := map[string]any{"targetNamespace": xf.namespace}
	var rewrites []string
	for _, field := range []string{"patches", "images", "components", "commonMetadata", "namePrefix", "nameSuffix",
		"kubeConfig", "serviceAccountName", "postBuild"} {
		v, found := spec[field]
		if !found {
			continue
		}
		params[field] = v
		if field == "patches" || field == "images" || field == "commonMetadata" {
			rewrites = append(rewrites, "spec."+field)
		}
	}
	for _, field := range []string{"namePrefix", "nameSuffix"} {
		if nestedStr(spec, field) != "" {
			xf.identityUnknown = "spec." + field
		}
	}
	if raw, err := yaml.Marshal(spec["patches"]); err == nil &&
		(bytes.Contains(raw, []byte("/metadata/name")) || bytes.Contains(raw, []byte("/metadata/namespace"))) {
		xf.identityUnknown = "spec.patches"
	}
	xf.childSpecUnknown = strings.Join(rewrites, ", ")
	xf.params = canonicalJSON(params)
}

// objectData is the data a ConfigMap or Secret supplies as variables, Secret data decoded.
func objectData(obj *unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	if obj == nil {
		return out
	}
	if data, _, _ := unstructured.NestedStringMap(obj.Object, "data"); data != nil {
		for k, v := range data {
			if obj.GetKind() == "Secret" {
				if raw, err := base64.StdEncoding.DecodeString(v); err == nil {
					v = string(raw)
				}
			}
			out[k] = v
		}
	}
	if obj.GetKind() == "Secret" {
		plain, _, _ := unstructured.NestedStringMap(obj.Object, "stringData")
		for k, v := range plain {
			out[k] = v
		}
	}
	return out
}

// remoteCluster records a deployer that applies to another cluster: the kubeconfig decides the
// deployment context of everything it applies.
func (b *builder) remoteCluster(dep string, spec map[string]any, ns string) {
	if name := nestedStr(spec, "kubeConfig", "secretRef", "name"); name != "" {
		b.clusterRef(dep, "Secret", ns, name, "spec.kubeConfig.secretRef (deployment context)")
	}
	if name := nestedStr(spec, "kubeConfig", "configMapRef", "name"); name != "" {
		b.clusterRef(dep, "ConfigMap", ns, name, "spec.kubeConfig.configMapRef (deployment context)")
	}
}

// sourceIsSelf reports whether a Flux source object addresses this tree.
func (b *builder) sourceIsSelf(kind, namespace, name string) bool {
	if kind != "GitRepository" {
		return false
	}
	ref, inTree := b.objectRef(kind, namespace, name)
	if !inTree {
		return false
	}
	return b.isSelf(nestedStr(b.objects[ref].Object, "spec", "url"))
}

// applyFluxPath lists what a Flux Kustomization builds from dir: the build of dir when it holds a
// kustomization, or else what kustomize-controller generates, every YAML file under dir plus
// the build of every top-level kustomization below it.
func (b *builder) applyFluxPath(dep, dir string, components []string, ignoreMissing bool) []string {
	if dir == "" || dir == "." {
		dir = "."
	}
	if _, ok := b.builds[dir]; ok {
		return b.applyBuildOrComponents(dep, dir, components, ignoreMissing, "spec.path",
			"spec.path with spec.components")
	}
	if !b.dirExists(dir) {
		b.g.gapf(dep, "%s: spec.path %q is not in the tree", dep, dir)
		return nil
	}
	if len(components) > 0 {
		// The generated kustomization the components join is not built by the graph.
		b.wholeRepository(dep, "spec.components")
		b.g.gapf(dep, "%s: spec.components over a generated kustomization are not modeled", dep)
	}
	// Flux generates a kustomization listing every file under dir and builds it as one: a member
	// that fails fails them all. The graph does not build it, so the set is a node of its own,
	// which every member reaches and which reaches every object it applies.
	set := b.g.node(KindBuild, dir+" (generated by "+strings.TrimPrefix(dep, string(KindDeployer)+":")+")")
	b.g.edge(
		b.g.node(KindFile, dir+"/"),
		set,
		EdgeControlsDiscovery,
		"spec.path (generated kustomization: every file under it)",
	)
	b.g.edge(set, dep, EdgeControlsDiscovery, "spec.path (generated kustomization)")
	var outputs []string
	for _, sub := range b.topKustomizationsUnder(dir) {
		outputs = append(outputs, b.applyBuild(dep, sub, "spec.path (generated kustomization)")...)
		b.g.edge(b.g.node(KindBuild, sub), set, EdgeMayInfluence, "a member of the generated kustomization")
	}
	if !fault(faultNoGeneratedSet) {
		b.invalidMembers(set, dir)
	}
	for _, d := range b.docs {
		if !under(d.file, dir) || !isYAMLPath(d.file) || b.coveredByKustomization(d.file, dir) {
			continue
		}
		b.cur.applies(b.cur.docs, d.id)
		b.g.edge(d.id, set, EdgeMayInfluence, "a member of the generated kustomization")
		outputs = append(outputs, d.id)
	}
	for _, o := range outputs {
		b.cur.sets[o] = set
	}
	return outputs
}

// invalidMembers records a gap at a generated kustomization holding a YAML file Flux cannot
// decode as objects: Flux decodes every manifest under the path, and one that fails fails the
// whole build, which the graph does not run. Every member file reaches the set, not only its
// documents: a document that does not decode is not a node, so a file that gains one changes no
// document the graph holds.
func (b *builder) invalidMembers(set, dir string) {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if !under(p, dir) || !isYAMLPath(p) || b.coveredByKustomization(p, dir) {
			continue
		}
		if !fault(faultNoMemberFiles) {
			b.g.edge(b.g.node(KindFile, p), set, EdgeMayInfluence, "a member file of the generated kustomization")
		}
		for _, body := range documentBodies(f.Content) {
			var obj map[string]any
			if err := yaml.Unmarshal(body, &obj); err != nil {
				b.g.gapf(set, "%s: %s does not parse; Flux's generated build fails", set, p)
				break
			}
			u := &unstructured.Unstructured{Object: obj}
			if len(obj) > 0 && (u.GetAPIVersion() == "" || u.GetKind() == "" || u.GetName() == "") {
				b.g.gapf(
					set,
					"%s: %s holds a document without apiVersion, kind or name; Flux's generated build fails",
					set,
					p,
				)
				break
			}
		}
	}
}

// applyBuildOrComponents applies the build of dir, or with components the build of dir with them
// appended (renderWithComponents).
func (b *builder) applyBuildOrComponents(dep, dir string, components []string, ignoreMissing bool,
	field, componentsField string,
) []string {
	if len(components) == 0 {
		return b.applyBuild(dep, dir, field)
	}
	return b.applyBuildWithComponents(dep, dir, components, ignoreMissing, componentsField)
}

// applyBuildWithComponents applies the build of dir with components appended (renderWithComponents).
func (b *builder) applyBuildWithComponents(dep, dir string, components []string, ignoreMissing bool,
	field string,
) []string {
	buildID, outputs := b.renderWithComponents(dir, components, ignoreMissing)
	b.cur.applies(b.cur.builds, dir)
	b.g.edge(buildID, dep, EdgeControlsDiscovery, field)
	return outputs
}

func (b *builder) applyBuild(dep, dir, field string) []string {
	outputs := b.render(dir)
	b.cur.applies(b.cur.builds, dir)
	b.g.edge(b.g.node(KindBuild, dir), dep, EdgeControlsDiscovery, field)
	return outputs
}

func under(file, dir string) bool {
	return dir == "." || strings.HasPrefix(file, dir+"/")
}

func (b *builder) dirExists(dir string) bool {
	for p := range b.tree {
		if under(p, dir) {
			return true
		}
	}
	return false
}

// topKustomizationsUnder lists the kustomization directories under dir that no other
// kustomization directory under dir contains.
func (b *builder) topKustomizationsUnder(dir string) []string {
	var out []string
	for _, k := range sortedKeys(b.builds) {
		if k == dir || !under(k, dir) {
			continue
		}
		nestedInAnother := false
		for _, other := range out {
			if under(k, other) {
				nestedInAnother = true
			}
		}
		if !nestedInAnother {
			out = append(out, k)
		}
	}
	return out
}

func (b *builder) coveredByKustomization(file, dir string) bool {
	for k := range b.builds {
		if k != dir && under(k, dir) && under(file, k) {
			return true
		}
	}
	return false
}

// lookupsOf are the variables a substitution of raw looks up; none for text that does not parse.
func lookupsOf(raw []byte) []string {
	names, _ := substitutionLookups(raw)
	return names
}

// fluxHelmRelease: a HelmRelease renders a chart from a source with values merged from inline
// values and valuesFrom references, then applies the release. The graph does not render charts:
// the release is opaque output.
func (b *builder) fluxHelmRelease(in instance) {
	dep := b.deployerOf(in)
	spec := nested(in.obj.Object, "spec")
	ns := in.obj.GetNamespace()
	release := b.opaque(dep, "chart render")
	if kind := nestedStr(spec, "chartRef", "kind"); kind != "" {
		ref, inTree := b.objectRef(kind, nestedStr(spec, "chartRef", "namespace"), nestedStr(spec, "chartRef", "name"))
		b.g.edge(ref, dep, EdgeReads, "spec.chartRef"+refNote(inTree))
	}
	if chart := nested(spec, "chart", "spec"); chart != nil {
		srcKind := nestedStr(chart, "sourceRef", "kind")
		srcNS := nestedStr(chart, "sourceRef", "namespace")
		ref, inTree := b.objectRef(srcKind, srcNS, nestedStr(chart, "sourceRef", "name"))
		b.g.edge(ref, dep, EdgeReads, "spec.chart.spec.sourceRef"+refNote(inTree))
		if b.sourceIsSelf(srcKind, srcNS, nestedStr(chart, "sourceRef", "name")) {
			dir := strings.TrimPrefix(path.Clean(nestedStr(chart, "chart")), "/")
			if _, ok := b.base.Nodes["chart:"+dir]; ok {
				b.g.edge("chart:"+dir, dep, EdgeReads, "spec.chart.spec.chart")
			}
		}
		if version := nestedStr(chart, "version"); strings.ContainsAny(version, "<>~^*x") {
			b.g.edge(b.g.node(KindExternal, "chart version range "+version), dep, EdgeReads,
				"spec.chart.spec.version resolves against the repository at reconcile time")
		}
	}
	if _, inline := spec["values"]; inline {
		b.g.edge(dep, release, EdgeSupplies, "spec.values")
	}
	for i, ref := range nestedList(spec, "valuesFrom") {
		from, inTree := b.objectRef(nestedStr(ref, "kind"), ns, nestedStr(ref, "name"))
		field := fmt.Sprintf("spec.valuesFrom[%d]", i)
		if tp := nestedStr(ref, "targetPath"); tp != "" {
			field += " targetPath " + tp
		}
		if opt, _, _ := unstructured.NestedBool(ref, "optional"); opt {
			field += " optional"
		}
		b.g.edge(from, release, EdgeSupplies, field+refNote(inTree))
	}
	if _, found := spec["postRenderers"]; found {
		b.g.edge(dep, release, EdgeMayInfluence, "spec.postRenderers")
	}
	b.remoteCluster(dep, spec, ns)
}

// fluxSource: a source object reads a URL and maybe a credential.
func (b *builder) fluxSource(d sourceDoc) {
	spec := nested(d.obj.Object, "spec")
	url := nestedStr(spec, "url")
	if url != "" && !b.isSelf(url) {
		b.g.edge(b.g.node(KindExternal, url), d.id, EdgeReads, "spec.url")
	}
	if semver := nestedStr(spec, "ref", "semver"); semver != "" {
		b.g.edge(b.g.node(KindExternal, url+" semver "+semver), d.id, EdgeReads,
			"spec.ref.semver resolves against the registry at reconcile time")
	}
	if name := nestedStr(spec, "secretRef", "name"); name != "" {
		ref, inTree := b.objectRef("Secret", d.obj.GetNamespace(), name)
		b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
	}
}

// imagePolicyMarker is the setter comment Flux image automation rewrites.
var imagePolicyMarker = regexp.MustCompile(`\{"\$imagepolicy":\s*"([^"]+)"\}`)

// fluxImage: image automation reads a registry and WRITES the tree. An ImagePolicy supplies the
// lines that carry its marker; an ImageUpdateAutomation writes files under its update path.
func (b *builder) fluxImage(d sourceDoc) {
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	switch d.obj.GetKind() {
	case "ImageRepository":
		if image := nestedStr(spec, "image"); image != "" {
			b.g.edge(b.g.node(KindExternal, "registry "+image), d.id, EdgeReads, "spec.image (tags at scan time)")
		}
		if name := nestedStr(spec, "secretRef", "name"); name != "" {
			ref, inTree := b.objectRef("Secret", ns, name)
			b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
		}
	case "ImagePolicy":
		b.imagePolicy(d, spec, ns)
	case "ImageUpdateAutomation":
		dep := b.docDeployer(d)
		dir := strings.TrimPrefix(path.Clean(nestedStr(spec, "update", "path")), "/")
		for _, f := range b.files {
			p := filepathToSlash(f.Path)
			if under(p, dir) && imagePolicyMarker.Match(f.Content) {
				b.g.edge(dep, b.g.node(KindFile, p), EdgeWrites, "spec.update.path "+dir)
			}
		}
	}
}

// imagePolicy: a policy supplies every line that carries its marker.
func (b *builder) imagePolicy(d sourceDoc, spec map[string]any, ns string) {
	ref, inTree := b.objectRef("ImageRepository", ns, nestedStr(spec, "imageRepositoryRef", "name"))
	b.g.edge(ref, d.id, EdgeReads, "spec.imageRepositoryRef"+refNote(inTree))
	key := ns + ":" + d.obj.GetName()
	for _, f := range b.files {
		for _, m := range imagePolicyMarker.FindAllSubmatch(f.Content, -1) {
			if string(m[1]) == key || strings.HasPrefix(string(m[1]), key+":") {
				b.g.edge(d.id, b.g.node(KindFile, filepathToSlash(f.Path)), EdgeSupplies, "$imagepolicy "+string(m[1]))
			}
		}
	}
}

// fluxResourceSet: a ResourceSet expands templates over inputs, inline or from providers that
// read outside the tree. The graph does not expand them: the output is opaque.
func (b *builder) fluxResourceSet(in instance) {
	dep := b.deployerOf(in)
	out := b.opaque(dep, "spec.resources x spec.inputs")
	for i, ref := range nestedList(in.obj.Object, "spec", "inputsFrom") {
		from, inTree := b.objectRef(nestedStr(ref, "kind"), in.obj.GetNamespace(), nestedStr(ref, "name"))
		b.g.edge(from, out, EdgeSupplies, fmt.Sprintf("spec.inputsFrom[%d]", i)+refNote(inTree))
	}
}

// fluxInputProvider: a ResourceSetInputProvider reads its input set from outside the tree.
func (b *builder) fluxInputProvider(d sourceDoc) {
	spec := nested(d.obj.Object, "spec")
	if url := nestedStr(spec, "url"); url != "" {
		b.g.edge(b.g.node(KindExternal, nestedStr(spec, "type")+" "+url), d.id, EdgeReads, "spec.url")
		b.g.gapf(d.id, "%s reads its inputs from %s: the input set is not in the tree", d.id, url)
	}
	if name := nestedStr(spec, "secretRef", "name"); name != "" {
		ref, inTree := b.objectRef("Secret", d.obj.GetNamespace(), name)
		b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
	}
}

// argoBuildEnv is the Argo CD build environment: variables the repo server sets per
// Application, two of them read from the destination cluster.
var argoBuildEnv = regexp.MustCompile(`\$\{?(ARGOCD_[A-Z_]+|KUBE_VERSION|KUBE_API_VERSIONS)\b`)

// argoApplication: an Application renders one or more sources and applies the result to its
// destination. app is the Application, or the template an ApplicationSet stamps for one
// directory.
func (b *builder) argoApplication(in instance, dep string, app map[string]any) {
	spec := nested(app, "spec")
	sources := nestedList(spec, "sources")
	if src := nested(spec, "source"); src != nil {
		sources = append([]map[string]any{src}, sources...)
	}
	refs := map[string]string{}
	for _, src := range sources {
		if ref := nestedStr(src, "ref"); ref != "" {
			refs[ref] = nestedStr(src, "repoURL")
		}
	}
	var outputs []string
	for i, src := range sources {
		outputs = append(outputs, b.argoSource(dep, src, refs, fmt.Sprintf("source[%d]", i))...)
	}
	// A directory source drew the manifest generation: what fails it fails every source.
	if gen := argoGenerationID(dep); b.g.Nodes[gen] != "" {
		for _, o := range outputs {
			if _, inSet := b.cur.sets[o]; !inSet {
				b.cur.sets[o] = gen
			}
		}
	}
	dest := nested(spec, "destination")
	b.argoDestination(dep, dest)
	raw, _ := yaml.Marshal(spec)
	for _, m := range dedupeSorted(sortedMatches(argoBuildEnv, raw)) {
		switch m {
		case "KUBE_VERSION":
			b.g.edge(b.g.node(KindCluster, "Kubernetes version"), dep, EdgeSupplies, "$KUBE_VERSION of the destination")
		case "KUBE_API_VERSIONS":
			b.g.edge(b.g.node(KindCluster, "served API versions"), dep, EdgeSupplies,
				"$KUBE_API_VERSIONS of the destination")
		default:
			b.g.edge(dep, dep, EdgeSupplies, "$"+m+" (build environment)")
		}
	}
	xf := transform{field: "spec.source", fillOnly: true}
	if ns := nestedStr(dest, "namespace"); !strings.Contains(ns, "{{") {
		xf.namespace = ns
	}
	xf.params = canonicalJSON(map[string]any{"destination": dest})
	b.applyAll(in, dep, outputs, xf)
}

func sortedMatches(re *regexp.Regexp, raw []byte) []string {
	var out []string
	for _, m := range re.FindAllSubmatch(raw, -1) {
		out = append(out, string(m[1]))
	}
	sort.Strings(out)
	return out
}

// argoSource draws one source of an Application and lists what it applies from this tree.
func (b *builder) argoSource(dep string, src map[string]any, refs map[string]string, field string) []string {
	repo := nestedStr(src, "repoURL")
	if chart := nestedStr(src, "chart"); chart != "" {
		ext := b.g.node(KindExternal, "helm:"+repo+"/"+chart+"@"+nestedStr(src, "targetRevision"))
		b.g.edge(ext, dep, EdgeReads, field+".chart")
		b.opaque(dep, field+" chart render")
	}
	if nestedStr(src, "ref") != "" && nestedStr(src, "path") == "" {
		return nil // a values-only source: read through $ref by the others
	}
	var outputs []string
	srcPath := nestedStr(src, "path")
	if srcPath != "" {
		if b.isSelf(repo) {
			outputs = b.argoPath(dep, path.Clean(srcPath), src, field)
		} else {
			b.g.edge(b.g.node(KindExternal, repo+"//"+srcPath), dep, EdgeReads, field+".path")
			b.opaque(dep, field+" from another repository")
		}
	}
	for i, vf := range nestedStringList(src, "helm", "valueFiles") {
		b.argoValueFile(dep, vf, srcPath, refs, fmt.Sprintf("%s.helm.valueFiles[%d]", field, i))
	}
	b.argoSourceOptions(dep, src, srcPath, field)
	return outputs
}

// argoSourceOptions draws what a source renders with beyond its path, and records a gap for the
// options the graph does not model.
func (b *builder) argoSourceOptions(dep string, src map[string]any, srcPath, field string) {
	for _, f := range []string{"values", "valuesObject", "parameters"} {
		if _, found := nested(src, "helm")[f]; found {
			b.g.edge(dep, dep, EdgeSupplies, field+".helm."+f)
		}
	}
	for _, f := range []string{"kustomize", "helm"} {
		if _, found := src[f]; found && srcPath != "" && !b.isChart(path.Clean(srcPath)) {
			b.g.gapf(dep, "%s: %s.%s options are not modeled", dep, field, f)
		}
	}
	if _, found := nested(src, "directory")["jsonnet"]; found {
		b.wholeRepository(dep, field+".directory.jsonnet")
		b.g.gapf(dep, "%s: %s.directory.jsonnet is not modeled", dep, field)
	}
	if plugin := nested(src, "plugin"); plugin != nil {
		b.g.edge(b.g.node(KindExternal, "config management plugin "+nestedStr(plugin, "name")), dep, EdgeReads,
			field+".plugin")
		b.wholeRepository(dep, field+".plugin")
		b.g.gapf(dep, "%s renders through a config management plugin: its inputs are unknown", dep)
	}
}

// wholeRepository draws a renderer that may read any file of the repository onto its deployer:
// an Argo CD plugin runs its generate command over a copy of the whole repository, and Jsonnet
// imports reach beyond the source path. Any change to the tree reaches it.
func (b *builder) wholeRepository(dep, field string) {
	if fault(faultPluginPathOnly) {
		return
	}
	b.g.edge(b.subtree("."), dep, EdgeReads, field+" (may read any file of the repository)")
}

// subtree is the node of everything under dir, added to the graph.
func (b *builder) subtree(dir string) string {
	return b.g.node(KindFile, strings.TrimPrefix(subtreeNode(dir), string(KindFile)+":"))
}

// cleanPath is a slash path made relative to the tree root, "." for the root itself.
func cleanPath(p string) string {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

func (b *builder) isChart(dir string) bool {
	_, ok := b.base.Nodes["chart:"+dir]
	return ok
}

func nestedStringList(obj map[string]any, fields ...string) []string {
	out, _, _ := unstructured.NestedStringSlice(obj, fields...)
	return out
}

func (b *builder) argoValueFile(dep, entry, srcPath string, refs map[string]string, field string) {
	if strings.HasPrefix(entry, "$") {
		name, rest, _ := strings.Cut(strings.TrimPrefix(entry, "$"), "/")
		if repo, ok := refs[name]; !ok || !b.isSelf(repo) {
			b.g.edge(b.g.node(KindExternal, refs[name]+"//"+rest), dep, EdgeReads, field)
			return
		}
		entry = rest
	} else if srcPath != "" {
		entry = path.Join(srcPath, entry)
	}
	p := path.Clean(entry)
	if _, ok := b.tree[p]; !ok {
		b.g.gapf(dep, "%s: %s %q is not in the tree", dep, field, entry)
		return
	}
	b.g.edge(b.g.node(KindFile, p), dep, EdgeSupplies, field)
}

// argoPath lists what an Application applies from a path of this tree: a kustomize build, a
// chart, or a plain directory (argoDirectory). Argo CD normalizes the source first (zero options
// are dropped), then an explicit type wins over what the folder holds; only without one does it
// look: a kustomization file makes a kustomize build, else a file named *Chart.yaml a chart, else
// a directory (reposerver/repository/repository.go, GetAppSourceType; util/app/discovery).
func (b *builder) argoPath(dep, dir string, src map[string]any, field string) []string {
	b.argoSourceOverrides(dep, dir)
	explicit, many := argoExplicitTypes(src)
	if len(many) > 1 {
		b.g.gapf(dep, "%s: %s sets %s; Argo CD refuses a source of more than one type", dep, field,
			strings.Join(many, " and "))
		return nil
	}
	if explicit != "directory" || fault(faultDetectedTypeFirst) {
		if out, detected := b.argoDetected(dep, dir, src, field); detected {
			return out
		}
	}
	if explicit == "plugin" {
		return nil // argoSourceOptions draws the plugin, which may read anything
	}
	if explicit == "kustomize" || explicit == "helm" {
		b.g.gapf(dep, "%s: %s renders %q as %s, which it does not hold", dep, field, dir, explicit)
		return nil
	}
	if !b.dirExists(dir) {
		b.g.gapf(dep, "%s: %s.path %q is not in the tree", dep, field, dir)
		return nil
	}
	return b.argoDirectory(dep, dir, src, field, explicit == "")
}

// argoDetected lists what a source of a kustomize build or a chart applies, and reports whether
// the folder is one: what Argo CD detects when no type is explicit, or what an explicit
// kustomize or helm type renders.
func (b *builder) argoDetected(dep, dir string, src map[string]any, field string) ([]string, bool) {
	if _, ok := b.builds[dir]; ok {
		ignoreMissing, _, _ := unstructured.NestedBool(src, "kustomize", "ignoreMissingComponents")
		return b.applyBuildOrComponents(dep, dir, nestedStringList(src, "kustomize", "components"), ignoreMissing,
			field+".path", field+".kustomize.components"), true
	}
	if b.isChart(dir) {
		b.g.edge("chart:"+dir, dep, EdgeReads, field+".path")
		b.opaque(dep, field+" chart render")
		return nil, true
	}
	return nil, false
}

// argoExplicitTypes is the type a source names after Argo CD's normalization
// (util/argo/argo.go, NormalizeSource; ApplicationSource.ExplicitType): kustomize and helm count
// when they set any option, directory when it sets recurse, jsonnet, include or exclude, plugin
// whenever it is present. More than one fails the Application; their names are returned.
func argoExplicitTypes(src map[string]any) (string, []string) {
	var types []string
	if opts := nested(src, "kustomize"); len(opts) > 0 {
		types = append(types, "kustomize")
	}
	if opts := nested(src, "helm"); len(opts) > 0 {
		types = append(types, "helm")
	}
	dir := nested(src, "directory")
	recurse, _, _ := unstructured.NestedBool(dir, "recurse")
	jsonnet := nested(dir, "jsonnet")
	if recurse || len(jsonnet) > 0 || nestedStr(dir, "include") != "" || nestedStr(dir, "exclude") != "" {
		types = append(types, "directory")
	}
	if _, found := src["plugin"]; found {
		types = append(types, "plugin")
	}
	if len(types) == 1 {
		return types[0], types
	}
	return "", types
}

// argoTypeFiles are the files whose presence at the top of a source's folder decides the type
// Argo CD detects: a kustomization (kustomize's three names), or a chart.
func argoTypeFiles() []string {
	return []string{"kustomization.yaml", "kustomization.yml", "Kustomization", "Chart.yaml"}
}

// argoDirectory lists what a plain directory source applies: the manifests it selects, the top
// level only unless directory.recurse is set, filtered by directory.include and directory.exclude.
//
// The repo server generates the Application's manifests as one: a selected file that does not
// decode fails every source of the Application. The graph draws that as the Application's
// generation node (argoGeneration), which every object it applies hangs off. A file reaches it
// when its decoding decides more than its own documents: it fails, it is skipped, or it holds
// something the graph does not read as documents. When the type was detected, the files whose
// presence decides it reach it too: renaming a kustomization turns a kustomize build into a
// directory, which then applies files the build only read.
func (b *builder) argoDirectory(dep, dir string, src map[string]any, field string, detected bool) []string {
	sel := argoSelection{
		dir:     dir,
		include: nestedStr(src, "directory", "include"),
		exclude: nestedStr(src, "directory", "exclude"),
	}
	sel.recurse, _, _ = unstructured.NestedBool(src, "directory", "recurse")
	b.g.edge(b.g.node(KindFile, dir+"/"), dep, EdgeControlsDiscovery, field+" directory membership")
	gen := b.argoGeneration(dep)
	if detected && !fault(faultNoTypeFiles) {
		b.argoTypeFileEdges(dep, dir, gen, field)
	}
	var outputs []string
	for _, p := range sortedKeys(b.tree) {
		rel, selected := sel.selects(p)
		if !selected {
			continue
		}
		if detected && !strings.Contains(rel, "/") && strings.HasSuffix(path.Base(p), "Chart.yaml") {
			b.g.gapf(dep, "%s: Argo CD detects a Helm chart from %s, which the graph does not", dep, p)
		}
		outputs = append(outputs, b.argoSelectedFile(dep, gen, p, field)...)
	}
	return outputs
}

// argoSelection is what a directory source selects: the top level of dir only unless recurse is
// set, filtered by include and exclude.
type argoSelection struct {
	dir, include, exclude string
	recurse               bool
}

// selects reports whether the source reads the file p, with p relative to the source's folder.
func (sel argoSelection) selects(p string) (string, bool) {
	rel := strings.TrimPrefix(p, sel.dir+"/")
	if sel.dir == "." {
		rel = p
	}
	ok := under(p, sel.dir) && argoDirectoryFile(p) && (sel.recurse || !strings.Contains(rel, "/")) &&
		argoGlob(sel.include, rel, true) && !argoGlob(sel.exclude, rel, false)
	return rel, ok
}

// argoTypeFileEdges draws the files whose presence decides the type Argo CD detects onto the
// Application's manifest generation, and a gap for a kustomization the analyzer does not build
// (kustomize also reads a file named "Kustomization").
func (b *builder) argoTypeFileEdges(dep, dir, gen, field string) {
	for _, name := range argoTypeFiles() {
		p := path.Join(dir, name)
		b.g.edge(b.g.node(KindFile, p), gen, EdgeControlsDiscovery, field+" type: a directory while "+name+" is absent")
		if _, held := b.tree[p]; held {
			b.g.gapf(dep, "%s: Argo CD builds %s with kustomize, which the graph does not", dep, p)
		}
	}
}

// argoSelectedFile draws one selected file of a directory source and lists the documents it
// applies.
//
// A file decides the whole generation, and so reaches it, when it does more than apply its
// documents, or when the graph does not know what it does: the gap must be reached by an edit
// of the file.
func (b *builder) argoSelectedFile(dep, gen, p, field string) []string {
	if path.Ext(p) == ".jsonnet" {
		b.wholeRepository(dep, field+" directory "+p)
		b.g.gapf(dep, "%s: %s is evaluated as Jsonnet, which is not modeled", dep, p)
		return nil
	}
	decoded := argoDecode(p, b.tree[p])
	if decoded.outcome == argoFileApplies && !holdsDocuments(p, b.tree[p]) {
		decoded.unmodeled = "is applied as a manifest, which the graph reads as a kustomization"
	}
	if decoded.unmodeled != "" {
		b.g.gapf(dep, "%s: %s %s", dep, p, decoded.unmodeled)
	}
	if (decoded.outcome != argoFileApplies || decoded.unmodeled != "") && !fault(faultNoGenerationFailure) {
		b.g.edge(b.g.node(KindFile, p), gen, EdgeControlsDiscovery, field+" "+string(decoded.outcome))
	}
	if decoded.outcome == argoFileSkipped {
		return nil
	}
	for _, id := range b.fileDocs[p] {
		b.cur.applies(b.cur.docs, id)
	}
	return b.fileDocs[p]
}

// argoGeneration is the node of an Application's manifest generation, made with its edge onto
// the Application. Every object the Application applies hangs off it (argoApplication).
func (b *builder) argoGeneration(dep string) string {
	gen := b.g.node(KindBuild, strings.TrimPrefix(argoGenerationID(dep), string(KindBuild)+":"))
	b.g.edge(gen, dep, EdgeControlsDiscovery, "manifest generation fails as one")
	return gen
}

// argoGenerationID is the ID of an Application's manifest generation node.
func argoGenerationID(dep string) string {
	return string(KindBuild) + ":" + strings.TrimPrefix(dep, string(KindDeployer)+":") + " (manifest generation)"
}

// argoFileOutcome is what the repo server makes of one file of a directory source.
type argoFileOutcome string

const (
	argoFileApplies argoFileOutcome = "applies its documents"
	// argoFileSkipped: a file holding the skip marker, or a YAML file that does not decode and
	// does not look like a manifest.
	argoFileSkipped argoFileOutcome = "is skipped: it holds the skip marker, or decodes to no object without a header"
	argoFileFails   argoFileOutcome = "fails the manifest generation"
)

// argoDecoded is one file of a directory source as the graph reads Argo CD's decoding, with what
// the graph does not model about it.
type argoDecoded struct {
	outcome   argoFileOutcome
	unmodeled string
}

// argoDecode reads one selected file the way Argo CD's repo server does
// (reposerver/repository/repository.go, getPotentiallyValidManifestFile and
// getObjsFromYAMLOrJSON):
//
//   - a file holding the marker "+argocd:skip-file-rendering" anywhere is skipped;
//   - a JSON file holds one object with a kind; anything else fails;
//   - a YAML file's documents decode in order, each to an object with a kind or to nothing. A
//     document that does not fails the generation if an object decoded before it, or if the
//     file holds "apiVersion:", "kind:" and "metadata:" anywhere; otherwise the whole file is
//     skipped, the documents after the bad one with it.
//
// The graph cannot tell how Argo CD handles some files: a JSON value that is not an object with
// a kind (the repo server then tries it as an OCI image manifest), a YAML file holding a JSON
// stream, or a List, whose items are applied: those are named in unmodeled.
func argoDecode(p string, content []byte) argoDecoded {
	if bytes.Contains(content, []byte("+argocd:skip-file-rendering")) && !fault(faultNoSkipMarker) {
		return argoDecoded{outcome: argoFileSkipped}
	}
	if path.Ext(p) == ".json" {
		return argoDecodeJSON(content)
	}
	if trimmed := bytes.TrimSpace(content); bytes.HasPrefix(trimmed, []byte("{")) {
		return argoDecoded{outcome: argoFileFails, unmodeled: "is a JSON stream in a YAML file"}
	}
	return argoDecodeYAML(content)
}

// argoDecodeJSON reads a JSON file: one object with a kind.
func argoDecodeJSON(content []byte) argoDecoded {
	dec := json.NewDecoder(bytes.NewReader(content))
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return argoDecoded{outcome: argoFileFails}
	}
	obj, isObject := v.(map[string]any)
	if kind, _ := obj["kind"].(string); !isObject || kind == "" {
		return argoDecoded{outcome: argoFileFails, unmodeled: "is JSON but not an object with a kind"}
	}
	return argoDecoded{outcome: argoFileApplies, unmodeled: argoListNote(obj)}
}

// argoDecodeYAML reads a YAML file document by document.
func argoDecodeYAML(content []byte) argoDecoded {
	out := argoDecoded{outcome: argoFileApplies}
	decoded := 0
	for _, body := range documentBodies(content) {
		var v any
		err := yaml.Unmarshal(body, &v)
		if err == nil && v == nil {
			continue
		}
		obj, isObject := v.(map[string]any)
		if kind, _ := obj["kind"].(string); err != nil || !isObject || kind == "" {
			if decoded == 0 && !argoManifestHeader(content) {
				return argoDecoded{outcome: argoFileSkipped}
			}
			return argoDecoded{outcome: argoFileFails, unmodeled: out.unmodeled}
		}
		decoded++
		if note := argoListNote(obj); note != "" {
			out.unmodeled = note
		}
	}
	return out
}

// argoManifestHeader is the repo server's test of whether a file that does not decode looks like
// a manifest, and so fails the generation instead of being skipped.
func argoManifestHeader(content []byte) bool {
	return bytes.Contains(content, []byte("apiVersion:")) && bytes.Contains(content, []byte("kind:")) &&
		bytes.Contains(content, []byte("metadata:"))
}

// argoListNote names a List, whose items Argo CD applies one by one: the graph applies the List.
func argoListNote(obj map[string]any) string {
	if _, isList := obj["items"].([]any); isList {
		return "holds a List, whose items Argo CD applies; the graph does not expand it"
	}
	return ""
}

// argoDirectoryFile reports a file an Argo CD directory source reads: the repo server matches
// *.yaml, *.yml, *.json and *.jsonnet.
func argoDirectoryFile(p string) bool {
	if fault(faultYAMLOnlyDirectories) {
		return isYAMLPath(p)
	}
	switch path.Ext(p) {
	case ".yaml", ".yml", ".json", ".jsonnet":
		return true
	}
	return false
}

// argoSourceOverrides: .argocd-source.yaml and .argocd-source-<app>.yaml in an Application's
// source path are merged over its spec.source, ahead of any file a reader looks at. The graph
// does not merge them, so an Application that has one is a gap.
func (b *builder) argoSourceOverrides(dep, dir string) {
	name := dep[strings.LastIndex(dep, "/")+1:]
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		base := path.Base(p)
		if slashDir(p) != dir || (base != ".argocd-source.yaml" && base != ".argocd-source-"+name+".yaml") {
			continue
		}
		b.overridesMatched[p] = struct{}{}
		b.g.edge(b.g.node(KindFile, p), dep, EdgeSupplies, "merged over spec.source")
		b.g.gapf(dep, "%s: %s is merged over spec.source; the merge is not modeled", dep, p)
	}
}

// addArgoSourceOverrideGaps records an override file no Application reads: the graph cannot say
// which Application it changes.
func (b *builder) addArgoSourceOverrideGaps() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if !strings.HasPrefix(path.Base(p), ".argocd-source") {
			continue
		}
		if _, ok := b.overridesMatched[p]; !ok {
			b.g.gapf(b.g.node(KindFile, p), "%s overrides the spec.source of an Application the tree does not hold", p)
		}
	}
}

// argoGlob matches Argo CD's directory include and exclude (util/glob.Match): a gobwas glob
// compiled with no separators, matched against the path relative to the source, so "*" crosses
// "/" and a pattern without a slash does not match a file in a subfolder by its name alone. A
// pattern that does not compile matches nothing. An empty pattern matches as empty says.
func argoGlob(pattern, rel string, empty bool) bool {
	if pattern == "" {
		return empty
	}
	if fault(faultBaseNameGlob) {
		return baseNameGlob(pattern, rel)
	}
	re, ok := argoGlobRegexp(pattern)
	return ok && re.MatchString(rel)
}

// baseNameGlob is the reading of include and exclude the graph once had, kept for its fault: {a,b}
// only around the whole pattern, and a pattern without a slash matched against the file name.
func baseNameGlob(pattern, rel string) bool {
	alts := []string{pattern}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		alts = strings.Split(strings.Trim(pattern, "{}"), ",")
	}
	for _, alt := range alts {
		target := rel
		if !strings.Contains(alt, "/") {
			target = path.Base(rel)
		}
		if ok, _ := path.Match(alt, target); ok {
			return true
		}
	}
	return false
}

// argoGlobRegexp translates a gobwas glob without separators: "*" and "**" are any text, "?"
// one character, [...] and [!...] a class, {a,b} alternatives (nested), and a backslash quotes
// the next character.
func argoGlobRegexp(pattern string) (*regexp.Regexp, bool) {
	t := globTranslator{runes: []rune(pattern)}
	t.b.WriteString("^")
	for t.i = 0; t.i < len(t.runes); t.i++ {
		if !t.token() {
			return nil, false
		}
	}
	if t.depth != 0 {
		return nil, false
	}
	re, err := regexp.Compile(t.b.String() + "$")
	return re, err == nil
}

// globTranslator is the state of one argoGlobRegexp translation.
type globTranslator struct {
	runes    []rune
	i, depth int
	b        strings.Builder
}

// token translates the token at i, moving i to its last rune; false for a pattern that does not
// compile.
func (t *globTranslator) token() bool {
	switch c := t.runes[t.i]; {
	case c == '\\':
		if t.i+1 == len(t.runes) {
			return false
		}
		t.i++
		t.b.WriteString(regexp.QuoteMeta(string(t.runes[t.i])))
	case c == '*':
		t.b.WriteString(".*")
	case c == '?':
		t.b.WriteString(".")
	case c == '[':
		return t.class()
	case c == '{':
		t.depth++
		t.b.WriteString("(?:")
	case c == '}' && t.depth > 0:
		t.depth--
		t.b.WriteString(")")
	case c == ',' && t.depth > 0:
		t.b.WriteString("|")
	default:
		t.b.WriteString(regexp.QuoteMeta(string(c)))
	}
	return true
}

// class translates the character class that starts at i, moving i to its closing bracket.
func (t *globTranslator) class() bool {
	end := t.i + 1
	for end < len(t.runes) && t.runes[end] != ']' {
		end++
	}
	if end == len(t.runes) || end == t.i+1 {
		return false
	}
	t.b.WriteString(globClass(t.runes[t.i+1 : end]))
	t.i = end
	return true
}

// globClass is a gobwas character class as a regular expression class: "!" first negates it,
// "a-z" is a range.
func globClass(class []rune) string {
	var b strings.Builder
	b.WriteString("[")
	if class[0] == '!' {
		b.WriteString("^")
		class = class[1:]
	}
	for i, c := range class {
		if c == '-' && i > 0 && i < len(class)-1 {
			b.WriteRune('-')
			continue
		}
		if strings.ContainsRune(`\]^[-`, c) {
			b.WriteRune('\\')
		}
		b.WriteRune(c)
	}
	return b.String() + "]"
}

// argoDestination: a destination named by cluster name or a remote server is resolved through
// an Argo CD cluster Secret, which is often registered at bootstrap and never committed.
func (b *builder) argoDestination(dep string, dest map[string]any) {
	server := nestedStr(dest, "server")
	name := nestedStr(dest, "name")
	if strings.Contains(server+name, "{{") {
		return // resolved per generated Application
	}
	if name == "in-cluster" || server == "https://kubernetes.default.svc" || (name == "" && server == "") {
		return
	}
	if secret := b.clusterSecret(name, server); secret != "" {
		b.g.edge(secret, dep, EdgeReads, "spec.destination (cluster Secret held in the tree)")
		return
	}
	b.g.edge(b.g.node(KindCluster, "Argo CD cluster "+name+server), dep, EdgeReads,
		"spec.destination (deployment context; cluster Secret not in the tree)")
}

// clusterSecret finds an Argo CD cluster Secret in the tree by name or server.
func (b *builder) clusterSecret(name, server string) string {
	for _, d := range b.docs {
		if d.obj.GetKind() != "Secret" || d.obj.GetLabels()["argocd.argoproj.io/secret-type"] != "cluster" {
			continue
		}
		data := nested(d.obj.Object, "stringData")
		if (name != "" && nestedStr(data, "name") == name) || (server != "" && nestedStr(data, "server") == server) {
			return d.id
		}
	}
	return ""
}

// argoApplicationSet: generators decide which Applications exist. A git directories generator of
// this tree is resolved against it, one Application per matching directory, so "creating a
// folder deploys an app" becomes a controls-discovery edge. Any other generator reads an input
// set the graph does not model, and is a gap.
func (b *builder) argoApplicationSet(in instance) {
	dep := b.deployerOf(in)
	apps := b.g.node(KindExpanded, strings.TrimPrefix(dep, "deployer:"))
	b.g.edge(dep, apps, EdgeProduces, "generated Applications")
	template := nested(in.obj.Object, "spec", "template")
	gens := nestedList(in.obj.Object, "spec", "generators")
	b.argoGenerators(dep, apps, template, gens, "spec.generators")
	tmplPath := nestedStr(template, "spec", "source", "path")
	if !b.onlyDirectoryGenerators(gens) || (tmplPath != "{{.path.path}}" && tmplPath != "{{path}}") {
		b.g.gapf(apps, "%s: the generated Applications are not modeled beyond git directory generators", dep)
		return
	}
	for _, dir := range b.generatedDirs(gens) {
		app := instance{
			chain: in.chain + "[" + dir + "]", entry: in.entry, decl: in.decl, near: in.near,
			depth: in.depth, idents: in.idents,
		}
		appDep := b.g.node(KindDeployer, app.chain)
		b.g.edge(apps, appDep, EdgeProduces, "spec.generators directories "+dir)
		b.g.edge(b.g.node(KindFile, dir+"/"), appDep, EdgeControlsDiscovery,
			"spec.generators directories (the directory existing creates the app)")
		stamped := copyObject(template)
		if src := nested(stamped, "spec", "source"); src != nil {
			src["path"] = dir
			_ = unstructured.SetNestedMap(stamped, src, "spec", "source")
		}
		b.argoApplication(app, appDep, stamped)
	}
}

// onlyDirectoryGenerators reports generators that are all git directory generators of this tree.
func (b *builder) onlyDirectoryGenerators(gens []map[string]any) bool {
	if len(gens) == 0 {
		return false
	}
	for _, gen := range gens {
		git := nested(gen, "git")
		if len(gen) != 1 || git == nil || !b.isSelf(nestedStr(git, "repoURL")) ||
			len(nestedList(git, "directories")) == 0 || len(nestedList(git, "files")) > 0 {
			return false
		}
	}
	return true
}

// generatedDirs lists the directories the git directory generators yield.
func (b *builder) generatedDirs(gens []map[string]any) []string {
	set := map[string]struct{}{}
	for _, gen := range gens {
		var include, exclude []string
		for _, dir := range nestedList(gen, "git", "directories") {
			if ex, _, _ := unstructured.NestedBool(dir, "exclude"); ex {
				exclude = append(exclude, nestedStr(dir, "path"))
			} else {
				include = append(include, nestedStr(dir, "path"))
			}
		}
		for _, dir := range b.allDirs() {
			if matchesAny(include, dir) && !matchesAny(exclude, dir) {
				set[dir] = struct{}{}
			}
		}
	}
	return sortedKeys(set)
}

func (b *builder) argoGenerators(dep, apps string, template map[string]any, gens []map[string]any, field string) {
	for i, gen := range gens {
		f := fmt.Sprintf("%s[%d]", field, i)
		for kind, raw := range gen {
			body, _ := raw.(map[string]any)
			switch kind {
			case "git":
				b.argoGitGeneratorInputs(apps, body, f+".git")
			case "clusters":
				b.argoClusterGenerator(dep, apps, template, body, f+".clusters")
			case "matrix", "merge":
				b.argoGenerators(dep, apps, template, nestedList(body, "generators"), f+"."+kind+".generators")
			case "list":
				b.g.edge(dep, apps, EdgeSupplies, f+".list")
			case "pullRequest", "scmProvider", "plugin", "clusterDecisionResource":
				b.g.edge(b.g.node(KindExternal, "ApplicationSet "+kind+" generator"), apps, EdgeSupplies, f+"."+kind)
				b.g.gapf(dep, "%s: %s.%s reads its input set outside the tree", dep, f, kind)
			}
		}
	}
}

// argoGitGeneratorInputs draws what a git generator reads: the directories whose membership
// decides the Applications, and the files a files generator reads.
func (b *builder) argoGitGeneratorInputs(apps string, gen map[string]any, field string) {
	if !b.isSelf(nestedStr(gen, "repoURL")) {
		b.g.edge(b.g.node(KindExternal, nestedStr(gen, "repoURL")), apps, EdgeSupplies, field)
		return
	}
	for _, dir := range nestedList(gen, "directories") {
		if ex, _, _ := unstructured.NestedBool(dir, "exclude"); ex {
			continue
		}
		pattern := nestedStr(dir, "path")
		b.g.edge(b.g.node(KindFile, staticDir(pattern)+"/"), apps, EdgeControlsDiscovery,
			field+".directories "+pattern+" (a new matching directory creates an Application)")
	}
	for _, file := range nestedList(gen, "files") {
		pattern := nestedStr(file, "path")
		b.g.edge(b.g.node(KindFile, staticDir(pattern)+"/"), apps, EdgeControlsDiscovery,
			field+".files "+pattern+" (a new matching file creates an Application)")
		for _, p := range sortedKeys(b.tree) {
			if ok, _ := path.Match(pattern, p); ok {
				b.g.edge(
					b.g.node(KindFile, p),
					apps,
					EdgeSupplies,
					field+".files "+pattern+" (one Application per file)",
				)
			}
		}
	}
}

// clusterMetaPattern is a cluster generator template reading a cluster Secret's metadata.
var clusterMetaPattern = regexp.MustCompile(`\.metadata\.(labels|annotations)(?:\.([A-Za-z0-9_-]+)|\s+"([^"]+)")`)

// clusterMetadataReads names the cluster Secret fields a template reads, always including the
// cluster's name and server, which every clusters generator yields.
func clusterMetadataReads(raw []byte) []string {
	set := map[string]struct{}{}
	for _, m := range clusterMetaPattern.FindAllSubmatch(raw, -1) {
		set[string(m[1])+"."+string(m[2])+string(m[3])] = struct{}{}
	}
	for _, f := range []string{".name", ".server"} {
		if bytes.Contains(raw, []byte("{{"+f+"}}")) || bytes.Contains(raw, []byte("{{ "+f+" }}")) ||
			bytes.Contains(raw, []byte(f+"}}")) {
			set[strings.TrimPrefix(f, ".")] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func matchesAny(patterns []string, dir string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, dir); ok {
			return true
		}
	}
	return false
}

// allDirs lists every directory of the tree, sorted.
func (b *builder) allDirs() []string {
	set := map[string]struct{}{}
	for p := range b.tree {
		for dir := slashDir(p); dir != "." && dir != ""; dir = slashDir(dir) {
			set[dir] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// argoClusterGenerator: the clusters generator yields one Application per registered cluster
// Secret its selector matches. The tree can hold some of those Secrets; it can never prove it
// holds all of them, because `argocd cluster add` registers one without a commit.
func (b *builder) argoClusterGenerator(dep, apps string, template, gen map[string]any, field string) {
	selector := nested(gen, "selector", "matchLabels")
	for _, d := range b.docs {
		labels := d.obj.GetLabels()
		if d.obj.GetKind() != "Secret" || labels["argocd.argoproj.io/secret-type"] != "cluster" {
			continue
		}
		match := true
		for k, v := range selector {
			if fmt.Sprint(v) != labels[k] {
				match = false
			}
		}
		if match {
			b.g.edge(d.id, apps, EdgeSupplies, field+" (cluster Secret held in the tree)")
		}
	}
	raw, _ := yaml.Marshal(template)
	reads := clusterMetadataReads(raw)
	b.g.edge(b.g.node(KindCluster, "Argo CD cluster Secrets matching "+fmt.Sprint(selector)), apps, EdgeSupplies,
		field+" (registered clusters; template reads "+strings.Join(reads, ",")+")")
	b.g.gapf(dep, "%s: %s matches registered cluster Secrets, which the tree cannot enumerate", dep, field)
}
