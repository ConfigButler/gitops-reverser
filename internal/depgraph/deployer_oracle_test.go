// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A reference model of what deployers apply: docs/future/spike-2-0-dependency-graph.md, Next
// item 2.
//
// The graph reads Flux and Argo CD objects to draw what they consume. This model renders what they
// apply, so change coverage also checks the edges that end at a deployer: a Flux path without a
// kustomization, an Argo CD directory source, a directory generator's Applications, Flux's
// targetNamespace and inline postBuild substitution, and Argo CD's destination namespace.
//
// It is written apart from deployers.go on purpose, from the controllers' documented behavior,
// and it is small on purpose. It does not model Flux patches, images or name prefixes, Helm, or
// substitution from cluster objects: those are cluster state or expanded output, which no commit
// can change through this model, so leaving them out hides no miss in what it does model.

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
			if !ok || obj.GetAPIVersion() == "kustomize.config.k8s.io/v1beta1" ||
				obj.GetAPIVersion() == "kustomize.config.k8s.io/v1alpha1" {
				continue
			}
			out = append(out, oracleDoc{id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj})
		}
	}
	return out
}

// deployerModel is what the model needs to know about the tree.
type deployerModel struct {
	docs     []oracleDoc
	builds   map[string]string
	files    map[string][]byte
	selfURLs []string
	render   func(dir string) []renderedObject
	out      outputSet
}

// addDeployerOutputs adds what every deployer of the tree applies to out.
func addDeployerOutputs(files []manifestedit.FileContent, selfURLs []string, builds map[string]string,
	render func(string) []renderedObject, out outputSet,
) {
	m := deployerModel{
		docs: oracleDocs(files), builds: builds, files: contentByPath(files),
		selfURLs: selfURLs, render: render, out: out,
	}
	for _, d := range m.docs {
		group, _, _ := strings.Cut(d.obj.GetAPIVersion(), "/")
		dep := string(KindDeployer) + ":" + strings.TrimPrefix(d.id, string(KindDocument)+":")
		switch {
		case group == groupFluxKustomize && d.obj.GetKind() == "Kustomization":
			m.fluxKustomization(dep, d)
		case group == groupArgo && d.obj.GetKind() == "Application":
			m.argoApplication(dep, d.obj.Object)
		case group == groupArgo && d.obj.GetKind() == "ApplicationSet":
			m.argoDirectoryGenerator(dep, d.obj.Object)
		}
	}
}

func (m deployerModel) isSelf(url string) bool {
	for _, s := range m.selfURLs {
		if strings.TrimSuffix(url, ".git") == strings.TrimSuffix(s, ".git") {
			return true
		}
	}
	return false
}

// appliedObject is one object a deployer applies, before the deployer's own transforms, with the
// nodes that cover a change to it.
type appliedObject struct {
	obj    map[string]any
	covers []string
}

// fluxKustomization: kustomize-controller builds spec.path of its source, sets targetNamespace,
// and substitutes postBuild variables.
func (m deployerModel) fluxKustomization(dep string, d oracleDoc) {
	spec, _, _ := unstructured.NestedMap(d.obj.Object, "spec")
	src, _, _ := unstructured.NestedString(spec, "sourceRef", "name")
	kind, _, _ := unstructured.NestedString(spec, "sourceRef", "kind")
	if kind != "GitRepository" || !m.gitRepositoryIsSelf(src) {
		return
	}
	dir, _, _ := unstructured.NestedString(spec, "path")
	objects := m.applyPath(cleanDir(dir), true)
	targetNS, _, _ := unstructured.NestedString(spec, "targetNamespace")
	inline, _, _ := unstructured.NestedStringMap(spec, "postBuild", "substitute")
	for _, o := range objects {
		obj := &unstructured.Unstructured{Object: deepCopy(o.obj)}
		if targetNS != "" && !clusterScoped(obj.GetKind()) {
			obj.SetNamespace(targetNS)
		}
		obj = substitute(obj, inline)
		m.add(dep, obj, o.covers)
	}
}

// gitRepositoryIsSelf reports a GitRepository of that name in the tree whose URL is this tree's.
func (m deployerModel) gitRepositoryIsSelf(name string) bool {
	for _, d := range m.docs {
		if d.obj.GetKind() != "GitRepository" || d.obj.GetName() != name {
			continue
		}
		if url, _, _ := unstructured.NestedString(d.obj.Object, "spec", "url"); m.isSelf(url) {
			return true
		}
	}
	return false
}

