// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Provenance is not dependency (docs/future/spike-2-0-dependency-graph.md, rules 1 to 3).
//
// kustomize's origin annotation says which document an object came from. That edge is precise,
// and it is the whole dependency only when the build does nothing with the document beyond
// passing it through to its own output. This file decides when that holds, and draws the broader
// dependency when it does not:
//
//   - a file a build reads as something other than a resource (a patch, a replacement source
//     file, a generator input, a CRD schema) is read for its content: every document in it
//     reaches the build;
//   - a document read as a resource reaches the first build on its way to every root whose
//     features may read one object to change another (replacements, vars, plugins, a merging
//     generator, any feature not known to be per-object): crossObjectFeatures;
//   - an origin that names a file holding several candidates is traced with a dye; when the dye
//     cannot settle it, every candidate is linked.

// perObjectFields are the kustomization fields known to change each object from that object
// and the kustomization alone. Any other field may read one object to change another, so a
// build that sets it routes every resource it reads to all of its outputs.
//
// A configMapGenerator or secretGenerator with behavior "merge" or "replace" is per-object too:
// measured, kustomize keeps the resource's name without a hash suffix, so no reference to it
// changes (the merging-generator coverage case).
//
// A rename (namePrefix, nameSuffix) rewrites references by name, so it is per-object only while
// names stay put. A document whose identity changes is a structure change: ChangedNodes then
// names its file, which reaches the whole build.
func perObjectFields() map[string]struct{} {
	return map[string]struct{}{
		"apiVersion": {}, "kind": {}, "metadata": {},
		"resources": {}, "bases": {}, "components": {}, "crds": {},
		"namespace": {}, "namePrefix": {}, "nameSuffix": {},
		"commonLabels": {}, "labels": {}, "commonAnnotations": {},
		"images": {}, "replicas": {},
		"patches": {}, "patchesStrategicMerge": {}, "patchesJson6902": {},
		"configMapGenerator": {}, "secretGenerator": {}, "generatorOptions": {},
		"helmCharts": {}, "helmGlobals": {},
		"buildMetadata": {}, "sortOptions": {}, "openapi": {},
	}
}

// crossObjectFeatures lists the fields of a kustomization that may make one resource's content
// change another object, sorted. Empty means the build passes each resource through to its
// own outputs.
func crossObjectFeatures(raw []byte) []string {
	var k map[string]any
	if err := yaml.Unmarshal(raw, &k); err != nil {
		return []string{"unparseable kustomization"}
	}
	allowed := perObjectFields()
	var out []string
	for field := range k {
		if _, ok := allowed[field]; !ok {
			out = append(out, field)
		}
	}
	slices.Sort(out)
	return out
}

// routeFile draws, for every document of a file, the dependency its provenance edges do not carry.
func (b *builder) routeFile(p string) {
	docs := b.docsOfFile(p)
	reads := b.fileReadsOf(p)
	for _, d := range docs {
		for _, r := range reads {
			build := b.g.node(KindBuild, r.entry)
			if r.field != "resources" {
				b.g.edge(d.id, build, EdgeMayInfluence, r.field+" (read for its content)")
				continue
			}
			for _, link := range b.chainOf(r.entry) {
				b.g.edge(d.id, b.g.node(KindBuild, link.dir), EdgeMayInfluence,
					"resources, through "+link.dir+" ("+strings.Join(link.features, ", ")+")")
			}
		}
	}
}

// isResourceRead reports an edge of a file a build reads as resources.
func isResourceRead(e Edge) bool {
	return e.Kind == EdgeReads && (e.Evidence == "resources" || e.Evidence == "crds" || e.Evidence == "components")
}

// chainLink is one build of a crossObjectChain, with its cross-object features.
type chainLink struct {
	dir      string
	features []string
}

// chainOf is crossObjectChain of a build, read as an input.
func (b *builder) chainOf(dir string) []chainLink {
	v := b.s.chains.at(dir)
	b.g.read(tokChain+dir, v)
	if v == "" {
		return nil
	}
	var out []chainLink
	for _, part := range strings.Split(v, "\x00") {
		d, features, _ := strings.Cut(part, "\x01")
		out = append(out, chainLink{dir: d, features: strings.Split(features, "\x02")})
	}
	return out
}

