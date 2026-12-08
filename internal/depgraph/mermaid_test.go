// SPDX-License-Identifier: Apache-2.0

package depgraph

// The graph drawn as a Mermaid flowchart.
//
// The text export lists every edge with its evidence and is what a test compares. This drawing is
// for a reader: it lays the graph out in the layers of docs/future/spike-2-0-dependency-graph.md
// ("What the graph is"), and it merges what would otherwise bury the structure:
//
//   - a file holding documents is a box around them, so its "contains" edges are drawn as nesting;
//   - the objects one build renders are one box, and that build's produces and transformer
//     edges to them are one arrow to the box;
//   - parallel edges between two nodes are one arrow carrying every label.
//
// A View colours a traversal on top: the changed nodes, everything the graph says they
// reach, and the outputs that changed although the graph did not reach them.

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

// View marks a traversal on a drawing. All three lists hold node IDs; a missed ID need not
// be a node of the graph (an output that only the new revision renders).
type View struct {
	// Changed are the nodes a change starts from.
	Changed []string
	// Reached are the nodes the graph says the change can affect.
	Reached []string
	// Missed are outputs that did change although the graph did not reach them.
	Missed []string
}

// mermaidLayer is one column of the drawing.
type mermaidLayer struct {
	id, title string
	kinds     []NodeKind
}

func mermaidLayers() []mermaidLayer {
	return []mermaidLayer{
		{"outside", "Outside the tree: no commit controls these", []NodeKind{KindCluster, KindExternal}},
		{"git", "Git tree: files and the documents they hold", []NodeKind{KindFile, KindDocument}},
		{"builds", "Builds, generators, transformers and charts", []NodeKind{
			KindBuild, KindGenerator, KindTransformer, KindChart,
		}},
		{"deployers", "Deployers and GitTargets: what reads the tree", []NodeKind{KindDeployer, KindTarget}},
		{"output", "Output: what gets applied", []NodeKind{KindRendered, KindApplied, KindExpanded}},
	}
}

// mermaidClasses are the node styles: one per kind, then the traversal marks, which come last so
// they win.
const mermaidClasses = `  classDef file fill:#f1f5f9,stroke:#64748b,color:#0f172a
  classDef doc fill:#ffffff,stroke:#64748b,color:#0f172a
  classDef build fill:#dbeafe,stroke:#2563eb,color:#0f172a
  classDef generator fill:#cffafe,stroke:#0891b2,color:#0f172a
  classDef transformer fill:#fef3c7,stroke:#d97706,color:#0f172a
  classDef chart fill:#dbeafe,stroke:#2563eb,color:#0f172a
  classDef deployer fill:#ede9fe,stroke:#7c3aed,color:#0f172a
  classDef target fill:#e0e7ff,stroke:#4338ca,color:#0f172a
  classDef rendered fill:#dcfce7,stroke:#16a34a,color:#0f172a
  classDef applied fill:#bbf7d0,stroke:#15803d,color:#0f172a
  classDef expanded fill:#fef9c3,stroke:#ca8a04,color:#0f172a
  classDef cluster fill:#fee2e2,stroke:#dc2626,color:#0f172a
  classDef external fill:#fee2e2,stroke:#dc2626,color:#0f172a
  classDef changed fill:#dc2626,stroke:#7f1d1d,stroke-width:3px,color:#ffffff
  classDef reached fill:#fb923c,stroke:#9a3412,stroke-width:2px,color:#0f172a
  classDef missed fill:#ffffff,stroke:#dc2626,stroke-width:3px,stroke-dasharray:6 3,color:#991b1b
`

// mermaidWriter holds the state of one drawing.
type mermaidWriter struct {
	g *Graph
	// nodes are the graph's nodes plus any missed output only the new revision renders.
	nodes map[string]NodeKind
	ids   map[string]string // graph node -> drawn node or box
	mark  map[string]string // graph node -> traversal class
	// fileBox holds, per file with documents, the documents drawn inside it.
	fileBox map[string][]string
	// outBox holds, per built directory, the rendered objects drawn inside it.
	outBox map[string][]string
	buf    bytes.Buffer
}

// WriteMermaid draws the graph as a Mermaid flowchart, without the code fence.
func WriteMermaid(g *Graph, view View) []byte {
	w := &mermaidWriter{
		g:       g,
		nodes:   make(map[string]NodeKind, len(g.Nodes())),
		ids:     map[string]string{},
		mark:    map[string]string{},
		fileBox: map[string][]string{},
		outBox:  map[string][]string{},
	}
	for id, k := range g.Nodes() {
		w.nodes[id] = k
	}
	w.markView(view)
	w.group()
	w.buf.WriteString("flowchart LR\n")
	w.buf.WriteString(mermaidClasses)
	for _, layer := range mermaidLayers() {
		w.writeLayer(layer)
	}
	w.writeEdges()
	w.writeMarks()
	return w.buf.Bytes()
}