func cleanDir(p string) string {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

// applyPath is what a deployer applies from a directory of the tree. With a kustomization there,
// its build. Without one, Flux generates a kustomization: every manifest under the directory,
// except below a subdirectory with its own kustomization, which is built instead
// (fluxcd/pkg/kustomize, generator.go). Argo CD applies the directory's manifests (argoDirectory).
func (m deployerModel) applyPath(dir string, flux bool) []appliedObject {
	if _, ok := m.builds[dir]; ok {
		return m.built(dir)
	}
	if !flux {
		return nil
	}
	var out []appliedObject
	nested := m.buildsBelow(dir)
	for _, sub := range nested {
		out = append(out, m.built(sub)...)
	}
	for _, d := range m.docs {
		if !within(d.file, dir) || isKustomizationFile(d.file) || underAny(d.file, nested) {
			continue
		}
		out = append(out, appliedObject{obj: d.obj.Object, covers: []string{d.id}})
	}
	return out
}

func (m deployerModel) built(dir string) []appliedObject {
	objs := m.render(dir)
	out := make([]appliedObject, 0, len(objs))
	for _, o := range objs {
		out = append(out, appliedObject{obj: o.value, covers: []string{o.key, string(KindBuild) + ":" + dir}})
	}
	if len(objs) == 0 {
		if failed, ok := m.out[string(KindRendered)+":"+dir+"|!error"]; ok {
			out = append(out, appliedObject{
				obj:    map[string]any{"kind": "BuildError", "metadata": map[string]any{"name": failed.value}},
				covers: failed.covers,
			})
		}
	}
	return out
}

// buildsBelow lists the kustomization directories under dir that no other one under dir holds.
func (m deployerModel) buildsBelow(dir string) []string {
	var out []string
	for _, k := range sortedKeys(m.builds) {
		if k != dir && within(k+"/x", dir) && !underAny(k+"/x", out) {
			out = append(out, k)
		}
	}
	return out
}

func within(file, dir string) bool { return dir == "." || strings.HasPrefix(file, dir+"/") }

func underAny(file string, dirs []string) bool {
	for _, d := range dirs {
		if within(file, d) {
			return true
		}
	}
	return false
}

// argoApplication: the repo server renders each source from this tree, and the controller sets
// the destination namespace on every namespaced object that has none.
func (m deployerModel) argoApplication(dep string, app map[string]any) {
	spec, _, _ := unstructured.NestedMap(app, "spec")
	sources, _, _ := unstructured.NestedSlice(spec, "sources")
	if src, ok := spec["source"]; ok {
		sources = append([]any{src}, sources...)
	}
	ns, _, _ := unstructured.NestedString(spec, "destination", "namespace")
	for _, raw := range sources {
		src, _ := raw.(map[string]any)
		repo, _, _ := unstructured.NestedString(src, "repoURL")
		p, _, _ := unstructured.NestedString(src, "path")
		chart, _, _ := unstructured.NestedString(src, "chart")
		if !m.isSelf(repo) || p == "" || chart != "" || strings.Contains(p, "{{") {
			continue
		}
		m.argoSource(dep, cleanDir(p), src, ns)
	}
}

func (m deployerModel) argoSource(dep, dir string, src map[string]any, ns string) {
	if _, chart := m.files[path.Join(dir, "Chart.yaml")]; chart {
		return // a chart render: expanded output this model does not render
	}
	objects := m.applyPath(dir, false)
	if _, ok := m.builds[dir]; !ok {
		objects = m.argoDirectory(dir, src)
	}
	for _, o := range objects {
		obj := &unstructured.Unstructured{Object: deepCopy(o.obj)}
		if ns != "" && !strings.Contains(ns, "{{") && obj.GetNamespace() == "" && !clusterScoped(obj.GetKind()) {
			obj.SetNamespace(ns)
		}
		m.add(dep, obj, o.covers)
	}
}

// argoDirectory: a plain directory source applies its YAML manifests, the top level only unless
// directory.recurse is set, filtered by directory.include and directory.exclude.
func (m deployerModel) argoDirectory(dir string, src map[string]any) []appliedObject {
	recurse, _, _ := unstructured.NestedBool(src, "directory", "recurse")
	include, _, _ := unstructured.NestedString(src, "directory", "include")
	exclude, _, _ := unstructured.NestedString(src, "directory", "exclude")
	var out []appliedObject
	for _, d := range m.docs {
		if !within(d.file, dir) {
			continue
		}
		rel := strings.TrimPrefix(d.file, dir+"/")
		if dir == "." {
			rel = d.file
		}
		if !recurse && strings.Contains(rel, "/") {
			continue
		}
		if (include != "" && !globMatch(include, rel)) || (exclude != "" && globMatch(exclude, rel)) {
			continue
		}
		out = append(out, appliedObject{obj: d.obj.Object, covers: []string{d.id}})
	}
	return out
}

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

// argoDirectoryGenerator: an ApplicationSet whose git generator lists directories of this tree
// creates one Application per matching directory, from a template whose path is the directory.
func (m deployerModel) argoDirectoryGenerator(dep string, set map[string]any) {
	template, _, _ := unstructured.NestedMap(set, "spec", "template")
	src, _, _ := unstructured.NestedMap(template, "spec", "source")
	tmplPath, _, _ := unstructured.NestedString(src, "path")
	if tmplPath != "{{.path.path}}" && tmplPath != "{{path}}" {
		return
	}
	ns, _, _ := unstructured.NestedString(template, "spec", "destination", "namespace")
	gens, _, _ := unstructured.NestedSlice(set, "spec", "generators")
	for _, dir := range m.generatedDirs(gens) {
		app := fmt.Sprintf("%s[%s]", dep, dir)
		src["path"] = dir
		m.argoSource(app, dir, src, ns)
	}
}

// generatedDirs lists the directories git directory generators of this tree yield, also nested
// in a matrix or merge generator. A matrix crosses them with another generator's parameters, such
// as clusters: the directory still names the path each Application applies.
func (m deployerModel) generatedDirs(gens []any) []string {
	set := map[string]struct{}{}
	for _, raw := range gens {
		gen, _ := raw.(map[string]any)
		for _, combine := range []string{"matrix", "merge"} {
			nestedGens, _, _ := unstructured.NestedSlice(gen, combine, "generators")
			for _, dir := range m.generatedDirs(nestedGens) {
				set[dir] = struct{}{}
			}
		}
		git, _, _ := unstructured.NestedMap(gen, "git")
		repo, _, _ := unstructured.NestedString(git, "repoURL")
		if !m.isSelf(repo) {
			continue
		}
		dirs, _, _ := unstructured.NestedSlice(git, "directories")
		for _, dir := range m.matchingDirs(dirs) {
			set[dir] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func (m deployerModel) matchingDirs(entries []any) []string {
	var out []string
	for _, dir := range m.allDirs() {
		include, exclude := false, false
		for _, raw := range entries {
			e, _ := raw.(map[string]any)
			p, _, _ := unstructured.NestedString(e, "path")
			ex, _, _ := unstructured.NestedBool(e, "exclude")
			if ok, _ := path.Match(p, dir); ok {
				if ex {
					exclude = true
				} else {
					include = true
				}
			}
		}
		if include && !exclude {
			out = append(out, dir)
		}
	}
	return out
}

func (m deployerModel) allDirs() []string {
	set := map[string]struct{}{}
	for p := range m.files {
		for dir := slashDir(p); dir != "."; dir = slashDir(dir) {
			set[dir] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// add records one applied object.
func (m deployerModel) add(dep string, obj *unstructured.Unstructured, covers []string) {
	key := fmt.Sprintf("applied:%s|%s|%s|%s", dep, qualifiedKind(obj), obj.GetNamespace(), obj.GetName())
	m.out[key] = output{value: canonical(obj.Object), covers: covers, deployer: dep}
}

// clusterScoped lists the kinds a namespace transform leaves alone, as far as the corpus needs.
func clusterScoped(kind string) bool {
	switch kind {
	case "Namespace", "CustomResourceDefinition", "ClusterRole", "ClusterRoleBinding", "PersistentVolume",
		"StorageClass", "PriorityClass", "ValidatingWebhookConfiguration", "MutatingWebhookConfiguration",
		"APIService", "IngressClass", "ClusterIssuer":
		return true
	}
	return false
}

// substitutionToken is a Flux variable: ${name}, ${name:=default} or ${name:-default}.
var substitutionToken = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::?[-=]([^}]*))?\}`)

// substitute replaces every token the inline map sets, unless the object opts out. A token the
// map does not set is left alone: its value is cluster state, the same before and after a commit.
func substitute(obj *unstructured.Unstructured, inline map[string]string) *unstructured.Unstructured {
	const optOut = "kustomize.toolkit.fluxcd.io/substitute"
	if len(inline) == 0 || obj.GetAnnotations()[optOut] == "disabled" || obj.GetLabels()[optOut] == "disabled" {
		return obj
	}
	raw, err := yaml.Marshal(obj.Object)
	if err != nil {
		return obj
	}
	replaced := substitutionToken.ReplaceAllStringFunc(string(raw), func(tok string) string {
		name := substitutionToken.FindStringSubmatch(tok)[1]
		if v, ok := inline[name]; ok {
			return v
		}
		return tok
	})
	out := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(replaced), &out.Object); err != nil {
		return obj
	}
	return out
}

// deepCopy copies an object through JSON: a rendered object can hold Go ints, which the
// unstructured deep copy refuses.
func deepCopy(obj map[string]any) map[string]any {
	raw, err := json.Marshal(obj)
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// deployerMutations change what a deployer does rather than what it reads: a Flux
// targetNamespace, every substitution variable the tree uses set inline, and an Argo CD
// destination namespace and directory recursion.
func deployerMutations(files []manifestedit.FileContent) []mutation {
	vars := map[string]struct{}{}
	for _, f := range files {
		for _, sm := range substitutionToken.FindAllStringSubmatch(string(f.Content), -1) {
			vars[sm[1]] = struct{}{}
		}
	}
	var out []mutation
	for _, f := range files {
		p := filepathToSlash(f.Path)
		if !isYAMLPath(p) {
			continue
		}
		for i, body := range splitBodies(f.Content) {
			obj, ok := parseObject(body)
			if !ok {
				continue
			}
			label := docKey(p, obj, i)
			group, _, _ := strings.Cut(obj.GetAPIVersion(), "/")
			switch {
			case group == groupFluxKustomize && obj.GetKind() == "Kustomization":
				out = append(out, fluxMutations(p, i, label, sortedKeys(vars))...)
			case group == groupArgo && (obj.GetKind() == "Application" || obj.GetKind() == "ApplicationSet"):
				out = append(out, argoMutations(p, i, label, obj.GetKind() == "ApplicationSet")...)
			}
		}
	}
	return out
}

func fluxMutations(p string, i int, label string, vars []string) []mutation {
	out := []mutation{editDocument("target namespace doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
		return unstructured.SetNestedField(obj.Object, "depgraph-"+mutationMarker, "spec", "targetNamespace") == nil
	})}
	if len(vars) > 0 {
		out = append(out, editDocument("substitute inline doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			inline, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "postBuild", "substitute")
			if inline == nil {
				inline = map[string]string{}
			}
			for _, v := range vars {
				inline[v] = "depgraph-" + mutationMarker
			}
			return unstructured.SetNestedStringMap(obj.Object, inline, "spec", "postBuild", "substitute") == nil
		}))
	}
	return out
}

func argoMutations(p string, i int, label string, set bool) []mutation {
	spec := []string{"spec"}
	if set {
		spec = []string{"spec", "template", "spec"}
	}
	field := func(f ...string) []string { return append(append([]string(nil), spec...), f...) }
	return []mutation{
		editDocument("destination namespace doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			return unstructured.SetNestedField(obj.Object, "depgraph-"+mutationMarker,
				field("destination", "namespace")...) == nil
		}),
		editDocument("directory recurse doc "+label, p, i, func(obj *unstructured.Unstructured) bool {
			if _, found, _ := unstructured.NestedMap(obj.Object, field("source")...); !found {
				return false
			}
			recurse, _, _ := unstructured.NestedBool(obj.Object, field("source", "directory", "recurse")...)
			return unstructured.SetNestedField(obj.Object, !recurse, field("source", "directory", "recurse")...) == nil
		}),
	}
}
