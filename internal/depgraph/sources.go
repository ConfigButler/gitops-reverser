// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// ---------------------------------------------------------------------------------------------
// Files, documents and kustomize builds.

func docKey(file string, obj *unstructured.Unstructured, index int) string {
	ns := obj.GetNamespace()
	name := obj.GetName()
	if name == "" {
		name = fmt.Sprintf("#%d", index)
	}
	if ns != "" {
		return fmt.Sprintf("%s#%s/%s/%s", file, obj.GetKind(), ns, name)
	}
	return fmt.Sprintf("%s#%s/%s", file, obj.GetKind(), name)
}

// addDocuments adds a file node for every YAML file and a document node for every document
// that carries a kind. A kustomization file is a build directive, not a document: addBuilds
// gives it its own edge.
func (b *builder) addDocuments() {
	for _, f := range b.files {
		p := filepathToSlash(f.Path)
		if !holdsDocuments(p, f.Content) {
			continue
		}
		fileID := b.g.node(KindFile, p)
		for _, d := range parseDocuments(p, f.Content) {
			b.g.node(KindDocument, strings.TrimPrefix(d.id, string(KindDocument)+":"))
			b.g.edge(fileID, d.id, EdgeContains, "")
			b.docs = append(b.docs, d)
			b.objects[d.id] = d.obj
		}
	}
}

// holdsDocuments reports whether a file is read as documents: YAML that is not a build file.
func holdsDocuments(p string, content []byte) bool {
	return isYAMLPath(p) && (!isKustomizationFile(p) || isFluxKustomizationCR(content))
}

// parseDocuments reads every document of a file that carries a kind, with its node ID.
func parseDocuments(p string, content []byte) []sourceDoc {
	var out []sourceDoc
	for i := range manifestedit.DocumentCount(content) {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		out = append(out, sourceDoc{id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj})
	}
	return out
}

