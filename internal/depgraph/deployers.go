// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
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

func (b *builder) addDeployers() {
	byKind := map[string]func(sourceDoc){
		groupFluxKustomize + "/Kustomization": b.fluxKustomization,
		fluxHelmGroup + "/HelmRelease":        b.fluxHelmRelease,
		groupFluxSource + "/*":                b.fluxSource,
		groupFluxImage + "/*":                 b.fluxImage,
		groupFluxOperator + "/*":              b.fluxOperator,
		groupArgo + "/Application":            func(d sourceDoc) { b.argoApplication(d.obj.Object, b.deployer(d)) },
		groupArgo + "/ApplicationSet":         b.argoApplicationSet,
		"external-secrets.io/ExternalSecret":  b.materialisedSecret,
		"bitnami.com/SealedSecret":            b.materialisedSecret,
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

func (b *builder) deployer(d sourceDoc) string {
	id := b.g.node(KindDeployer, strings.TrimPrefix(d.id, string(KindDocument)+":"))
	b.g.edge(d.id, id, EdgeProduces, "declares")
	return id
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
	for id, obj := range b.objects {
		if obj.GetKind() != kind || obj.GetName() != name {
			continue
		}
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

func nested(obj map[string]any, fields ...string) map[string]any {
	m, _, _ := unstructured.NestedMap(obj, fields...)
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

// fluxKustomization: a Flux Kustomization builds spec.path of its source, then substitutes,
// decrypts and applies the result, possibly to another cluster.
func (b *builder) fluxKustomization(d sourceDoc) {
	dep := b.deployer(d)
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	srcKind := nestedStr(spec, "sourceRef", "kind")
	srcName := nestedStr(spec, "sourceRef", "name")
	srcNS := nestedStr(spec, "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = ns
	}
	src, inTree := b.objectRef(srcKind, srcNS, srcName)
	b.g.edge(src, dep, EdgeReads, "spec.sourceRef"+refNote(inTree))

	outputs := []string(nil)
	if b.sourceIsSelf(srcKind, srcNS, srcName) {
		outputs = b.applyFluxPath(dep, strings.TrimPrefix(path.Clean(nestedStr(spec, "path")), "/"))
	} else {
		b.g.gapf(dep, "%s: source %s/%s is not bound to this tree", dep, srcKind, srcName)
		b.g.edge(dep, b.g.node(KindExpanded, strings.TrimPrefix(dep, "deployer:")), EdgeProduces, "out-of-tree source")
	}

	b.fluxSubstitution(dep, spec, ns, outputs)
	b.fluxDecryption(dep, spec, ns, outputs)
	b.remoteCluster(dep, spec, ns)
	b.fluxTransforms(dep, spec, outputs)
}

// fluxSubstitution draws the post-build substitution sources of a Flux Kustomization.
func (b *builder) fluxSubstitution(dep string, spec map[string]any, ns string, outputs []string) {
	inline := nested(spec, "postBuild", "substitute")
	notInline := func(v string) bool { _, ok := inline[v]; return !ok }
	for i, ref := range nestedList(spec, "postBuild", "substituteFrom") {
		from, _ := b.objectRef(nestedStr(ref, "kind"), ns, nestedStr(ref, "name"))
		_, inTree := b.objects[from]
		field := fmt.Sprintf("spec.postBuild.substituteFrom[%d]", i)
		if opt, _, _ := unstructured.NestedBool(ref, "optional"); opt {
			field += " optional"
		}
		b.g.edge(from, dep, EdgeReads, field+refNote(inTree))
		b.substitutionEdges(from, outputs, field, notInline)
	}
	if len(inline) > 0 {
		b.substitutionEdges(definitionOf(dep), outputs, "spec.postBuild.substitute",
			func(v string) bool { return !notInline(v) })
	}
}

// fluxDecryption draws the SOPS key onto every encrypted output.
func (b *builder) fluxDecryption(dep string, spec map[string]any, ns string, outputs []string) {
	if name := nestedStr(spec, "decryption", "secretRef", "name"); name != "" {
		key, inTree := b.objectRef("Secret", ns, name)
		b.g.edge(key, dep, EdgeReads, "spec.decryption.secretRef"+refNote(inTree))
		for _, o := range outputs {
			if _, encrypted := b.objects[o].Object["sops"]; encrypted {
				b.g.edge(key, o, EdgeSupplies, "SOPS decryption key")
			}
		}
	}
}

// fluxTransforms draws the transforms a Flux Kustomization applies on top of the build.
func (b *builder) fluxTransforms(dep string, spec map[string]any, outputs []string) {
	def := definitionOf(dep)
	for _, field := range []string{"patches", "images", "components", "commonMetadata", "namePrefix", "nameSuffix"} {
		if _, found := spec[field]; found {
			for _, o := range outputs {
				b.g.edge(def, o, EdgeMayInfluence, "spec."+field)
			}
		}
	}
	if tn := nestedStr(spec, "targetNamespace"); tn != "" {
		for _, o := range outputs {
			b.g.edge(def, o, EdgeSupplies, "spec.targetNamespace "+tn)
		}
	}
}

// definitionOf is the document that declares a deployer. A transform the deployer applies to its
// outputs is drawn from there, not from the deployer node: the deployer node is also reached by
// what it applies, and a change to one applied object must not reach every other one through the
// deployer's transforms. addRenderedDeclarations copies these edges to the declaration as a build
// renders it.
func definitionOf(dep string) string {
	return string(KindDocument) + ":" + strings.TrimPrefix(dep, string(KindDeployer)+":")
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

// applyFluxPath draws what a Flux Kustomization applies from dir: the build of dir when it holds
// a kustomization, or else what kustomize-controller generates, every YAML file under dir plus
// the build of every top-level kustomization below it.
func (b *builder) applyFluxPath(dep, dir string) []string {
	if dir == "" || dir == "." {
		dir = "."
	}
	if _, ok := b.builds[dir]; ok {
		return b.applyBuild(dep, dir, "spec.path")
	}
	if !b.dirExists(dir) {
		b.g.gapf(dep, "%s: spec.path %q is not in the tree", dep, dir)
		return nil
	}
	b.g.edge(b.g.node(KindFile, dir+"/"), dep, EdgeControlsDiscovery,
		"spec.path (generated kustomization: every file under it)")
	var outputs []string
	for _, sub := range b.topKustomizationsUnder(dir) {
		outputs = append(outputs, b.applyBuild(dep, sub, "spec.path (generated kustomization)")...)
	}
	for _, d := range b.docs {
		if !under(d.file, dir) || b.coveredByKustomization(d.file, dir) {
			continue
		}
		b.g.edge(d.id, dep, EdgeApplies, "spec.path (generated kustomization)")
		outputs = append(outputs, d.id)
	}
	return outputs
}

func (b *builder) applyBuild(dep, dir, field string) []string {
	outputs := b.render(dir)
	b.g.edge(b.g.node(KindBuild, dir), dep, EdgeControlsDiscovery, field)
	for _, o := range outputs {
		b.g.edge(o, dep, EdgeApplies, field)
	}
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

// tokenPattern is a Flux post-build variable: ${var}, with an optional default.
var tokenPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:?[-=][^}]*)?\}`)

// substitutionEdges draws a substitution source onto every output carrying a token it may
// supply. Flux substitutes only tokens, so an output without one is unaffected whatever the source
// holds. An inline variable overrides every substituteFrom source (kustomize-controller's
// pkg/kustomize/kustomize_varsub.go), so a source never supplies a variable set inline; beyond
// that, which source holds which variable is cluster state, so each may supply every other token.
func (b *builder) substitutionEdges(from string, outputs []string, field string, supplies func(string) bool) {
	const key = "kustomize.toolkit.fluxcd.io/substitute"
	for _, o := range outputs {
		obj := b.objects[o]
		if obj.GetAnnotations()[key] == "disabled" || obj.GetLabels()[key] == "disabled" {
			continue
		}
		raw, err := yaml.Marshal(obj.Object)
		if err != nil {
			continue
		}
		var vars []string
		for _, v := range tokenNames(raw) {
			if supplies(v) {
				vars = append(vars, "${"+v+"}")
			}
		}
		if len(vars) > 0 {
			b.g.edge(from, o, EdgeSupplies, field+" "+strings.Join(vars, ","))
		}
	}
}

func tokenNames(raw []byte) []string {
	set := map[string]struct{}{}
	for _, m := range tokenPattern.FindAllSubmatch(raw, -1) {
		set[string(m[1])] = struct{}{}
	}
	return sortedKeys(set)
}

// fluxHelmRelease: a HelmRelease renders a chart from a source with values merged from inline
// values and valuesFrom references, then applies the release.
func (b *builder) fluxHelmRelease(d sourceDoc) {
	dep := b.deployer(d)
	spec := nested(d.obj.Object, "spec")
	ns := d.obj.GetNamespace()
	release := b.g.node(KindExpanded, strings.TrimPrefix(dep, "deployer:"))
	b.g.edge(dep, release, EdgeProduces, "chart render")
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
			if _, ok := b.g.Nodes["chart:"+dir]; ok {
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
		dep := b.deployer(d)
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

// fluxOperator: a ResourceSet expands templates over inputs, inline or from providers that read
// outside the tree.
func (b *builder) fluxOperator(d sourceDoc) {
	spec := nested(d.obj.Object, "spec")
	switch d.obj.GetKind() {
	case "ResourceSet":
		dep := b.deployer(d)
		out := b.g.node(KindExpanded, strings.TrimPrefix(dep, "deployer:"))
		b.g.edge(dep, out, EdgeProduces, "spec.resources x spec.inputs")
		for i, ref := range nestedList(spec, "inputsFrom") {
			from, inTree := b.objectRef(nestedStr(ref, "kind"), d.obj.GetNamespace(), nestedStr(ref, "name"))
			b.g.edge(from, out, EdgeSupplies, fmt.Sprintf("spec.inputsFrom[%d]", i)+refNote(inTree))
		}
	case "ResourceSetInputProvider":
		if url := nestedStr(spec, "url"); url != "" {
			b.g.edge(b.g.node(KindExternal, nestedStr(spec, "type")+" "+url), d.id, EdgeReads, "spec.url")
			b.g.gapf(d.id, "%s reads its inputs from %s: the input set is not in the tree", d.id, url)
		}
		if name := nestedStr(spec, "secretRef", "name"); name != "" {
			ref, inTree := b.objectRef("Secret", d.obj.GetNamespace(), name)
			b.g.edge(ref, d.id, EdgeReads, "spec.secretRef"+refNote(inTree))
		}
	}
}

// argoBuildEnv is the Argo CD build environment: variables the repo server sets per
// Application, two of them read from the destination cluster.
var argoBuildEnv = regexp.MustCompile(`\$\{?(ARGOCD_[A-Z_]+|KUBE_VERSION|KUBE_API_VERSIONS)\b`)

// argoApplication: an Application renders one or more sources and applies the result to its
// destination. app is the Application object, or the template an ApplicationSet stamps.
func (b *builder) argoApplication(app map[string]any, dep string) {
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
	for i, src := range sources {
		b.argoSource(dep, src, refs, fmt.Sprintf("source[%d]", i))
	}
	b.argoDestination(dep, nested(spec, "destination"))
	raw, _ := yaml.Marshal(spec)
	for _, m := range dedupeSorted(sortedMatches(argoBuildEnv, raw)) {
		switch m {
		case "KUBE_VERSION":
			b.g.edge(b.g.node(KindCluster, "Kubernetes version"), dep, EdgeSupplies, "$KUBE_VERSION of the destination")
		case "KUBE_API_VERSIONS":
			b.g.edge(
				b.g.node(KindCluster, "served API versions"),
				dep,
				EdgeSupplies,
				"$KUBE_API_VERSIONS of the destination",
			)
		default:
			b.g.edge(dep, dep, EdgeSupplies, "$"+m+" (build environment)")
		}
	}
}

func sortedMatches(re *regexp.Regexp, raw []byte) []string {
	var out []string
	for _, m := range re.FindAllSubmatch(raw, -1) {
		out = append(out, string(m[1]))
	}
	sort.Strings(out)
	return out
}

func (b *builder) argoSource(dep string, src map[string]any, refs map[string]string, field string) {
	repo := nestedStr(src, "repoURL")
	if chart := nestedStr(src, "chart"); chart != "" {
		ext := b.g.node(KindExternal, "helm:"+repo+"/"+chart+"@"+nestedStr(src, "targetRevision"))
		b.g.edge(ext, dep, EdgeReads, field+".chart")
		b.expandedOf(dep, field+" chart render")
	}
	if nestedStr(src, "ref") != "" && nestedStr(src, "path") == "" {
		return // a values-only source: read through $ref by the others
	}
	srcPath := nestedStr(src, "path")
	if srcPath != "" {
		switch {
		case strings.Contains(srcPath, "{{"):
			// an ApplicationSet template: argoApplicationSet resolves the path per generated app
		case !b.isSelf(repo):
			b.g.edge(b.g.node(KindExternal, repo+"//"+srcPath), dep, EdgeReads, field+".path")
		default:
			b.argoPath(dep, path.Clean(srcPath), src, field)
		}
	}
	for i, vf := range nestedStringList(src, "helm", "valueFiles") {
		b.argoValueFile(dep, vf, srcPath, refs, fmt.Sprintf("%s.helm.valueFiles[%d]", field, i))
	}
	for _, f := range []string{"values", "valuesObject", "parameters"} {
		if _, found := nested(src, "helm")[f]; found {
			b.g.edge(dep, dep, EdgeSupplies, field+".helm."+f)
		}
	}
	if plugin := nested(src, "plugin"); plugin != nil {
		b.g.edge(
			b.g.node(KindExternal, "config management plugin "+nestedStr(plugin, "name")),
			dep,
			EdgeReads,
			field+".plugin",
		)
		b.g.gapf(dep, "%s renders through a config management plugin: its inputs are unknown", dep)
	}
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

// argoPath draws what an Application applies from a path of this tree: a kustomize build, a
// chart, or a plain directory.
func (b *builder) argoPath(dep, dir string, src map[string]any, field string) {
	if _, ok := b.builds[dir]; ok {
		b.applyBuild(dep, dir, field+".path")
		return
	}
	if _, ok := b.g.Nodes["chart:"+dir]; ok {
		b.g.edge("chart:"+dir, dep, EdgeReads, field+".path")
		b.expandedOf(dep, field+" chart render")
		return
	}
	if !b.dirExists(dir) {
		b.g.gapf(dep, "%s: %s.path %q is not in the tree", dep, field, dir)
		return
	}
	recurse, _, _ := unstructured.NestedBool(src, "directory", "recurse")
	include := nestedStr(src, "directory", "include")
	exclude := nestedStr(src, "directory", "exclude")
	b.g.edge(b.g.node(KindFile, dir+"/"), dep, EdgeControlsDiscovery, field+" directory membership")
	for _, d := range b.docs {
		if !under(d.file, dir) {
			continue
		}
		rel := strings.TrimPrefix(d.file, dir+"/")
		if !recurse && strings.Contains(rel, "/") {
			continue
		}
		if !argoGlob(include, rel, true) || argoGlob(exclude, rel, false) {
			continue
		}
		b.g.edge(d.id, dep, EdgeApplies, field+".path directory")
	}
}

// expandedOf draws the edge to what a deployer materialises with no file. An ApplicationSet
// template is already such a node, and is its own output.
func (b *builder) expandedOf(dep, evidence string) {
	if b.g.Nodes[dep] == KindExpanded {
		return
	}
	b.g.edge(dep, b.g.node(KindExpanded, strings.TrimPrefix(dep, string(KindDeployer)+":")), EdgeProduces, evidence)
}

// argoGlob matches Argo CD's directory include/exclude: one glob or {a,b} alternatives, on the
// base name when the pattern has no slash.
func argoGlob(pattern, rel string, empty bool) bool {
	if pattern == "" {
		return empty
	}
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

// argoApplicationSet: generators decide which Applications exist; each one is a deployer with
// no home file. Git directory generators are resolved against the tree, so "creating a folder
// deploys an app" becomes a controls-discovery edge.
func (b *builder) argoApplicationSet(d sourceDoc) {
	dep := b.deployer(d)
	apps := b.g.node(KindExpanded, strings.TrimPrefix(dep, "deployer:"))
	b.g.edge(dep, apps, EdgeProduces, "generated Applications")
	template := nested(d.obj.Object, "spec", "template")
	b.argoGenerators(dep, apps, template, nestedList(d.obj.Object, "spec", "generators"), "spec.generators")
	b.argoApplication(template, apps)
}

func (b *builder) argoGenerators(
	dep, apps string, template map[string]any, gens []map[string]any, field string,
) {
	for i, gen := range gens {
		f := fmt.Sprintf("%s[%d]", field, i)
		for kind, raw := range gen {
			body, _ := raw.(map[string]any)
			switch kind {
			case "git":
				b.argoGitGenerator(apps, template, body, f+".git")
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

func (b *builder) argoGitGenerator(apps string, template, gen map[string]any, field string) {
	if !b.isSelf(nestedStr(gen, "repoURL")) {
		b.g.edge(b.g.node(KindExternal, nestedStr(gen, "repoURL")), apps, EdgeSupplies, field)
		return
	}
	var include, exclude []string
	for _, dir := range nestedList(gen, "directories") {
		if ex, _, _ := unstructured.NestedBool(dir, "exclude"); ex {
			exclude = append(exclude, nestedStr(dir, "path"))
		} else {
			include = append(include, nestedStr(dir, "path"))
		}
	}
	for _, pattern := range include {
		b.g.edge(b.g.node(KindFile, staticDir(pattern)+"/"), apps, EdgeControlsDiscovery,
			field+".directories "+pattern+" (a new matching directory creates an Application)")
	}
	for _, dir := range b.allDirs() {
		if !matchesAny(include, dir) || matchesAny(exclude, dir) {
			continue
		}
		app := b.g.node(KindDeployer, fmt.Sprintf("%s[%s]", strings.TrimPrefix(apps, "expanded:"), dir))
		b.g.edge(apps, app, EdgeProduces, field+".directories "+dir)
		b.g.edge(
			b.g.node(KindFile, dir+"/"),
			app,
			EdgeControlsDiscovery,
			field+".directories (the directory existing creates the app)",
		)
		if nestedStr(template, "spec", "source", "path") == "{{.path.path}}" ||
			nestedStr(template, "spec", "source", "path") == "{{path}}" {
			b.argoPath(app, dir, nested(template, "spec", "source"), "template.spec.source")
		}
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

// addArgoSourceOverrides: .argocd-source.yaml and .argocd-source-<app>.yaml in an
// Application's source path are merged over its spec.source, ahead of any file a reader looks at.
func (b *builder) addArgoSourceOverrides() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		base := path.Base(p)
		if !strings.HasPrefix(base, ".argocd-source") {
			continue
		}
		app := strings.TrimSuffix(strings.TrimPrefix(base, ".argocd-source-"), path.Ext(base))
		fileID := b.g.node(KindFile, p)
		matched := false
		for id, kind := range b.g.Nodes {
			if kind != KindDeployer || !strings.Contains(id, "#Application.argoproj.io/") {
				continue
			}
			obj := b.objects["doc:"+strings.TrimPrefix(id, "deployer:")]
			if obj == nil || path.Clean(nestedStr(obj.Object, "spec", "source", "path")) != slashDir(p) {
				continue
			}
			if base == ".argocd-source.yaml" || app == obj.GetName() {
				b.g.edge(fileID, id, EdgeSupplies, "merged over spec.source")
				matched = true
			}
		}
		if !matched {
			b.g.gapf(b.g.node(KindFile, p), "%s overrides the spec.source of an Application the tree does not hold", p)
		}
	}
}

// addRenderedDeclarations: a deployer declared in a file a build reads is applied as the build
// renders it, so the rendered object declares the deployer as well. A transformer that changes
// it, like a targetNamespace, then reaches what the deployer produces.
func (b *builder) addRenderedDeclarations() {
	edges := append([]Edge(nil), b.g.Edges...)
	transforms := map[string][]Edge{}
	for _, e := range edges {
		if (e.Kind == EdgeSupplies || e.Kind == EdgeMayInfluence) && strings.HasPrefix(e.Evidence, "spec.") {
			transforms[e.From] = append(transforms[e.From], e)
		}
	}
	for _, e := range edges {
		if e.Kind != EdgeProduces || !strings.HasPrefix(e.Evidence, "origin") {
			continue
		}
		dep := string(KindDeployer) + ":" + strings.TrimPrefix(e.From, string(KindDocument)+":")
		if _, ok := b.g.Nodes[dep]; !ok {
			continue
		}
		b.g.edge(e.To, dep, EdgeProduces, "declares (as rendered)")
		for _, t := range transforms[e.From] {
			b.g.edge(e.To, t.To, t.Kind, t.Evidence+" (as rendered)")
		}
	}
}
