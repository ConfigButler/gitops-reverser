// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fluxcd/pkg/envsubst"
	fluxkustomize "github.com/fluxcd/pkg/kustomize"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/kustomize/api/provider"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/openapi"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// The output model: what a tree deploys, simulated. docs/future/spike-2-0-dependency-graph.md,
// "The output model".
//
// The coverage tests ask one question of the graph: does every output that changed lie in what
// the graph says a change reaches? That question is only as good as the outputs. This file
// computes them without the graph, and as close to the controllers as it can get:
//
//   - kustomize builds through the analyzer's renderer, as before;
//   - a Flux Kustomization is built the way kustomize-controller builds it: Flux's own generator
//     (fluxcd/pkg/kustomize) writes the kustomization it builds, with targetNamespace, patches,
//     images, name prefixes and a generated kustomization for a path without one, and Flux's own
//     SubstituteVariables runs postBuild over each object, against a client holding the
//     ConfigMaps and Secrets the tree supplies;
//   - every deployer is run in the form the cluster holds: as a render target builds it, or as
//     its parent deployer applies it. A deployer that another deployer applies is never read from
//     its source document.
//
// Its outputs are keyed:
//
//   - rendered:<dir>|<kind>|<ns>|<name>, what a render target builds, and rendered:<dir>|!error;
//   - deployed:<chain>|<kind>|<ns>|<name>, what a deployer applies, with where it lands, and
//     deployed:<chain>|!error when the deployer fails;
//   - unobserved:<chain>, a deployer whose output this model does not compute (a chart, a
//     ResourceSet, an Argo CD plugin). Its value is the deployer and every input of it the tree
//     holds: when it changes, the output may have, and only a fallback covers that.
//
// A chain names a deployer by how it runs: its entry (a render target "build:<dir>", or the
// document of a deployer no build reads), then the identity of each deployer on the way.
//
// The model shares two rules with the graph, because they define the outputs rather than
// compute them: what an entry is, and how a chain is named. Everything else (what a deployer
// builds, how it transforms, which deployers exist) it works out on its own.

// simulation is the output model of one tree.
type simulation struct {
	files  []manifestedit.FileContent
	tree   map[string][]byte
	self   []string
	r      *manifestanalyzer.TreeRenderer
	docs   []oracleDoc
	tokens []string
	// read are the files some render target's build read, as kustomize recorded.
	read map[string]struct{}
	// rendered are the objects of every build, by directory, with their origin file.
	rendered map[string][]simObject
	failed   map[string]string
	disk     string
	out      outputSet
}

type simObject struct {
	obj    *unstructured.Unstructured
	origin string
}

// simInstance is one deployer as the cluster runs it.
type simInstance struct {
	chain  string
	obj    *unstructured.Unstructured
	idents []string
	depth  int
}

// simTree is what one entry deploys.
type simTree struct {
	key          string
	builds, docs map[string]struct{}
	// charts are the in-tree charts the tree's deployers render.
	charts map[string]struct{}
	out    outputSet
	// deployed are the objects the tree applied, where a substitution source is looked up.
	deployed []*unstructured.Unstructured
	queue    []simInstance
}

// oracleDoc is one document of the tree, with the graph's ID for it.
type oracleDoc struct {
	id, file string
	obj      *unstructured.Unstructured
}

func oracleDocs(files []manifestedit.FileContent) []oracleDoc {
	var out []oracleDoc
	for _, f := range files {
		p := filepathToSlash(f.Path)
		if !isYAMLPath(p) {
			continue
		}
		for i, body := range splitBodies(f.Content) {
			obj, ok := parseObject(body)
			if !ok || strings.HasPrefix(obj.GetAPIVersion(), "kustomize.config.k8s.io/") {
				continue
			}
			out = append(out, oracleDoc{id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj})
		}
	}
	return out
}

// oracleOutputs computes what a tree deploys.
func oracleOutputs(files []manifestedit.FileContent, selfURLs []string) outputSet {
	s := &simulation{
		files: files, tree: contentByPath(files), self: selfURLs,
		r:    manifestanalyzer.NewTreeRenderer(files, oracleRenderOptions()),
		docs: oracleDocs(files), read: map[string]struct{}{},
		rendered: map[string][]simObject{}, failed: map[string]string{}, out: outputSet{},
	}
	defer s.cleanup()
	s.tokens = envsubstNames(files)
	targets := s.r.RenderTargets()
	for _, dir := range targets {
		s.renderTarget(dir)
	}
	trees := append(s.documentEntries(), s.buildEntries(targets)...)
	kept := simKept(trees)
	for _, t := range trees {
		if kept[t.key] {
			for k, v := range t.out {
				s.out[k] = v
			}
		}
	}
	s.unrenderedCharts(trees, kept)
	return s.out
}

