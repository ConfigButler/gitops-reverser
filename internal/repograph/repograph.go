// SPDX-License-Identifier: Apache-2.0

// Package repograph says what the dependency graph of a repository tells about its folders, in
// words a team acts on: which Flux or Argo CD object applies a folder and what it transforms, what
// reads a file, and where the graph is blind. The graph is the one the operator's writer builds
// (docs/spec/dependency-graph-on-the-write-path.md), drawn over a checkout on disk.
//
// Both onboarding operations ask it: the check of one folder (internal/onboarding) and the scan of
// the whole repository (ScanRepo, which hands the scanner the graph it cannot import itself).
package repograph

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Repo is the dependency graph of one repository.
type Repo struct {
	g *depgraph.Graph
	// declared memoizes declaredAppliers, and unread the manifests it could not read, each with why.
	declared []declaredApplier
	unread   []string
	read     bool
	// out are the graph's edges by the node they leave, built on first use.
	out map[string][]depgraph.Edge
}

// Open reads the repository at root and builds its graph. selfURLs are the Git URLs that address it,
// so a deployer whose source names one reads this repository; targets are the GitTargets whose
// folders the graph builds as their writers do.
func Open(root string, selfURLs []string, targets []depgraph.Target) (*Repo, error) {
	g, err := depgraph.FromDir(root, depgraph.Options{SelfURLs: selfURLs, Targets: targets})
	if err != nil {
		return nil, err
	}
	return &Repo{g: g}, nil
}

// Graph is the graph itself, for the queries this package does not word.
func (r *Repo) Graph() *depgraph.Graph { return r.g }

// AppliedBy are the Flux and Argo CD objects that apply the folder, and those that may.
func (r *Repo) AppliedBy(folder string) manifestanalyzer.AppliedBy {
	r.declaredAppliers()
	// A manifest that was not read may declare an applier of the folder: Unknown names each.
	out := manifestanalyzer.AppliedBy{Appliers: []manifestanalyzer.ApplierAnswer{}, Complete: len(r.unread) == 0}
	applying := r.g.DeployersApplying(folder)
	for _, dep := range applying {
		a := r.describeApplier(dep)
		a.Applies = manifestanalyzer.ApplierApplies
		out.Appliers = append(out.Appliers, a)
	}
	var deployers []string
	for id, kind := range r.g.Nodes() {
		if kind == depgraph.KindDeployer && !slices.Contains(applying, id) {
			deployers = append(deployers, id)
		}
	}
	sort.Strings(deployers)
	drawn := map[string]bool{}
	for _, dep := range append(append([]string(nil), applying...), deployers...) {
		drawn[r.deployerKey(dep)] = true
	}
	for _, dep := range deployers {
		obj := r.g.DeployerObject(dep)
		if obj == nil || !pathsMeet(deployerPaths(obj), folder) {
			continue
		}
		reason, unknown := r.unknownSource(dep, obj)
		if !unknown {
			continue
		}
		a := r.describeApplier(dep)
		a.Applies, a.Reason = manifestanalyzer.ApplierMayApply, reason
		out.Appliers = append(out.Appliers, a)
		out.Complete = false
	}
	// An applier the repository declares and the graph does not draw: what would apply it reads a
	// source the graph cannot tie to this repository, so neither can it. Its path still says which
	// folders it may apply.
	for _, d := range r.declaredAppliers() {
		if drawn[d.key] || !pathsMeet(deployerPaths(d.obj), folder) {
			continue
		}
		a := manifestanalyzer.ApplierAnswer{
			Name: d.name, Kind: d.obj.GetKind(), Paths: deployerPaths(d.obj), Applies: manifestanalyzer.ApplierMayApply,
			Reason: unknownSourceReason(d.obj),
		}
		a.Transforms, a.ChangesCoverage = transformsOf(d.obj)
		out.Appliers = append(out.Appliers, a)
		out.Complete = false
	}
	return out
}

// declaredApplier is a Flux Kustomization or Argo CD Application a document of the repository
// declares, named as DeployerName names a deployer.
type declaredApplier struct {
	name string
	// key is the file that declares it, its kind and its name: what a drawn deployer is matched by,
	// since a parent may fill in its namespace.
	key string
	obj *unstructured.Unstructured
}