func (w *mermaidWriter) markView(view View) {
	for _, id := range view.Reached {
		w.mark[id] = "reached"
	}
	for _, id := range view.Changed {
		w.mark[id] = "changed"
	}
	for _, id := range view.Missed {
		w.mark[id] = "missed"
		if _, ok := w.nodes[id]; !ok {
			w.nodes[id] = KindRendered
		}
	}
}

// group decides the boxes and gives every node and box a stable drawn ID.
func (w *mermaidWriter) group() {
	for _, id := range sortedKeys(w.nodes) {
		switch w.nodes[id] {
		case KindDocument:
			file, _, _ := strings.Cut(strings.TrimPrefix(id, "doc:"), "#")
			w.fileBox["file:"+file] = append(w.fileBox["file:"+file], id)
		case KindRendered:
			dir, _, _ := strings.Cut(strings.TrimPrefix(id, "rendered:"), "|")
			w.outBox[dir] = append(w.outBox[dir], id)
		case KindFile, KindBuild, KindGenerator, KindTransformer, KindChart, KindDeployer, KindApplied,
			KindExpanded, KindCluster, KindExternal, KindTarget, KindApplier:
		}
	}
	for i, id := range sortedKeys(w.nodes) {
		w.ids[id] = fmt.Sprintf("n%d", i)
	}
	for i, dir := range sortedKeys(w.outBox) {
		w.ids["out:"+dir] = fmt.Sprintf("o%d", i)
	}
}

func (w *mermaidWriter) writeLayer(layer mermaidLayer) {
	var members []string
	for _, id := range sortedKeys(w.nodes) {
		for _, k := range layer.kinds {
			if w.nodes[id] == k {
				members = append(members, id)
			}
		}
	}
	if len(members) == 0 {
		return
	}
	fmt.Fprintf(&w.buf, "  subgraph %s[\"%s\"]\n", layer.id, mermaidText(layer.title))
	for _, id := range members {
		w.writeMember(id)
	}
	if layer.id == "output" {
		for _, dir := range sortedKeys(w.outBox) {
			w.writeBox(w.ids["out:"+dir], "rendered by "+dir, w.outBox[dir])
		}
	}
	w.buf.WriteString("  end\n")
}

// writeMember draws one node of a layer, or the box of a file that holds documents. Documents and
// rendered objects are drawn by their boxes.
func (w *mermaidWriter) writeMember(id string) {
	switch w.nodes[id] {
	case KindDocument, KindRendered:
		return
	case KindFile:
		if docs, ok := w.fileBox[id]; ok {
			w.writeBox(w.ids[id], strings.TrimPrefix(id, "file:"), docs)
			return
		}
	case KindBuild, KindGenerator, KindTransformer, KindChart, KindDeployer, KindApplied, KindExpanded,
		KindCluster, KindExternal, KindTarget, KindApplier:
	}
	w.writeNode(id)
}

func (w *mermaidWriter) writeBox(boxID, title string, members []string) {
	fmt.Fprintf(&w.buf, "    subgraph %s[\"%s\"]\n", boxID, mermaidText(title))
	for _, id := range members {
		w.buf.WriteString("  ")
		w.writeNode(id)
	}
	w.buf.WriteString("    end\n")
}

func (w *mermaidWriter) writeNode(id string) {
	kind := w.nodes[id]
	fmt.Fprintf(&w.buf, "    %s[\"%s\"]:::%s\n", w.ids[id], w.label(id), kind)
}

// chainCaption is the deployer a chain ends with, as an object caption.
func chainCaption(chain string) string {
	last := chain[strings.LastIndex(chain, " > ")+1:]
	last = strings.TrimPrefix(last, "> ")
	if _, obj, ok := strings.Cut(last, "#"); ok {
		last = obj
	}
	return objectCaption(last)
}

// chainEntry is where a chain starts: the file of a document applied by hand, or a build.
func chainEntry(chain string) string {
	first, _, _ := strings.Cut(chain, " > ")
	file, _, _ := strings.Cut(first, "#")
	return file
}