// chainValue is crossObjectChain of a build, with the features of each link, as a token value.
func (b *builder) chainValue(dir string) string {
	var parts []string
	for _, d := range b.crossObjectChain(dir) {
		parts = append(parts, d+"\x01"+strings.Join(b.crossObjectFeatures(d), "\x02"))
	}
	return joined(parts)
}

// crossObjectChain lists the builds on the way from dir to every root, dir included, that have
// cross-object features, with the components they include. It stops climbing at such a build:
// what that build produces already reaches every build above it. It climbs through components
// as well as resources: a component's resources join the build that includes it, and that
// build's features run over them.
func (b *builder) crossObjectChain(dir string) []string {
	var out []string
	seen := map[string]struct{}{}
	queue := []string{dir}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if _, ok := seen[cur]; ok {
			continue
		}
		seen[cur] = struct{}{}
		if b.isCrossObject(cur) {
			out = append(out, cur)
			continue
		}
		for _, r := range b.s.readers.at(cur) {
			if r.field == "resources" || r.field == "components" {
				queue = append(queue, r.entry)
			}
		}
	}
	slices.Sort(out)
	return out
}

// isCrossObject reports a build with cross-object features of its own or in a component it
// includes, at any depth: a component's transformers run over the including build's resources,
// and so do those of every component it includes in turn.
func (b *builder) isCrossObject(dir string) bool {
	return len(b.crossObjectFeatures(dir)) > 0
}

// crossObjectFeatures lists the cross-object features of a build and of every component it
// includes, transitively, naming the component each comes from.
func (b *builder) crossObjectFeatures(dir string) []string {
	var out []string
	seen := map[string]struct{}{}
	var visit func(cur, via string)
	visit = func(cur, via string) {
		if _, ok := seen[cur]; ok {
			return
		}
		seen[cur] = struct{}{}
		for _, f := range b.s.cross.at(cur) {
			out = append(out, via+f)
		}
		if fault(faultShallowComponents) && cur != dir {
			return
		}
		for _, c := range b.s.components.at(cur) {
			visit(c, "component "+c+": ")
		}
	}
	visit(dir, "")
	return out
}

// origin is the documents a rendered object came from, with the evidence that named them.
type origin struct {
	docs     []string
	evidence string
}

// provenanceAnnotation is the dye traceOrigins writes on each candidate document.
const provenanceAnnotation = "depgraph.configbutler.ai/source"

// origins names the source documents of every object of one build. The origin annotation names a
// file. Its documents of the object's kind and group are the candidates: one candidate is the
// answer, and several are traced with a dyed render. A candidate the dye cannot settle links
// every candidate, never one guess.
func (b *builder) origins(dir string, objects []manifestanalyzer.RenderedEvidence) []origin {
	out := make([]origin, len(objects))
	ambiguous := map[string]struct{}{}
	for i, ro := range objects {
		if ro.OriginPath == "" {
			continue
		}
		out[i] = origin{docs: b.originCandidates(ro), evidence: "origin"}
		if len(out[i].docs) > 1 {
			ambiguous[ro.OriginPath] = struct{}{}
		}
	}
	if len(ambiguous) == 0 {
		return out
	}
	traced := b.traceOrigins(dir, ambiguous)
	for i, ro := range objects {
		if len(out[i].docs) <= 1 {
			continue
		}
		if id, ok := traced[renderedKey(dir, ro.Object)]; ok && slices.Contains(out[i].docs, id) {
			out[i] = origin{docs: []string{id}, evidence: "origin (traced)"}
			continue
		}
		out[i].evidence = "origin (ambiguous: every candidate)"
	}
	return out
}

// originCandidates are the documents of the origin file with the object's kind and group, or
// the file itself when it holds none.
func (b *builder) originCandidates(ro manifestanalyzer.RenderedEvidence) []string {
	var out []string
	for _, d := range b.docsOfFile(ro.OriginPath) {
		if qualifiedKind(d.obj) == qualifiedKind(ro.Object) {
			out = append(out, d.id)
		}
	}
	if len(out) == 0 {
		return []string{b.g.node(KindFile, ro.OriginPath)}
	}
	return out
}