// applierKey names an applier by the file that declares it, its kind and its name.
func applierKey(file, kind, name string) string { return file + "|" + kind + "|" + name }

// deployerKey is the applierKey of a deployer the graph draws: the file of the document that
// produces it, "" when none does.
func (r *Repo) deployerKey(dep string) string {
	obj := r.g.DeployerObject(dep)
	if obj == nil {
		return ""
	}
	for _, n := range r.g.Sources(dep, depgraph.EdgeProduces) {
		if key, ok := strings.CutPrefix(n, string(depgraph.KindDocument)+":"); ok {
			file, _, _ := strings.Cut(key, "#")
			return applierKey(file, obj.GetKind(), obj.GetName())
		}
	}
	return ""
}

// declaredAppliers are the Flux Kustomizations and Argo CD Applications the documents of the
// repository declare, whether or not the graph draws them, sorted by name.
func (r *Repo) declaredAppliers() []declaredApplier {
	if r.read {
		return r.declared
	}
	r.read = true
	for _, file := range r.g.FilesUnder(".") {
		if !manifestanalyzer.MayHoldManifests(file) {
			continue
		}
		content, _, err := r.g.File(file)
		if err != nil {
			r.unread = append(r.unread, fmt.Sprintf("%s is not read, so whether it declares a Flux or Argo CD object "+
				"that applies the folder is unknown: %v", file, err))
			continue
		}
		for _, o := range declaredObjects(content) {
			if !isApplierKind(o) {
				continue
			}
			r.declared = append(r.declared, declaredApplier{
				name: fmt.Sprintf("%s %s (declared at %s)", o.GetKind(),
					qualifiedName(o.GetNamespace(), o.GetName()), file),
				key: applierKey(file, o.GetKind(), o.GetName()),
				obj: o,
			})
		}
	}
	sort.Slice(r.declared, func(i, j int) bool { return r.declared[i].name < r.declared[j].name })
	return r.declared
}

// declaredObjects are the objects a file declares: each document, and each item of a list in place of
// the list, as the graph reads them. The file is split once.
func declaredObjects(content []byte) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, body := range manifestedit.DocumentBodies(content) {
		obj := &unstructured.Unstructured{}
		if yaml.Unmarshal(body, &obj.Object) != nil || obj.Object == nil {
			continue
		}
		if items, isList := depgraph.ListItems(obj); isList {
			out = append(out, items...)
			continue
		}
		out = append(out, obj)
	}
	return out
}

// isApplierKind reports a Flux Kustomization or an Argo CD Application: an object that applies a
// folder of a repository by its path.
func isApplierKind(obj *unstructured.Unstructured) bool {
	group := obj.GroupVersionKind().Group
	switch obj.GetKind() {
	case "Kustomization":
		return group == "kustomize.toolkit.fluxcd.io"
	case "Application":
		return group == "argoproj.io"
	}
	return false
}

// describeApplier is a deployer as a report names it.
func (r *Repo) describeApplier(dep string) manifestanalyzer.ApplierAnswer {
	a := manifestanalyzer.ApplierAnswer{Name: r.DeployerName(dep)}
	if obj := r.g.DeployerObject(dep); obj != nil {
		a.Kind = obj.GetKind()
		a.Paths = deployerPaths(obj)
		a.Transforms, a.ChangesCoverage = transformsOf(obj)
	}
	return a
}

// DeployerName names a deployer as its cluster names the object, "<Kind> <namespace>/<name>", with
// the file whose document declares it: one a parent deployer applies is named by that document too,
// not by the parent's chain.
func (r *Repo) DeployerName(dep string) string {
	obj := r.g.DeployerObject(dep)
	if obj == nil {
		return r.g.DeployerName(dep)
	}
	name := fmt.Sprintf("%s %s", obj.GetKind(), qualifiedName(obj.GetNamespace(), obj.GetName()))
	for _, n := range r.g.Sources(dep, depgraph.EdgeProduces) {
		if key, ok := strings.CutPrefix(n, string(depgraph.KindDocument)+":"); ok {
			file, _, _ := strings.Cut(key, "#")
			return fmt.Sprintf("%s (declared at %s)", name, file)
		}
	}
	return name
}