// renderTarget records what a render target builds, and what its build read.
func (s *simulation) renderTarget(dir string) {
	reads, err := s.r.Reads(dir)
	for _, f := range reads.Files {
		s.read[f] = struct{}{}
	}
	if err != nil {
		// kustomize stops reading at the first error, but a build that fails still claims what
		// it lists: nobody applies its members by hand one by one.
		for _, f := range s.listedResources(dir) {
			s.read[f] = struct{}{}
		}
	}
	objs := s.build(dir)
	if err, failed := s.failed[dir]; failed {
		s.out[string(KindRendered)+":"+dir+"|!error"] = output{value: err}
	}
	for _, o := range objs {
		s.out[string(KindRendered)+":"+renderedKey(dir, o.obj)] = output{value: canonical(o.obj.Object)}
	}
}

// documentEntries runs every deployer document no build reads: applied by hand.
func (s *simulation) documentEntries() []*simTree {
	var trees []*simTree
	for _, d := range s.docs {
		if _, read := s.read[d.file]; read || simDeployer(d.obj) == "" {
			continue
		}
		key := strings.TrimPrefix(d.id, string(KindDocument)+":")
		trees = append(
			trees,
			s.runTree(key, []simInstance{{chain: key, obj: d.obj, idents: []string{simIdent(d.obj)}}}),
		)
	}
	return trees
}

// buildEntries runs every render target applied by hand: the deployers it renders, or only the
// ones that apply the target itself when there are any, its bootstrap.
func (s *simulation) buildEntries(targets []string) []*simTree {
	var trees []*simTree
	for _, dir := range targets {
		key := string(KindBuild) + ":" + dir
		var roots, bootstrap []simInstance
		for _, o := range s.rendered[dir] {
			if simDeployer(o.obj) == "" {
				continue
			}
			in := simInstance{chain: key + " > " + simIdent(o.obj), obj: o.obj, idents: []string{simIdent(o.obj)}}
			roots = append(roots, in)
			if simAppliesDir(o.obj) == dir {
				bootstrap = append(bootstrap, in)
			}
		}
		if len(bootstrap) > 0 {
			roots = bootstrap
		}
		if len(roots) > 0 {
			trees = append(trees, s.runTree(key, roots))
		}
	}
	return trees
}

// simAppliesDir is the path a Flux Kustomization or an Argo CD Application applies.
func simAppliesDir(obj *unstructured.Unstructured) string {
	var p string
	switch simDeployer(obj) {
	case "flux":
		p, _, _ = unstructured.NestedString(obj.Object, "spec", "path")
	case "argo":
		p, _, _ = unstructured.NestedString(obj.Object, "spec", "source", "path")
	default:
		return ""
	}
	return cleanDir(p)
}

// unrenderedCharts adds a chart no kept deployer renders as an entry of its own: installed from
// outside the tree, so unobserved, with every file of it as its input.
func (s *simulation) unrenderedCharts(trees []*simTree, kept map[string]bool) {
	for _, p := range sortedKeys(s.tree) {
		if path.Base(p) != "Chart.yaml" {
			continue
		}
		dir := slashDir(p)
		used := false
		for _, t := range trees {
			_, used2 := t.charts[dir]
			used = used || (kept[t.key] && used2)
		}
		if !used {
			s.out["unobserved:chart:"+dir] = output{value: s.dirInputs(dir)}
		}
	}
}

// dirInputs is every file under a directory, with its content.
func (s *simulation) dirInputs(dir string) string {
	var b strings.Builder
	for _, p := range sortedKeys(s.tree) {
		if within(p, dir) {
			b.WriteString(p + "\n" + string(s.tree[p]) + "\n")
		}
	}
	return b.String()
}

// simDeployer names the deployers the model runs. It is written apart from the graph's own list.
func simDeployer(obj *unstructured.Unstructured) string {
	group, _, _ := strings.Cut(obj.GetAPIVersion(), "/")
	switch {
	case group == "kustomize.toolkit.fluxcd.io" && obj.GetKind() == "Kustomization":
		return "flux"
	case group == "helm.toolkit.fluxcd.io" && obj.GetKind() == "HelmRelease",
		group == "fluxcd.controlplane.io" && obj.GetKind() == "ResourceSet":
		return "opaque"
	case group == "argoproj.io" && obj.GetKind() == "Application":
		return "argo"
	case group == "argoproj.io" && obj.GetKind() == "ApplicationSet":
		return "argo-set"
	}
	return ""
}

func simIdent(obj *unstructured.Unstructured) string {
	return qualifiedKind(obj) + "/" + obj.GetNamespace() + "/" + obj.GetName()
}