// traceOrigins renders dir again with every document of the ambiguous files dyed with its own
// node ID, and reads the dye off each rendered object. The renderer, not this package, decides
// which document became which object. It returns nil when the dyed build fails.
func (b *builder) traceOrigins(dir string, files map[string]struct{}) map[string]string {
	replace := map[string][]byte{}
	for file := range files {
		var parts []string
		for _, d := range b.docsOfFile(file) {
			dyed := d.obj.DeepCopy()
			annotations := dyed.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[provenanceAnnotation] = d.id
			dyed.SetAnnotations(annotations)
			raw, err := yaml.Marshal(dyed.Object)
			if err != nil {
				return nil
			}
			parts = append(parts, string(raw))
		}
		replace[file] = []byte(strings.Join(parts, "---\n"))
	}
	objects, err := b.renderer.RenderWith(dir, replace)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, ro := range objects {
		if id := ro.Object.GetAnnotations()[provenanceAnnotation]; id != "" {
			out[renderedKey(dir, stripProvenance(ro.Object))] = id
		}
	}
	return out
}

func stripProvenance(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	annotations := out.GetAnnotations()
	delete(annotations, provenanceAnnotation)
	out.SetAnnotations(annotations)
	return out
}

// target draws a GitTarget the caller names, with what changes how the writer reads its folder:
// every kustomization at or under the folder, which decides where a document is placed and what
// governs it. Which files the writer leaves alone is the GitTarget's spec.ignoredFiles, not a file
// of the tree: a change of it is a new generation of the GitTarget, which closes its windows. A
// plain file coming or going changes only its own documents, which a write of them touches by name,
// so the folder's membership is not an input of the target: two writes that each add a file of
// their own do not depend on each other through it.
func (b *builder) target(t Target) {
	dir := strings.Trim(t.Path, "/")
	if dir == "" {
		dir = "."
	}
	target := b.g.node(KindTarget, t.Name)
	if fault(faultTargetIgnoresKustomizations) {
		return
	}
	builds := b.buildsUnder(dir)
	if _, ok := b.buildOf(dir); ok {
		builds = append([]string{dir}, builds...)
	}
	for _, k := range builds {
		file, _ := b.buildOf(k)
		b.g.edge(b.g.node(KindFile, file), target, EdgeControlsDiscovery,
			"a kustomization under the folder places and governs what the writer writes")
	}
}

// unconsumedSig is what decides the gap of a file of documents: whether anything reads it.
func (b *builder) unconsumedSig(file string) string {
	docs := b.fileDocsOf(file)
	b.g.read(tokTargets, targetsValue(b.s.opts.Targets))
	b.g.read(tokOut+file, "")
	return boolValue(b.consumed(file, docs)) + joined(docs)
}

// UnreadFileReason ends the reason of the gap at a file of documents nothing is known to read:
// "<file>: <UnreadFileReason>".
const UnreadFileReason = "no build, deployer or GitTarget is known to read it"

// unconsumed records a gap at a file of documents that no build, deployer or GitTarget is known
// to read. The graph cannot say what applies such a file, so it cannot say what a change to it
// leaves alone. It reads the graph assembled from every other piece.
func (b *builder) unconsumed(file string) {
	docs := b.s.fileDocs(file)
	if len(docs) == 0 || b.consumed(file, docs) {
		return
	}
	reason := fmt.Sprintf("%s: %s", file, UnreadFileReason)
	b.g.gapf(b.g.node(KindFile, file), "%s", reason)
	for _, d := range docs {
		b.g.gapf(d, "%s", reason)
	}
}

func (b *builder) consumed(file string, docs []string) bool {
	for _, t := range b.s.opts.Targets {
		if dir := strings.Trim(t.Path, "/"); dir == "" || dir == "." || under(file, dir) {
			return true
		}
	}
	for _, id := range append([]string{string(KindFile) + ":" + file}, docs...) {
		for _, e := range b.s.out.at(id) {
			if e.Kind != EdgeContains {
				return true
			}
		}
	}
	return false
}

// staticDir is the directory part of a glob before its first wildcard: the directory whose
// membership decides what the glob matches.
func staticDir(pattern string) string {
	var fixed []string
	for _, seg := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if strings.ContainsAny(seg, "*?[{") {
			break
		}
		fixed = append(fixed, seg)
	}
	if len(fixed) == len(strings.Split(strings.Trim(pattern, "/"), "/")) && len(fixed) > 0 {
		fixed = fixed[:len(fixed)-1]
	}
	if len(fixed) == 0 {
		return "."
	}
	return strings.Join(fixed, "/")
}