// qualifiedName is namespace/name, or name.
func qualifiedName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}

// unknownSource says why the graph cannot tie a deployer's source to this repository, and whether
// it cannot: the source names a URL that is not one of the self URLs, or a source the repository
// does not hold.
func (r *Repo) unknownSource(dep string, obj *unstructured.Unstructured) (string, bool) {
	external := slices.ContainsFunc(r.g.Sources(dep, depgraph.EdgeReads), func(n string) bool {
		return r.g.Kind(n) == depgraph.KindExternal
	})
	unbound := slices.ContainsFunc(r.g.GapsReached([]string{dep}), func(gap depgraph.Gap) bool {
		return strings.Contains(gap.Reason, "is not one of this tree's URLs")
	})
	if !external && !unbound {
		return "", false
	}
	return unknownSourceReason(obj), true
}

// unknownSourceReason says the source of an applier is not known to be this repository.
func unknownSourceReason(obj *unstructured.Unstructured) string {
	source := "its source"
	if url := sourceURL(obj); url != "" {
		source = fmt.Sprintf("its source, %s,", url)
	}
	return source + " is not known to be this repository: if it is, pass --self-url with the URL it uses"
}

// sourceURL is the repository URL an Argo CD Application names; a Flux object names its source by
// reference, and says nothing here.
func sourceURL(obj *unstructured.Unstructured) string {
	if url, _, _ := unstructured.NestedString(obj.Object, "spec", "source", "repoURL"); url != "" {
		return url
	}
	sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
	for _, s := range sources {
		if m, ok := s.(map[string]any); ok {
			if url, _ := m["repoURL"].(string); url != "" {
				return url
			}
		}
	}
	return ""
}

// deployerPaths are the folders a deployer applies, as slash paths from the repository root: a Flux
// Kustomization's spec.path, an Argo CD Application's source paths.
func deployerPaths(obj *unstructured.Unstructured) []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, CleanSlash(p))
		}
	}
	switch obj.GetKind() {
	case "Kustomization":
		p, _, _ := unstructured.NestedString(obj.Object, "spec", "path")
		if strings.TrimSpace(p) == "" {
			p = "." // Flux applies the source's root when spec.path is omitted
		}
		add(p)
	case "Application":
		p, _, _ := unstructured.NestedString(obj.Object, "spec", "source", "path")
		add(p)
		sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
		for _, s := range sources {
			if m, ok := s.(map[string]any); ok {
				p, _ := m["path"].(string)
				add(p)
			}
		}
	}
	return out
}

// pathsMeet reports a path at or above the folder, or within it: what a deployer of that path may
// apply of the folder.
func pathsMeet(paths []string, folder string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return Within(folder, p) || Within(p, folder) })
}

// fluxTransform is a field of a Flux Kustomization that changes what it applies on the way to the
// cluster; coverage says it can change an object's namespace, name or labels, and with them which
// rule covers it.
type fluxTransform struct {
	field    string
	coverage bool
}

// fluxTransforms are the Flux Kustomization's transforms.
func fluxTransforms() []fluxTransform {
	return []fluxTransform{
		{"targetNamespace", true}, {"postBuild", true}, {"patches", true}, {"commonMetadata", true},
		{"namePrefix", true}, {"nameSuffix", true}, {"components", true}, {"images", false},
	}
}

// argoKustomizeChangesCoverage reports an Argo CD source's kustomize option that can change an
// object's namespace, name or labels.
func argoKustomizeChangesCoverage(option string) bool {
	switch option {
	case "namespace", "namePrefix", "nameSuffix", "commonLabels", "patches", "components", "labelWithoutSelector":
		return true
	}
	return false
}

// transformsOf names the transforms a deployer injects, and whether one can change coverage. An
// Argo CD Application's destination namespace is not one: it only fills the namespace of an object
// that has none, which coverage already reports as unknown.
func transformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	switch obj.GetKind() {
	case "Kustomization":
		return fluxTransformsOf(obj)
	case "Application":
		return argoTransformsOf(obj)
	}
	return nil, false
}