// simKept keeps every entry except one another kept entry applies; two that apply each other stay.
func simKept(trees []*simTree) map[string]bool {
	applies := func(t *simTree, key string) bool {
		if dir, ok := strings.CutPrefix(key, "build:"); ok {
			_, yes := t.builds[dir]
			return yes
		}
		_, yes := t.docs["doc:"+key]
		return yes
	}
	kept := map[string]bool{}
	for _, t := range trees {
		kept[t.key] = true
	}
	for changed := true; changed; {
		changed = false
		for _, t := range trees {
			for _, o := range trees {
				if kept[t.key] && o.key != t.key && kept[o.key] && applies(o, t.key) && !applies(t, o.key) {
					kept[t.key], changed = false, true
				}
			}
		}
	}
	return kept
}

func (s *simulation) runTree(key string, roots []simInstance) *simTree {
	t := &simTree{key: key, builds: map[string]struct{}{}, docs: map[string]struct{}{}, charts: map[string]struct{}{},
		out: outputSet{}, queue: roots}
	for len(t.queue) > 0 {
		in := t.queue[0]
		t.queue = t.queue[1:]
		switch simDeployer(in.obj) {
		case "flux":
			s.flux(t, in)
		case "opaque":
			s.unobserved(t, in, s.chartInputs(t, in.obj))
		case "argo":
			s.argo(t, in, in.obj.Object)
		case "argo-set":
			s.argoSet(t, in)
		}
	}
	return t
}

// listedResources are the files a kustomization lists as resources.
func (s *simulation) listedResources(dir string) []string {
	var k kustypes.Kustomization
	if err := k.Unmarshal(s.tree[s.r.Builds()[dir]]); err != nil {
		return nil
	}
	k.FixKustomization()
	var out []string
	for _, r := range k.Resources {
		out = append(out, cleanDir(path.Join(dir, r)))
	}
	return out
}

// build renders a directory once, plainly.
func (s *simulation) build(dir string) []simObject {
	if objs, ok := s.rendered[dir]; ok {
		return objs
	}
	evidence, err := s.r.RenderWith(dir, nil)
	if err != nil {
		s.failed[dir] = err.Error()
	}
	objs := make([]simObject, 0, len(evidence))
	for _, e := range evidence {
		objs = append(objs, simObject{obj: e.Object, origin: e.OriginPath})
	}
	s.rendered[dir] = objs
	return objs
}

// deploy records what a deployer applies, and starts the deployers among it.
func (s *simulation) deploy(t *simTree, in simInstance, objs []*unstructured.Unstructured, context map[string]any) {
	for _, obj := range objs {
		key := "deployed:" + in.chain + "|" + qualifiedKind(obj) + "|" + obj.GetNamespace() + "|" + obj.GetName()
		t.out[key] = output{value: canonical(map[string]any{"object": obj.Object, "context": context})}
		t.deployed = append(t.deployed, obj)
		if simDeployer(obj) == "" {
			continue
		}
		id := simIdent(obj)
		self := false
		for _, seen := range in.idents {
			self = self || seen == id
		}
		if self || in.depth >= maxChainDepth {
			continue
		}
		t.queue = append(t.queue, simInstance{chain: in.chain + " > " + id, obj: obj,
			idents: append(append([]string(nil), in.idents...), id), depth: in.depth + 1})
	}
}

func (s *simulation) failure(t *simTree, in simInstance, err string) {
	if s.disk != "" {
		err = strings.ReplaceAll(err, s.disk, "<tree>") // the temporary directory differs per run
	}
	t.out["deployed:"+in.chain+"|!error"] = output{value: err}
}

// unobserved records a deployer whose output the model does not compute, with its inputs.
func (s *simulation) unobserved(t *simTree, in simInstance, inputs string) {
	t.out["unobserved:"+in.chain] = output{value: canonical(in.obj.Object) + "\n" + inputs}
}

// chartInputs are the files of the in-tree chart a HelmRelease renders, if it renders one.
func (s *simulation) chartInputs(t *simTree, obj *unstructured.Unstructured) string {
	chart, _, _ := unstructured.NestedString(obj.Object, "spec", "chart", "spec", "chart")
	if chart == "" {
		return ""
	}
	dir := cleanDir(chart)
	t.charts[dir] = struct{}{}
	return s.dirInputs(dir)
}

