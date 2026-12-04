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
		return fmt.Sprintf("%s#%s/%s/%s", file, qualifiedKind(obj), ns, name)
	}
	return fmt.Sprintf("%s#%s/%s", file, qualifiedKind(obj), name)
}

// qualifiedKind is an object's kind with its API group: "Deployment.apps", or "ConfigMap" for
// the core group. Two kinds of one name in different groups are different objects.
func qualifiedKind(obj *unstructured.Unstructured) string {
	if group := groupOf(obj.GetAPIVersion()); group != "" {
		return obj.GetKind() + "." + group
	}
	return obj.GetKind()
}

// renderedKey is the key of a rendered node: the directory built and the object's identity.
func renderedKey(dir string, obj *unstructured.Unstructured) string {
	return fmt.Sprintf("%s|%s|%s|%s", dir, qualifiedKind(obj), obj.GetNamespace(), obj.GetName())
}

// generatorEvidence names the generator on a produces edge, in the kustomization's own field
// names: "configMapGenerator", "secretGenerator".
func generatorEvidence(builtin string) string {
	if builtin == "" {
		return "generator"
	}
	return strings.ToLower(builtin[:1]) + builtin[1:]
}

// dirNode is the node of a directory: what a change to the set of files under it reaches.
func dirNode(dir string) string {
	return string(KindFile) + ":" + dir + "/"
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
		seen := map[string]struct{}{}
		for _, d := range parseDocuments(p, f.Content) {
			if _, dup := seen[d.id]; dup {
				b.g.gapf(fileID, "%s holds two documents with the identity %s", p, d.id)
			}
			seen[d.id] = struct{}{}
			b.fileDocs[p] = append(b.fileDocs[p], d.id)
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
	for i, body := range documentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		out = append(out, sourceDoc{id: string(KindDocument) + ":" + docKey(p, obj, i), file: p, obj: obj})
	}
	return out
}

// documentBodies is every document of a file, empty ones included, at the indexes
// manifestedit.DocumentBody uses. manifestedit.DocumentCount counts only the documents that are not
// empty, so a loop over that count stops short of the last document of a file holding an empty one.
func documentBodies(content []byte) [][]byte {
	var out [][]byte
	for i := 0; ; i++ {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			return out
		}
		out = append(out, body)
	}
}

// ChangedNodes names what changed between two revisions of a tree, as precisely as the graph can
// address it:
//
//   - the documents whose content changed, appeared or went away;
//   - the whole file as well when it holds no documents (a build file, a generator input), when
//     its bytes changed but its documents did not (a comment, an unparsed part), or when the set
//     of document identities in it changed (a document added, removed or renamed): an identity
//     change is a structure change, which the file's consumers must see;
//   - for a file that appeared or went away, the file and every directory above it, so a
//     consumer of a directory's membership (a GitTarget, a Flux path without a kustomization,
//     an Argo CD directory source or generator) is reached.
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
		if inOld != inCur {
			for _, dir := range ancestorDirs(p) {
				set[dirNode(dir)] = struct{}{}
			}
		}
		docs, identityChanged := changedDocuments(p, a, c)
		if len(docs) == 0 || identityChanged || inOld != inCur {
			set[string(KindFile)+":"+p] = struct{}{}
		}
		for _, d := range docs {
			set[d] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// ancestorDirs lists the directories above a path, nearest first, ending with ".".
func ancestorDirs(p string) []string {
	var out []string
	for dir := slashDir(p); ; dir = slashDir(dir) {
		out = append(out, dir)
		if dir == "." {
			return out
		}
	}
}

// changedDocuments compares the documents of two versions of one file, by identity, and reports
// whether the set of identities differs.
func changedDocuments(p string, before, after []byte) ([]string, bool) {
	if !holdsDocuments(p, before) && !holdsDocuments(p, after) {
		return nil, false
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
	identityChanged := false
	for id, v := range c {
		old, existed := a[id]
		identityChanged = identityChanged || !existed
		if old != v || !existed {
			out = append(out, id)
		}
	}
	for id := range a {
		if _, ok := c[id]; !ok {
			out = append(out, id)
			identityChanged = true
		}
	}
	return out, identityChanged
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
			b.g.gapf(buildID, "%s: unparseable kustomization: %v", file, err)
			continue
		}
		kt.FixKustomization()
		b.crossObject[dir] = crossObjectFeatures(b.tree[file])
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
		b.g.gapf(buildID, "build %s reads remote %s (%s); never fetched", dir, entry, field)
		return
	}
	target := manifestanalyzer.KustomizeEntryPath(dir, entry)
	if target == "" {
		b.g.gapf(buildID, "build %s: %s entry %q escapes the tree", dir, field, entry)
		return
	}
	if _, isKust := b.builds[target]; isKust {
		b.g.edge(b.g.node(KindBuild, target), buildID, EdgeReads, field)
		b.readers[target] = append(b.readers[target], buildRead{entry: dir, field: field})
		// The included build is not a root while this kustomization exists. When it goes away,
		// or when a new one includes a root, the build's own outputs appear or disappear: its
		// root status hangs off the presence of the including file, which its directory names.
		b.g.edge(dirNode(dir), b.g.node(KindBuild, target), EdgeControlsDiscovery,
			"included by "+b.builds[dir]+" ("+field+"): a root without it")
		return
	}
	if _, ok := b.tree[target]; !ok {
		b.g.gapf(buildID, "build %s: %s entry %q names nothing in the tree", dir, field, entry)
		return
	}
	b.g.edge(b.g.node(KindFile, target), buildID, EdgeReads, field)
	b.fileReads[target] = append(b.fileReads[target], buildRead{entry: dir, field: field})
}

// render builds one directory once and adds what it produces. It is called for every render
// root and again for any directory a deployer applies directly, which Flux and Argo CD build
// on its own even when another kustomization includes it.
func (b *builder) render(dir string) []string {
	if ids, done := b.rendered[dir]; done {
		return ids
	}
	b.rendered[dir] = nil
	buildID := b.g.node(KindBuild, dir)
	objects, err := b.renderer.Render(dir)
	if err != nil {
		b.g.gapf(buildID, "build %s fails: %v", dir, err)
		return nil
	}
	origins := b.origins(dir, objects)
	ids := make([]string, 0, len(objects))
	for i, ro := range objects {
		o := ro.Object
		id := b.g.node(KindRendered, renderedKey(dir, o))
		ids = append(ids, id)
		b.objects[id] = o
		b.g.edge(buildID, id, EdgeProduces, "")
		switch {
		case ro.OriginPath != "":
			for _, origin := range origins[i].docs {
				b.g.edge(origin, id, EdgeProduces, origins[i].evidence)
			}
		case ro.GeneratedBy.ConfiguredIn != "":
			b.g.edge(b.g.node(KindBuild, slashDir(ro.GeneratedBy.ConfiguredIn)), id, EdgeProduces,
				generatorEvidence(ro.GeneratedBy.Kind))
		default:
			// kustomize reports no origin (a patch removed the annotations, or a generator made
			// it): which resource became this object is unknown, so every resource reaches it.
			b.crossObject[dir] = append(b.crossObject[dir], "no origin reported for "+renderedKey(dir, o))
		}
		for _, t := range ro.TransformedBy {
			b.g.edge(b.g.node(KindBuild, slashDir(t.ConfiguredIn)), id, EdgeMayInfluence, t.Kind)
		}
		b.addAttribution(id, ro.Overrides)
	}
	b.rendered[dir] = ids
	return ids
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