// fluxTransformsOf names the transforms a Flux Kustomization sets.
func fluxTransformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	var out []string
	coverage := false
	for _, t := range fluxTransforms() {
		v, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", t.field)
		if !found || emptyValue(v) {
			continue
		}
		name := "spec." + t.field
		if s, ok := v.(string); ok {
			name += ": " + s
		}
		out = append(out, name)
		coverage = coverage || t.coverage
	}
	return out, coverage
}

// argoTransformsOf names the transforms the sources of an Argo CD Application set: a kustomize
// option, Helm, a plugin, or directory options.
func argoTransformsOf(obj *unstructured.Unstructured) ([]string, bool) {
	var out []string
	coverage := false
	for _, src := range applicationSources(obj) {
		for _, field := range []string{"helm", "plugin", "directory"} {
			if v, ok := src.spec[field]; ok && !emptyValue(v) {
				out = append(out, src.field+"."+field)
				coverage = coverage || field != "directory"
			}
		}
		kustomize, _ := src.spec["kustomize"].(map[string]any)
		for _, key := range sortedMapKeys(kustomize) {
			if key != "version" && !emptyValue(kustomize[key]) {
				out = append(out, src.field+".kustomize."+key)
				coverage = coverage || argoKustomizeChangesCoverage(key)
			}
		}
	}
	return out, coverage
}

// emptyValue reports a field set to nothing: null, "", [] or {}. It transforms nothing.
func emptyValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	default:
		return false
	}
}

// applicationSource is one source of an Argo CD Application, with the field that holds it.
type applicationSource struct {
	field string
	spec  map[string]any
}

func applicationSources(obj *unstructured.Unstructured) []applicationSource {
	var out []applicationSource
	if src, found, _ := unstructured.NestedMap(obj.Object, "spec", "source"); found {
		out = append(out, applicationSource{field: "spec.source", spec: src})
	}
	sources, _, _ := unstructured.NestedSlice(obj.Object, "spec", "sources")
	for i, s := range sources {
		if m, ok := s.(map[string]any); ok {
			out = append(out, applicationSource{field: fmt.Sprintf("spec.sources[%d]", i), spec: m})
		}
	}
	return out
}

// BuildFailure is a build of a folder that fails.
type BuildFailure struct {
	// Dir is the build's directory, a slash path from the repository root.
	Dir string
	// Err is why it fails.
	Err string
}