// flux runs a Flux Kustomization as kustomize-controller does: generate, build, substitute.
func (s *simulation) flux(t *simTree, in simInstance) {
	spec, _, _ := unstructured.NestedMap(in.obj.Object, "spec")
	if !s.boundToTree(t, in, spec) {
		return
	}
	dirPath, _, _ := unstructured.NestedString(spec, "path")
	dir := cleanDir(dirPath)
	if !s.dirExists(dir) {
		s.failure(t, in, "spec.path "+dir+" not found")
		return
	}
	disk, err := s.onDisk()
	if err != nil {
		s.failure(t, in, err.Error())
		return
	}
	// What the path holds is applied by this deployer whether or not it builds: a failing
	// deployer leaves what it applied before, and nobody applies the path by hand.
	s.markIntended(t, dir)
	manifest, kfile, _, err := fluxkustomize.NewGenerator(disk, *in.obj).GenerateManifest(filepath.Join(disk, dir))
	if err != nil {
		s.failure(t, in, "generate: "+err.Error())
		return
	}
	rel, _ := filepath.Rel(disk, kfile)
	files := withFile(s.files, filepath.ToSlash(rel), manifest)
	evidence, err := manifestanalyzer.NewTreeRenderer(files, oracleRenderOptions()).RenderWith(dir, nil)
	if err != nil {
		s.failure(t, in, "build: "+err.Error())
		return
	}
	objs := make([]*unstructured.Unstructured, 0, len(evidence))
	postBuild := spec["postBuild"] != nil
	kubeClient := s.substitutionClient(t, in.obj)
	for _, e := range evidence {
		obj := e.Object
		if postBuild {
			if obj, err = fluxSubstitute(kubeClient, in.obj, obj); err != nil {
				s.failure(t, in, "post build: "+err.Error())
				return
			}
		}
		objs = append(objs, obj)
	}
	s.deploy(
		t,
		in,
		objs,
		map[string]any{"kubeConfig": spec["kubeConfig"], "serviceAccountName": spec["serviceAccountName"]},
	)
}

// boundToTree reports whether a Kustomization's source is this tree, served whole; when it is
// not, the deployer is unobserved.
func (s *simulation) boundToTree(t *simTree, in simInstance, spec map[string]any) bool {
	srcKind, _, _ := unstructured.NestedString(spec, "sourceRef", "kind")
	srcName, _, _ := unstructured.NestedString(spec, "sourceRef", "name")
	srcNS, _, _ := unstructured.NestedString(spec, "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = in.obj.GetNamespace()
	}
	src := s.lookup(t, srcKind, srcNS, srcName)
	url, _, _ := unstructured.NestedString(srcObject(src), "spec", "url")
	_, ignore, _ := unstructured.NestedFieldNoCopy(srcObject(src), "spec", "ignore")
	_, include, _ := unstructured.NestedFieldNoCopy(srcObject(src), "spec", "include")
	if srcKind != "GitRepository" || src == nil || !s.isSelf(url) || ignore || include {
		s.unobserved(t, in, canonical(srcObject(src)))
		return false
	}
	return true
}

func srcObject(o *unstructured.Unstructured) map[string]any {
	if o == nil {
		return nil
	}
	return o.Object
}

// markIntended records what a Flux Kustomization's path holds: the build there, or for a path
// without one, every build and document under it that kustomize-controller's generated
// kustomization lists.
func (s *simulation) markIntended(t *simTree, dir string) {
	if s.isBuild(dir) {
		t.builds[dir] = struct{}{}
		return
	}
	var nested []string
	for _, b := range sortedKeys(s.r.Builds()) {
		if b != dir && within(b+"/x", dir) && !underAny(b+"/x", nested) {
			nested = append(nested, b)
			t.builds[b] = struct{}{}
		}
	}
	for _, d := range s.docs {
		if within(d.file, dir) && !underAny(d.file, nested) {
			t.docs[d.id] = struct{}{}
		}
	}
}

func underAny(file string, dirs []string) bool {
	for _, d := range dirs {
		if within(file, d) {
			return true
		}
	}
	return false
}

func (s *simulation) isBuild(dir string) bool {
	_, ok := s.r.Builds()[dir]
	return ok
}