// label is a node's caption: what it is, without the key syntax the text export needs.
func (w *mermaidWriter) label(id string) string {
	kind, key, _ := strings.Cut(id, ":")
	switch NodeKind(kind) {
	case KindDocument:
		_, obj, _ := strings.Cut(key, "#")
		return mermaidText(objectCaption(obj))
	case KindRendered:
		const renderedKeyParts = 4 // dir|Kind|namespace|name
		parts := strings.Split(key, "|")
		if len(parts) == renderedKeyParts {
			return mermaidText(objectCaption(parts[1] + "/" + joinNonEmpty(parts[2], parts[3])))
		}
	case KindDeployer, KindExpanded:
		return mermaidText(kind+": "+chainCaption(key)) + "<br/>" + mermaidText(chainEntry(key))
	case KindApplied:
		chain, obj, _ := strings.Cut(key, "|")
		return mermaidText(objectCaption(strings.ReplaceAll(obj, "|", "/"))) + "<br/>" +
			mermaidText("applied by "+chainCaption(chain))
	case KindBuild:
		caption := "kustomize build<br/>" + mermaidText(key)
		if features := w.unmodelled(id); features != "" {
			caption += "<br/>" + mermaidText("unmodelled: "+features)
		}
		return caption
	case KindGenerator, KindTransformer:
		return entryLabel(NodeKind(kind), key)
	case KindChart:
		return "Helm chart<br/>" + mermaidText(key)
	case KindTarget:
		return "GitTarget<br/>" + mermaidText(key)
	case KindApplier:
		return "observed applier<br/>" + mermaidText(key)
	case KindFile, KindCluster, KindExternal:
	}
	return mermaidText(key)
}

// generatorLabel is a generator node's caption: the field and the entry, then the kustomization's
// directory.
func generatorLabel(key string) string {
	const generatorKeyParts = 4 // dir|Kind|namespace|name
	parts := strings.Split(key, "|")
	if len(parts) != generatorKeyParts || parts[1] == "" {
		return mermaidText(key)
	}
	field := strings.ToLower(parts[1][:1]) + parts[1][1:] + "Generator"
	return mermaidText(field+" "+joinNonEmpty(parts[2], parts[3])) + "<br/>" + mermaidText(parts[0])
}

// entryLabel is the caption of a node that stands for one entry of a kustomization: a generator
// entry or a transformer.
func entryLabel(kind NodeKind, key string) string {
	if kind == KindTransformer {
		return transformerLabel(key)
	}
	return generatorLabel(key)
}

// transformerLabel is a transformer node's caption: the builtin and the name it matches, then the
// kustomization's directory.
func transformerLabel(key string) string {
	const transformerKeyParts = 3 // dir|builtin|name
	parts := strings.Split(key, "|")
	if len(parts) != transformerKeyParts {
		return mermaidText(key)
	}
	return mermaidText(parts[1]+" "+parts[2]) + "<br/>" + mermaidText(parts[0])
}

// unmodelled reads a build's self-edge, which lists the kustomize features the analyzer does not
// model. The drawing shows it on the build instead of as a loop.
func (w *mermaidWriter) unmodelled(id string) string {
	for _, e := range w.g.outEdges(id) {
		if e.To == id {
			return strings.TrimPrefix(e.Evidence, "unmodelled: ")
		}
	}
	return ""
}

// objectCaption is "Kind namespace/name" from a "Kind.group/namespace/name" key. The group is left
// out of the drawing; the text export keeps it.
func objectCaption(obj string) string {
	kind, rest, _ := strings.Cut(obj, "/")
	kind, _, _ = strings.Cut(kind, ".")
	return kind + " " + rest
}