// Unknown says, in words a team can act on, where the graph is blind about the folder: the builds
// of it that fail, the gaps of its builds, and the gaps at what its files become. A gap at an
// applier already listed in applied is left out: the applier says it. So is the gap at a file of the
// folder nothing is known to read: the GitTarget being checked or proposed reads it.
func (r *Repo) Unknown(folder string, failures []BuildFailure, buildGaps []depgraph.Gap,
	applied manifestanalyzer.AppliedBy,
) []string {
	gaps := append([]depgraph.Gap(nil), buildGaps...)
	gaps = append(gaps, r.g.GapsReached(r.reached(folder))...)
	listed := map[string]bool{}
	for _, a := range applied.Appliers {
		listed[a.Name] = true
	}
	r.declaredAppliers()
	out := append([]string{}, r.unread...)
	seen := map[string]bool{}
	for _, f := range failures {
		text := fmt.Sprintf("the kustomize build of %s fails, so what it renders is unknown: %s", f.Dir, f.Err)
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	for _, gap := range gaps {
		if r.g.Kind(gap.Node) == depgraph.KindDeployer && listed[r.DeployerName(gap.Node)] &&
			strings.Contains(gap.Reason, unboundSourceGap) {
			continue // the applier's "may apply" answer says it
		}
		if file, unread := strings.CutSuffix(gap.Reason, ": "+depgraph.UnreadFileReason); unread &&
			Within(file, folder) {
			continue
		}
		text := r.describeGap(gap)
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	return out
}

// unboundSourceGap is how the graph words a deployer whose source it cannot tie to this repository:
// the gap an applier's "may apply" answer explains.
const unboundSourceGap = "is not one of this tree's URLs"

// reached is every node the folder's files reach: what they become, and the Flux and Argo CD objects
// that declare or apply it. The walk stops at such an object, but for the output it materialises
// itself (a chart release): what it goes on to apply elsewhere is that folder's to tell. Nor does it
// follow a source to what it lets a deployer find (controls-discovery), or a Flux Kustomization to
// the objects it applies (may-influence): a cluster folder reaches every object of the repository
// that way.
func (r *Repo) reached(folder string) []string {
	if r.out == nil {
		r.out = map[string][]depgraph.Edge{}
		for _, e := range r.g.Edges() {
			r.out[e.From] = append(r.out[e.From], e)
		}
	}
	seen := map[string]struct{}{}
	var queue []string
	for _, f := range r.g.FilesUnder(folder) {
		start := string(depgraph.KindFile) + ":" + f
		if _, done := seen[start]; !done {
			seen[start] = struct{}{}
			queue = append(queue, start)
		}
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		deployer := r.g.Kind(n) == depgraph.KindDeployer
		for _, e := range r.out[n] {
			if e.Kind == depgraph.EdgeControlsDiscovery || e.Kind == depgraph.EdgeMayInfluence ||
				(deployer && r.g.Kind(e.To) != depgraph.KindExpanded) {
				continue
			}
			if _, done := seen[e.To]; !done {
				seen[e.To] = struct{}{}
				queue = append(queue, e.To)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// describeGap words one gap for a report: a failed build by its directory and error, and a deployer
// by the name its cluster knows it by rather than its node.
func (r *Repo) describeGap(gap depgraph.Gap) string {
	if dir, ok := strings.CutPrefix(gap.Node, string(depgraph.KindBuild)+":"); ok {
		if _, err, failed := strings.Cut(gap.Reason, " fails: "); failed {
			return fmt.Sprintf("the kustomize build of %s fails, so what it renders is unknown: %s", dir, err)
		}
	}
	reason := gap.Reason
	_, chain, _ := strings.Cut(gap.Node, ":")
	if dep := string(depgraph.KindDeployer) + ":" + chain; r.g.Kind(dep) == depgraph.KindDeployer {
		reason = strings.ReplaceAll(reason, dep, r.DeployerName(dep))
	}
	return "the repository does not tell: " + reason
}

// ReadersOf describes what reads a file of the repository, for a person.
func (r *Repo) ReadersOf(file string) []string {
	var out []string
	for _, reader := range r.g.ReadersOf(file) {
		out = append(out, r.describeReader(reader))
	}
	return out
}

// The parts of a generator node's key, "<dir>|<Kind>|<namespace>|<name>", and of a transformer's,
// "<dir>|<builtin>|<name>".
const (
	generatorKeyParts   = 4
	transformerKeyParts = 3
)

func (r *Repo) describeReader(reader depgraph.Reader) string {
	kind := r.g.Kind(reader.Node)
	key := strings.TrimPrefix(reader.Node, string(kind)+":")
	parts := strings.Split(key, "|")
	if kind == depgraph.KindBuild {
		return fmt.Sprintf("the kustomize build of %s (%s)", key, reader.How)
	}
	if kind == depgraph.KindGenerator && len(parts) == generatorKeyParts {
		return fmt.Sprintf("the %s generator %s of %s (%s)", parts[1], parts[3], parts[0], reader.How)
	}
	if kind == depgraph.KindTransformer && len(parts) == transformerKeyParts {
		return fmt.Sprintf("the %s %s of %s (%s)", parts[1], parts[2], parts[0], reader.How)
	}
	if kind == depgraph.KindDeployer {
		return fmt.Sprintf("%s (%s)", r.DeployerName(reader.Node), reader.How)
	}
	return fmt.Sprintf("%s (%s)", reader.Node, reader.How)
}

// Within reports a slash path at or under dir; "" and "." are the whole repository.
func Within(p, dir string) bool {
	if dir == "" || dir == "." {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// CleanSlash is a path as the graph keys it: slash, relative, clean, "." for the root.
func CleanSlash(p string) string {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(p)), "/")
	if cleaned == "" {
		return "."
	}
	return cleaned
}

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