// substitutionClient is a cluster holding the ConfigMaps and Secrets a Kustomization substitutes
// from: the ones the tree supplies, and for every other one, a stand-in whose values name it.
// The stand-in is the same before and after a commit, as cluster state is.
func (s *simulation) substitutionClient(t *simTree, ks *unstructured.Unstructured) client.Client {
	refs, _, _ := unstructured.NestedSlice(ks.Object, "spec", "postBuild", "substituteFrom")
	var objects []client.Object
	for _, raw := range refs {
		ref, _ := raw.(map[string]any)
		kind, _ := ref["kind"].(string)
		name, _ := ref["name"].(string)
		data := map[string]string{}
		if found := s.lookup(t, kind, ks.GetNamespace(), name); found != nil {
			data = objectData(found)
		} else {
			for _, v := range s.tokens {
				data[v] = "cluster:" + kind + "/" + name + ":" + v
			}
		}
		meta := corev1.ConfigMap{}.ObjectMeta
		meta.Name, meta.Namespace = name, ks.GetNamespace()
		if kind == "Secret" {
			secret := &corev1.Secret{ObjectMeta: meta, Data: map[string][]byte{}}
			for k, v := range data {
				secret.Data[k] = []byte(v)
			}
			objects = append(objects, secret)
			continue
		}
		objects = append(objects, &corev1.ConfigMap{ObjectMeta: meta, Data: data})
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// fluxSubstitute is Flux's own post-build substitution of one object.
func fluxSubstitute(kubeClient client.Client, ks, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	res, err := provider.NewDefaultDepProvider().GetResourceFactory().FromMap(copyObject(obj.Object))
	if err != nil {
		return nil, err
	}
	always, _, _ := unstructured.NestedString(ks.Object, "spec", "postBuild", "substituteStrategy")
	out, err := fluxkustomize.SubstituteVariables(context.Background(), kubeClient, *ks, res,
		fluxkustomize.SubstituteWithStrict(fluxStrictSubstitution),
		fluxkustomize.SubstituteWithAlways(always == "Always"))
	if err != nil || out == nil {
		return obj, err
	}
	m, err := out.Map()
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// lookup finds an object the cluster of this tree holds: one the tree already applied, then any
// object a build renders or a document holds.
func (s *simulation) lookup(t *simTree, kind, namespace, name string) *unstructured.Unstructured {
	match := func(o *unstructured.Unstructured) bool {
		return o.GetKind() == kind && o.GetName() == name &&
			(namespace == "" || o.GetNamespace() == "" || o.GetNamespace() == namespace)
	}
	for _, o := range t.deployed {
		if match(o) {
			return o
		}
	}
	for _, dir := range sortedKeys(s.rendered) {
		for _, o := range s.rendered[dir] {
			if match(o.obj) {
				return o.obj
			}
		}
	}
	for _, d := range s.docs {
		if match(d.obj) {
			return d.obj
		}
	}
	return nil
}

// argo runs an Application: the repo server renders each source, the controller fills the
// destination namespace. A source the model does not render makes the Application unobserved.
func (s *simulation) argo(t *simTree, in simInstance, app map[string]any) {
	spec, _, _ := unstructured.NestedMap(app, "spec")
	sources, _, _ := unstructured.NestedSlice(spec, "sources")
	if src, ok := spec["source"]; ok {
		sources = append([]any{src}, sources...)
	}
	dest, _, _ := unstructured.NestedMap(spec, "destination")
	ns, _, _ := unstructured.NestedString(dest, "namespace")
	var objs []*unstructured.Unstructured
	for _, raw := range sources {
		src, _ := raw.(map[string]any)
		got, failed, ok := s.argoSource(t, src, in.obj.GetName())
		if failed != "" {
			s.failure(t, in, failed)
			return
		}
		if !ok {
			s.unobserved(t, in, canonical(app)+"\n"+s.argoInputs(src, in.obj.GetName()))
			return
		}
		objs = append(objs, got...)
	}
	for i, obj := range objs {
		obj = &unstructured.Unstructured{Object: copyObject(obj.Object)}
		if ns != "" && !strings.Contains(ns, "{{") && obj.GetNamespace() == "" &&
			!openapi.IsCertainlyClusterScoped(kyaml.TypeMeta{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind()}) {
			obj.SetNamespace(ns)
		}
		objs[i] = obj
	}
	s.deploy(t, in, objs, map[string]any{"server": dest["server"], "name": dest["name"]})
}

// argoSource renders one source of this tree: a kustomization, or a plain directory. It returns
// the objects, why rendering failed, and whether the model renders the source at all.
func (s *simulation) argoSource(
	t *simTree, src map[string]any, app string,
) ([]*unstructured.Unstructured, string, bool) {
	p, _, _ := unstructured.NestedString(src, "path")
	if _, chart := src["chart"]; chart {
		return nil, "", false
	}
	if p == "" {
		_, ref := src["ref"]
		return nil, "", ref // a values-only source
	}
	dir := cleanDir(p)
	if !s.argoRenders(t, src, dir, app) {
		return nil, "", false
	}
	if s.isBuild(dir) {
		t.builds[dir] = struct{}{}
		var out []*unstructured.Unstructured
		for _, o := range s.build(dir) {
			out = append(out, o.obj)
		}
		if err, failed := s.failed[dir]; failed {
			return nil, "build: " + err, true
		}
		return out, "", true
	}
	if !s.dirExists(dir) {
		return nil, "path " + dir + " not found", true
	}
	objs, failed, rendered := s.argoDirectory(t, src, dir)
	return objs, failed, rendered
}

// argoRenders reports a source of this tree the model renders: no options, overrides, plugin or
// chart it does not compute.
func (s *simulation) argoRenders(t *simTree, src map[string]any, dir, app string) bool {
	repo, _, _ := unstructured.NestedString(src, "repoURL")
	p, _, _ := unstructured.NestedString(src, "path")
	_, kustomize := src["kustomize"]
	_, helm := src["helm"]
	_, plugin := src["plugin"]
	_, jsonnet, _ := unstructured.NestedFieldNoCopy(src, "directory", "jsonnet")
	_, override := s.tree[path.Join(dir, ".argocd-source.yaml")]
	_, appOverride := s.tree[path.Join(dir, ".argocd-source-"+app+".yaml")]
	_, chartDir := s.tree[path.Join(dir, "Chart.yaml")]
	if chartDir {
		t.charts[dir] = struct{}{}
	}
	return s.isSelf(repo) && !kustomize && !helm && !plugin && !jsonnet && !override && !appOverride && !chartDir &&
		!strings.Contains(p, "{{")
}

// argoManifestFile is the files a directory source reads, as the repo server matches them.
var argoManifestFile = regexp.MustCompile(`^.*\.(yaml|yml|json|jsonnet)$`)

// argoDirectory is what a plain directory source applies: its manifests, the top level only
// unless directory.recurse is set, filtered by directory.include and directory.exclude. YAML files
// hold any number of objects, a JSON file one; a .jsonnet file is evaluated, which the model does
// not do, so a directory holding one is not rendered.
func (s *simulation) argoDirectory(
	t *simTree, src map[string]any, dir string,
) ([]*unstructured.Unstructured, string, bool) {
	recurse, _, _ := unstructured.NestedBool(src, "directory", "recurse")
	include, _, _ := unstructured.NestedString(src, "directory", "include")
	exclude, _, _ := unstructured.NestedString(src, "directory", "exclude")
	var out []*unstructured.Unstructured
	for _, p := range sortedKeys(s.tree) {
		if !within(p, dir) || !argoManifestFile.MatchString(path.Base(p)) {
			continue
		}
		rel := strings.TrimPrefix(p, dir+"/")
		if dir == "." {
			rel = p
		}
		if (!recurse && strings.Contains(rel, "/")) || (include != "" && !globMatch(include, rel)) ||
			(exclude != "" && globMatch(exclude, rel)) {
			continue
		}
		if path.Ext(p) == ".jsonnet" {
			return nil, "", false
		}
		objs, failed := s.argoFile(t, p)
		if failed != "" {
			return nil, failed, true
		}
		out = append(out, objs...)
	}
	return out, "", true
}

// argoFile is what a directory source reads from one manifest file: every document of a YAML file,
// or the one object of a JSON file.
func (s *simulation) argoFile(t *simTree, p string) ([]*unstructured.Unstructured, string) {
	if path.Ext(p) == ".json" {
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(s.tree[p], &obj.Object); err != nil {
			return nil, "unmarshal " + p + ": " + err.Error()
		}
		t.docs[string(KindDocument)+":"+docKey(p, obj, 0)] = struct{}{}
		return []*unstructured.Unstructured{obj}, ""
	}
	var out []*unstructured.Unstructured
	for _, d := range s.docs {
		if d.file == p {
			t.docs[d.id] = struct{}{}
			out = append(out, d.obj)
		}
	}
	return out, ""
}

// argoInputs is everything the renderer of a source the model does not compute could read, with
// its content: when it changes, the output may have. A plugin runs over a copy of the whole
// repository, and so may Jsonnet; a chart reads its directory, the charts it depends on by
// file://, and its value files; a kustomize build with options reads what kustomize records,
// with the components the options add. The .argocd-source files merged over the source count
// for all of them.
func (s *simulation) argoInputs(src map[string]any, app string) string {
	repo, _, _ := unstructured.NestedString(src, "repoURL")
	p, _, _ := unstructured.NestedString(src, "path")
	if !s.isSelf(repo) || p == "" || strings.Contains(p, "{{") {
		return ""
	}
	dir := cleanDir(p)
	overrides := s.overrideInputs(src, app)
	_, plugin := src["plugin"]
	_, jsonnet, _ := unstructured.NestedFieldNoCopy(src, "directory", "jsonnet")
	_, chart := s.tree[path.Join(dir, "Chart.yaml")]
	switch {
	case plugin || jsonnet || s.holdsJsonnet(dir):
		return s.dirInputs(".")
	case chart:
		return overrides + s.chartDirInputs(dir) + s.valueFileInputs(src, dir)
	case s.isBuild(dir):
		components, _, _ := unstructured.NestedStringSlice(src, "kustomize", "components")
		return overrides + s.buildInputs(dir, components)
	}
	return overrides + s.dirInputs(dir)
}

func (s *simulation) holdsJsonnet(dir string) bool {
	for p := range s.tree {
		if within(p, dir) && path.Ext(p) == ".jsonnet" {
			return true
		}
	}
	return false
}

// chartDirInputs is a chart's directory and those of the charts it depends on by file://.
func (s *simulation) chartDirInputs(dir string) string {
	var chart struct {
		Dependencies []struct{ Repository string } `json:"dependencies"`
	}
	_ = yaml.Unmarshal(s.tree[path.Join(dir, "Chart.yaml")], &chart)
	var b strings.Builder
	b.WriteString(s.dirInputs(dir))
	for _, d := range chart.Dependencies {
		if rel, ok := strings.CutPrefix(d.Repository, "file://"); ok {
			b.WriteString(s.dirInputs(cleanDir(path.Join(dir, rel))))
		}
	}
	return b.String()
}

// valueFileInputs is the content of the value files of this tree a Helm source names, relative to
// its path or through a $ref to this repository.
func (s *simulation) valueFileInputs(src map[string]any, dir string) string {
	files, _, _ := unstructured.NestedStringSlice(src, "helm", "valueFiles")
	var b strings.Builder
	for _, f := range files {
		p := path.Join(dir, f)
		if strings.HasPrefix(f, "$") {
			_, rest, _ := strings.Cut(f, "/")
			p = rest
		}
		p = cleanDir(p)
		b.WriteString(p + "\n" + string(s.tree[p]) + "\n")
	}
	return b.String()
}

// buildInputs is what kustomize records reading while it builds dir with components appended to
// its kustomization, with the content.
func (s *simulation) buildInputs(dir string, components []string) string {
	kfile := s.r.Builds()[dir]
	var replace map[string][]byte
	if len(components) > 0 {
		var k map[string]any
		_ = yaml.Unmarshal(s.tree[kfile], &k)
		if k == nil {
			k = map[string]any{}
		}
		list, _ := k["components"].([]any)
		for _, c := range components {
			list = append(list, c)
		}
		k["components"] = list
		raw, _ := yaml.Marshal(k)
		replace = map[string][]byte{kfile: raw}
	}
	reads, _ := s.r.ReadsWith(dir, replace)
	var b strings.Builder
	for _, p := range reads.Files {
		b.WriteString(p + "\n" + string(s.tree[p]) + "\n")
	}
	for _, d := range reads.Dirs {
		b.WriteString(d + "/: " + strings.Join(s.listDir(d), ",") + "\n")
	}
	return b.String()
}

// listDir names the entries directly in a directory.
func (s *simulation) listDir(dir string) []string {
	set := map[string]struct{}{}
	for p := range s.tree {
		if within(p, dir) {
			rel := strings.TrimPrefix(p, dir+"/")
			if dir == "." {
				rel = p
			}
			first, _, _ := strings.Cut(rel, "/")
			set[first] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// overrideInputs is the content of the .argocd-source files Argo CD merges over a source.
func (s *simulation) overrideInputs(src map[string]any, app string) string {
	p, _, _ := unstructured.NestedString(src, "path")
	dir := cleanDir(p)
	return string(
		s.tree[path.Join(dir, ".argocd-source.yaml")],
	) + string(
		s.tree[path.Join(dir, ".argocd-source-"+app+".yaml")],
	)
}

// argoSet runs an ApplicationSet. Git directory generators of this tree stamp one Application
// per directory; any other generator is unobserved, with the input set it reads from the tree.
func (s *simulation) argoSet(t *simTree, in simInstance) {
	template, _, _ := unstructured.NestedMap(in.obj.Object, "spec", "template")
	gens, _, _ := unstructured.NestedSlice(in.obj.Object, "spec", "generators")
	tmplPath, _, _ := unstructured.NestedString(template, "spec", "source", "path")
	dirs, pure := s.generatorDirs(gens)
	if !pure || (tmplPath != "{{.path.path}}" && tmplPath != "{{path}}") {
		s.unobserved(t, in, s.generatorInputs(gens))
		return
	}
	for _, dir := range dirs {
		stamped := copyObject(template)
		_ = unstructured.SetNestedField(stamped, dir, "spec", "source", "path")
		s.argo(
			t,
			simInstance{chain: in.chain + "[" + dir + "]", obj: in.obj, idents: in.idents, depth: in.depth},
			stamped,
		)
	}
}

// generatorDirs lists the directories git directory generators of this tree yield, and whether
// every generator is one.
func (s *simulation) generatorDirs(gens []any) ([]string, bool) {
	set := map[string]struct{}{}
	pure := len(gens) > 0
	for _, raw := range gens {
		gen, _ := raw.(map[string]any)
		git, _, _ := unstructured.NestedMap(gen, "git")
		repo, _, _ := unstructured.NestedString(git, "repoURL")
		entries, _, _ := unstructured.NestedSlice(git, "directories")
		if len(gen) != 1 || git == nil || !s.isSelf(repo) || len(entries) == 0 {
			pure = false
			continue
		}
		for _, dir := range s.matchingDirs(entries) {
			set[dir] = struct{}{}
		}
	}
	return sortedKeys(set), pure
}

// generatorInputs is what generators read from this tree, nested ones included: the directories
// they match and the files they read.
func (s *simulation) generatorInputs(gens []any) string {
	var b strings.Builder
	for _, raw := range gens {
		gen, _ := raw.(map[string]any)
		for _, combine := range []string{"matrix", "merge"} {
			nestedGens, _, _ := unstructured.NestedSlice(gen, combine, "generators")
			b.WriteString(s.generatorInputs(nestedGens))
		}
		entries, _, _ := unstructured.NestedSlice(gen, "git", "directories")
		b.WriteString(strings.Join(s.matchingDirs(entries), ",") + "\n")
		files, _, _ := unstructured.NestedSlice(gen, "git", "files")
		for _, f := range files {
			pattern, _, _ := unstructured.NestedString(f.(map[string]any), "path")
			for _, p := range sortedKeys(s.tree) {
				if ok, _ := path.Match(pattern, p); ok {
					b.WriteString(p + "\n" + string(s.tree[p]) + "\n")
				}
			}
		}
	}
	return b.String()
}

func (s *simulation) matchingDirs(entries []any) []string {
	var out []string
	for _, dir := range s.allDirs() {
		include, exclude := false, false
		for _, raw := range entries {
			e, _ := raw.(map[string]any)
			p, _, _ := unstructured.NestedString(e, "path")
			ex, _, _ := unstructured.NestedBool(e, "exclude")
			if ok, _ := path.Match(p, dir); ok {
				include, exclude = include || !ex, exclude || ex
			}
		}
		if include && !exclude {
			out = append(out, dir)
		}
	}
	return out
}

func (s *simulation) allDirs() []string {
	set := map[string]struct{}{}
	for p := range s.tree {
		for dir := slashDir(p); dir != "."; dir = slashDir(dir) {
			set[dir] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func (s *simulation) dirExists(dir string) bool {
	for p := range s.tree {
		if within(p, dir) {
			return true
		}
	}
	return false
}

func (s *simulation) isSelf(url string) bool {
	for _, self := range s.self {
		if strings.TrimSuffix(url, ".git") == strings.TrimSuffix(self, ".git") {
			return true
		}
	}
	return false
}

// onDisk writes the tree to a directory once: Flux's generator reads the filesystem.
func (s *simulation) onDisk() (string, error) {
	if s.disk != "" {
		return s.disk, nil
	}
	dir, err := os.MkdirTemp("", "depgraph-sim-*")
	if err != nil {
		return "", err
	}
	for _, f := range s.files {
		p := filepath.Join(dir, filepath.FromSlash(filepathToSlash(f.Path)))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, f.Content, 0o600); err != nil {
			return "", err
		}
	}
	s.disk = dir
	return dir, nil
}

func (s *simulation) cleanup() {
	if s.disk != "" {
		_ = os.RemoveAll(s.disk)
	}
}

// withFile is files with one file set, added when the tree does not hold it.
func withFile(files []manifestedit.FileContent, p string, content []byte) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, 0, len(files)+1)
	found := false
	for _, f := range files {
		if filepathToSlash(f.Path) == p {
			f = manifestedit.FileContent{Path: f.Path, Content: content}
			found = true
		}
		out = append(out, f)
	}
	if !found {
		out = append(out, manifestedit.FileContent{Path: p, Content: content})
	}
	return out
}

func cleanDir(p string) string {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

func within(file, dir string) bool { return dir == "." || strings.HasPrefix(file, dir+"/") }

// globMatch is Argo CD's include and exclude: a glob, or {a,b} alternatives, matched against the
// file name when the pattern holds no slash.
func globMatch(pattern, rel string) bool {
	alts := []string{pattern}
	if strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}") {
		alts = strings.Split(pattern[1:len(pattern)-1], ",")
	}
	for _, alt := range alts {
		subject := rel
		if !strings.Contains(alt, "/") {
			subject = path.Base(rel)
		}
		if ok, _ := path.Match(alt, subject); ok {
			return true
		}
	}
	return false
}

// envsubstNames is every variable Flux's envsubst looks up anywhere in the tree, whole files
// evaluated: the names a stand-in for a source the tree does not hold sets. A file that does not
// parse as a whole is evaluated line by line.
func envsubstNames(files []manifestedit.FileContent) []string {
	set := map[string]struct{}{}
	record := func(name string) (string, bool) {
		set[name] = struct{}{}
		return "", true
	}
	for _, f := range files {
		if _, err := envsubst.Eval(string(f.Content), record); err != nil {
			for _, line := range strings.Split(string(f.Content), "\n") {
				_, _ = envsubst.Eval(line, record)
			}
		}
	}
	return sortedKeys(set)
}