// ChangedNodes names what changed between two revisions of a tree, as precisely as the graph can
// address it: the documents whose content changed, appeared or went away, or the whole file when
// the file holds no documents (a build file, a generator input) or its documents did not change
// although its bytes did (a comment, an unparsed part). A new file is named by its path, which no
// graph of the old revision holds; its build file changing too is what reaches the build.
func ChangedNodes(before, after []manifestedit.FileContent) []string {
	old, cur := contentByPath(before), contentByPath(after)
	paths := map[string]struct{}{}
	for p := range old {
		paths[p] = struct{}{}
	}
	for p := range cur {
		paths[p] = struct{}{}
	}
	set := map[string]struct{}{}
	for p := range paths {
		a, inOld := old[p]
		c, inCur := cur[p]
		if inOld && inCur && bytes.Equal(a, c) {
			continue
		}
		docs := changedDocuments(p, a, c)
		if len(docs) == 0 {
			set[string(KindFile)+":"+p] = struct{}{}
		}
		for _, d := range docs {
			set[d] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// changedDocuments compares the documents of two versions of one file, by identity.
func changedDocuments(p string, before, after []byte) []string {
	if !holdsDocuments(p, before) && !holdsDocuments(p, after) {
		return nil
	}
	canonical := func(content []byte) map[string]string {
		out := map[string]string{}
		for _, d := range parseDocuments(p, content) {
			raw, err := json.Marshal(d.obj.Object)
			if err != nil {
				raw = nil
			}
			out[d.id] = string(raw)
		}
		return out
	}
	a, c := canonical(before), canonical(after)
	var out []string
	for id, v := range c {
		if a[id] != v {
			out = append(out, id)
		}
	}
	for id := range a {
		if _, ok := c[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// addBuilds adds every kustomization directory and what it reads. It reads the kustomization
// again with the kustomize types, because the analyzer's own parse keeps only what the writer
// models, and a dependency graph must name every input, modelled or not.
func (b *builder) addBuilds() {
	for _, dir := range sortedKeys(b.builds) {
		file := b.builds[dir]
		buildID := b.g.node(KindBuild, dir)
		b.g.edge(b.g.node(KindFile, file), buildID, EdgeControlsDiscovery, "kustomization")
		var kt kustypes.Kustomization
		if err := kt.Unmarshal(b.tree[file]); err != nil {
			b.g.incompletef("%s: unparseable kustomization: %v", file, err)
			continue
		}
		kt.FixKustomization()
		for _, r := range kustomizationReads(&kt) {
			b.buildReads(dir, buildID, r.entry, r.field)
		}
		for _, h := range kt.HelmCharts {
			ext := b.g.node(KindExternal, "helm:"+h.Repo+"/"+h.Name+"@"+h.Version)
			b.g.edge(ext, buildID, EdgeReads, "helmCharts")
		}
		if features := b.renderer.Unmodelled(dir); len(features) > 0 {
			b.g.edge(buildID, buildID, EdgeMayInfluence, "unmodelled: "+strings.Join(features, ","))
		}
	}
}

// buildRead is one local entry a kustomization reads, with the field that names it.
type buildRead struct{ entry, field string }

// kustomizationReads lists every local entry a kustomization reads, in field order.
func kustomizationReads(kt *kustypes.Kustomization) []buildRead {
	var out []buildRead
	add := func(field string, entries ...string) {
		for _, e := range entries {
			if e != "" {
				out = append(out, buildRead{entry: e, field: field})
			}
		}
	}
	add("resources", kt.Resources...)
	add("components", kt.Components...)
	add("crds", kt.Crds...)
	for i, p := range kt.Patches {
		add(fmt.Sprintf("patches[%d]", i), p.Path)
	}
	for i, p := range kt.Replacements {
		add(fmt.Sprintf("replacements[%d]", i), p.Path)
	}
	gens := append(append([]kustypes.ConfigMapArgs(nil), kt.ConfigMapGenerator...),
		secretAsConfigMapArgs(kt.SecretGenerator)...)
	for _, gen := range gens {
		for _, src := range append(append([]string(nil), gen.FileSources...), gen.EnvSources...) {
			if _, file, ok := manifestanalyzer.SplitGeneratorFileSource(src); ok {
				add("generator "+gen.Name, file)
			}
		}
	}
	for _, h := range kt.HelmCharts {
		add("helmCharts valuesFile", h.ValuesFile)
	}
	add("generators/transformers", kt.Generators...)
	add("generators/transformers", kt.Transformers...)
	return out
}

func secretAsConfigMapArgs(in []kustypes.SecretArgs) []kustypes.ConfigMapArgs {
	out := make([]kustypes.ConfigMapArgs, 0, len(in))
	for _, s := range in {
		out = append(out, kustypes.ConfigMapArgs{GeneratorArgs: s.GeneratorArgs})
	}
	return out
}

// buildReads records that the build in dir reads one entry: a file, another build, or
// something outside the tree.
func (b *builder) buildReads(dir, buildID, entry, field string) {
	if manifestanalyzer.IsRemoteKustomizeEntry(entry) {
		b.g.edge(b.g.node(KindExternal, "kustomize:"+entry), buildID, EdgeReads, field)
		b.g.incompletef("build %s reads remote %s (%s); never fetched", dir, entry, field)
		return
	}
	target := manifestanalyzer.KustomizeEntryPath(dir, entry)
	if target == "" {
		b.g.incompletef("build %s: %s entry %q escapes the tree", dir, field, entry)
		return
	}
	if _, isKust := b.builds[target]; isKust {
		b.g.edge(b.g.node(KindBuild, target), buildID, EdgeReads, field)
		return
	}
	if _, ok := b.tree[target]; !ok {
		b.g.incompletef("build %s: %s entry %q names nothing in the tree", dir, field, entry)
		return
	}
	b.g.edge(b.g.node(KindFile, target), buildID, EdgeReads, field)
}

// render builds one directory once and adds what it produces. It is called for every render
// root and again for any directory a deployer applies directly, which Flux and Argo CD build
// on its own even when another kustomization includes it.
func (b *builder) render(dir string) []string {
	if ids, done := b.rendered[dir]; done {
		return ids
	}
	b.rendered[dir] = nil
	objects, err := b.renderer.Render(dir)
	if err != nil {
		b.g.incompletef("build %s fails: %v", dir, err)
		return nil
	}
	buildID := b.g.node(KindBuild, dir)
	ids := make([]string, 0, len(objects))
	for _, ro := range objects {
		o := ro.Object
		id := b.g.node(KindRendered, fmt.Sprintf("%s|%s|%s|%s", dir, o.GetKind(), o.GetNamespace(), o.GetName()))
		ids = append(ids, id)
		b.objects[id] = o
		b.g.edge(buildID, id, EdgeProduces, "")
		switch {
		case ro.OriginPath != "":
			b.g.edge(b.originNode(ro), id, EdgeProduces, "origin")
		case ro.GeneratedIn != "":
			b.g.edge(b.g.node(KindBuild, slashDir(ro.GeneratedIn)), id, EdgeProduces, "configMapGenerator")
		}
		for _, t := range ro.TransformedBy {
			b.g.edge(b.g.node(KindBuild, slashDir(t.ConfiguredIn)), id, EdgeMayInfluence, t.Kind)
		}
		b.addAttribution(id, ro.Overrides)
	}
	b.rendered[dir] = ids
	return ids
}

// originNode finds the source document an object came from: the one document of its origin file
// whose kind matches and whose name the rendered name contains (a prefix or suffix transformer
// renames). It falls back to the file, which is the conservative answer.
func (b *builder) originNode(ro manifestanalyzer.RenderedEvidence) string {
	var match string
	for _, d := range b.docs {
		if d.file != ro.OriginPath || d.obj.GetKind() != ro.Object.GetKind() {
			continue
		}
		if d.obj.GetName() == ro.Object.GetName() {
			return d.id
		}
		if d.obj.GetName() != "" && strings.Contains(ro.Object.GetName(), d.obj.GetName()) {
			match = d.id
		}
	}
	if match != "" {
		return match
	}
	return b.g.node(KindFile, ro.OriginPath)
}

// addAttribution draws the dye's answer: which images: or replicas: entry supplies a value.
func (b *builder) addAttribution(id string, rd *manifestanalyzer.RenderedOverrides) {
	if rd == nil {
		return
	}
	slots := sortedKeys(rd.Images)
	for _, slot := range slots {
		img := rd.Images[slot]
		for field, entry := range map[string]*manifestanalyzer.ImageOverride{"name": img.Name, "tag": img.Tag, "digest": img.Digest} {
			if entry != nil {
				b.g.edge(b.g.node(KindBuild, slashDir(entry.Source)), id, EdgeSupplies,
					fmt.Sprintf("images[%d] %s of %s", entry.Index, field, slot))
			}
		}
	}
	if rd.Replicas != nil && rd.Replicas.Entry != nil {
		b.g.edge(b.g.node(KindBuild, slashDir(rd.Replicas.Entry.Source)), id, EdgeSupplies,
			fmt.Sprintf("replicas[%d]", rd.Replicas.Entry.Index))
	}
}