func joinNonEmpty(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

// mermaidEdge is one drawn arrow: every graph edge between the same two drawn endpoints.
type mermaidEdge struct {
	from, to   string
	kinds      map[EdgeKind]struct{}
	labels     []string
	transforms []string
}

func (w *mermaidWriter) writeEdges() {
	merged := map[[2]string]*mermaidEdge{}
	for _, e := range w.g.Edges() {
		from, to, ok := w.endpoints(e)
		if !ok {
			continue
		}
		key := [2]string{from, to}
		m := merged[key]
		if m == nil {
			m = &mermaidEdge{from: from, to: to, kinds: make(map[EdgeKind]struct{})}
			merged[key] = m
		}
		m.kinds[e.Kind] = struct{}{}
		if t, isTransform := strings.CutSuffix(e.Evidence, "Transformer"); isTransform {
			m.transforms = appendUnique(m.transforms, t)
			continue
		}
		m.labels = appendUnique(m.labels, edgeCaption(e))
	}
	keys := make([][2]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for _, k := range keys {
		w.writeEdge(merged[k])
	}
}

// endpoints maps a graph edge onto the drawing. A file's documents are nested in it, so their
// containment is the nesting itself; a kustomization's generator entries and transformers are
// drawn as nodes of their own, so it holds them with an arrow. A build's own self-edge is its
// caption, and a build's edges to the objects it renders go to their box.
func (w *mermaidWriter) endpoints(e Edge) (string, string, bool) {
	if (e.Kind == EdgeContains && w.nodes[e.To] == KindDocument) || e.From == e.To {
		return "", "", false
	}
	from, to := w.ids[e.From], w.ids[e.To]
	if w.nodes[e.From] == KindBuild && w.nodes[e.To] == KindRendered &&
		(e.Kind == EdgeProduces || e.Kind == EdgeMayInfluence) {
		dir, _, _ := strings.Cut(strings.TrimPrefix(e.To, "rendered:"), "|")
		if "build:"+dir == e.From {
			to = w.ids["out:"+dir]
		}
	}
	return from, to, from != "" && to != ""
}

func (w *mermaidWriter) writeEdge(m *mermaidEdge) {
	labels := m.labels
	if len(m.transforms) > 0 {
		sort.Strings(m.transforms)
		labels = append(labels, "transforms: "+strings.Join(m.transforms, ", "))
	}
	arrow := "-->"
	switch {
	case hasKind(m.kinds, EdgeSupplies):
		arrow = "==>"
	case onlyKinds(m.kinds, EdgeMayInfluence, EdgeControlsDiscovery):
		arrow = "-.->"
	}
	if len(labels) == 0 {
		fmt.Fprintf(&w.buf, "  %s %s %s\n", m.from, arrow, m.to)
		return
	}
	escaped := make([]string, 0, len(labels))
	for _, l := range labels {
		escaped = append(escaped, mermaidText(l))
	}
	fmt.Fprintf(&w.buf, "  %s %s|\"%s\"| %s\n", m.from, arrow, strings.Join(escaped, "<br/>"), m.to)
}

// edgeCaption is the short form of an edge: its kind and, when it says which field, the field.
func edgeCaption(e Edge) string {
	switch {
	case e.Kind == EdgeProduces && (e.Evidence == "" || e.Evidence == "origin"):
		return "produces"
	case e.Kind == EdgeProduces && strings.HasSuffix(e.Evidence, "Generator"):
		return "generates"
	case e.Kind == EdgeControlsDiscovery && e.Evidence == "kustomization":
		return "defines"
	case e.Evidence == "":
		return string(e.Kind)
	}
	evidence := strings.ReplaceAll(e.Evidence, "/spec/template/spec/", "")
	const maxEvidence = 48
	if len(evidence) > maxEvidence {
		evidence = evidence[:maxEvidence-1] + "…"
	}
	return string(e.Kind) + ": " + evidence
}

func hasKind(kinds map[EdgeKind]struct{}, k EdgeKind) bool {
	_, ok := kinds[k]
	return ok
}

func onlyKinds(kinds map[EdgeKind]struct{}, allowed ...EdgeKind) bool {
	for k := range kinds {
		found := false
		for _, a := range allowed {
			found = found || k == a
		}
		if !found {
			return false
		}
	}
	return true
}

func appendUnique(list []string, s string) []string {
	for _, l := range list {
		if l == s {
			return list
		}
	}
	return append(list, s)
}

// writeMarks applies the traversal classes. A box (a file with documents) takes a style, since
// Mermaid applies classes to nodes only.
func (w *mermaidWriter) writeMarks() {
	styles := map[string]string{
		"changed": "fill:#fecaca,stroke:#dc2626,stroke-width:3px",
		"reached": "fill:#fed7aa,stroke:#ea580c,stroke-width:2px",
		"missed":  "fill:#ffffff,stroke:#dc2626,stroke-width:3px,stroke-dasharray:6 3",
	}
	for _, id := range sortedKeys(w.mark) {
		drawn, ok := w.ids[id]
		if !ok {
			continue
		}
		if _, isBox := w.fileBox[id]; isBox {
			fmt.Fprintf(&w.buf, "  style %s %s\n", drawn, styles[w.mark[id]])
			continue
		}
		fmt.Fprintf(&w.buf, "  class %s %s\n", drawn, w.mark[id])
	}
}

// mermaidText escapes text for a quoted Mermaid label.
func mermaidText(s string) string {
	return strings.NewReplacer(
		"#", "#35;",
		`"`, "#quot;",
		"<", "#lt;",
		">", "#gt;",
		"|", "#124;",
	).Replace(s)
}
