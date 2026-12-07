// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
)

// A graph is drawn by pieces (docs/future/dependency-graph-in-production.md, "Updating by
// pieces"). Every node, edge, gap and fingerprint belongs to the drawing of one piece of the
// builder: a file, a build, a deployer instance, one object a build renders or a deployer
// applies. A drawing also records every input its piece read, each as a token with the value the
// piece saw. An update draws again only the pieces whose inputs changed: the rest it takes over
// as they were, drawn by the graph before.
//
// The graph is the union of the drawings in use. Two drawings may draw the same node or edge;
// it stays in the graph while one of them is in use (assembly counts the owners).

// drawing is what one piece drew, and what it read.
type drawing struct {
	nodes []nodeDecl
	edges []Edge
	gaps  []Gap
	// content is the fingerprints the piece contributes: see Graph.content.
	content map[string]string
	// reads are the inputs the piece read, each token with the value it saw, sorted by token once
	// sealed; reading collects them.
	reads   []tokenRead
	reading map[string]string

	// sets dedupe while the piece draws; seal drops them.
	nodeSet map[string]struct{}
	edgeSet map[Edge]struct{}
}

// tokenRead is one input a piece read, and the value it saw.
type tokenRead struct{ token, value string }

type nodeDecl struct {
	id   string
	kind NodeKind
}

func newDrawing() *drawing {
	return &drawing{nodeSet: map[string]struct{}{}, edgeSet: map[Edge]struct{}{}, reading: map[string]string{}}
}

// node draws a node and returns its ID.
func (d *drawing) node(kind NodeKind, key string) string {
	id := string(kind) + ":" + key
	if _, dup := d.nodeSet[id]; !dup {
		d.nodeSet[id] = struct{}{}
		d.nodes = append(d.nodes, nodeDecl{id: id, kind: kind})
	}
	return id
}

// has reports a node this drawing drew.
func (d *drawing) has(id string) bool {
	_, ok := d.nodeSet[id]
	return ok
}

// edge draws an edge. Its ends must be nodes some drawing draws.
func (d *drawing) edge(from, to string, kind EdgeKind, evidence string) {
	e := Edge{From: from, To: to, Kind: kind, Evidence: evidence}
	if _, dup := d.edgeSet[e]; dup {
		return
	}
	d.edgeSet[e] = struct{}{}
	d.edges = append(d.edges, e)
}

// gapf records missing evidence at a node.
func (d *drawing) gapf(node, format string, args ...any) {
	d.gaps = append(d.gaps, Gap{Node: node, Reason: fmt.Sprintf(format, args...)})
}

// fingerprint records the content Settle compares for a node.
func (d *drawing) fingerprint(id, sum string) {
	if d.content == nil {
		d.content = map[string]string{}
	}
	d.content[id] = sum
}

// read records an input and the value seen.
func (d *drawing) read(token, value string) {
	d.reading[token] = keptValue(value)
}

// keptValue is how a drawing keeps the value of an input it read: as it is when short, and as a
// digest when long. A value is only ever compared, and some are long: the documents of a file that
// declares one deployer per app list every app, and each of those deployers reads that list, so
// keeping the list itself would hold the square of the file.
func keptValue(value string) string {
	if len(value) <= keptValueMax {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + string(sum[:])
}

// keptValueMax is the longest value a drawing keeps as it is.
const keptValueMax = 64

// seal ends drawing: nothing is drawn into a sealed drawing, so a later graph may share it.
func (d *drawing) seal() *drawing {
	d.reads = make([]tokenRead, 0, len(d.reading))
	for token, value := range d.reading {
		d.reads = append(d.reads, tokenRead{token, value})
	}
	sort.Slice(d.reads, func(i, j int) bool { return d.reads[i].token < d.reads[j].token })
	d.nodeSet, d.edgeSet, d.reading = nil, nil, nil
	return d
}

// size is what drawing this piece cost: its nodes and edges.
func (d *drawing) size() int { return len(d.nodes) + len(d.edges) }

// Tokens name the inputs a piece reads. Each token class says what the value is, and which
// change to the tree or to another piece can change it (builder.value computes it). A piece that
// read a token whose value changed is drawn again; one whose tokens all kept their values is
// taken over.
//
// A dirty-only token has no value: any change it names draws its readers again.
const (
	// tokContent is a file's bytes: "c:<path>".
	tokContent = "c:"
	// tokExists is whether a file is there: "e:<path>".
	tokExists = "e:"
	// tokUnder is the set of files under a directory, at any depth: "u:<dir>". Dirty-only.
	tokUnder = "u:"
	// tokSubtree is every file under a directory, bytes and all: "s:<dir>". Dirty-only.
	tokSubtree = "s:"
	// tokDocsUnder is the documents of every file under a directory: "du:<dir>". Dirty-only.
	tokDocsUnder = "du:"
	// tokFileDocs is the documents of a file, by node ID: "fd:<path>".
	tokFileDocs = "fd:"
	// tokObject is the content of a document or a rendered object: "o:<node>".
	tokObject = "o:"
	// tokNamed is the documents and rendered objects a reference by kind and name can resolve
	// to: "n:<kind>/<name>".
	tokNamed = "n:"
	// tokKind is every document of one kind: "k:<kind>". Dirty-only.
	tokKind = "k:"
	// tokBuild is the kustomization file of a directory, if it holds one: "b:<dir>".
	tokBuild = "b:"
	// tokBuildsUnder is the kustomization directories under a directory: "bu:<dir>". Dirty-only.
	tokBuildsUnder = "bu:"
	// tokRoot is whether a build is a render target: "root:<dir>".
	tokRoot = "root:"
	// tokFileReads is the builds whose kustomization names a file: "fr:<path>".
	tokFileReads = "fr:"
	// tokRecordedBy is the render targets whose build kustomize recorded reading a file:
	// "rb:<path>".
	tokRecordedBy = "rb:"
	// tokRendered is what a build renders, by node ID, and whether it fails: "r:<build key>".
	tokRendered = "r:"
	// tokAppliesDir is what a deployer a render target renders says it applies: "ad:<node>".
	tokAppliesDir = "ad:"
	// tokSpawn is how a parent deployer applies a child deployer: "spawn:<chain>".
	tokSpawn = "spawn:"
	// tokChain is the builds above a build that may route one object into another: "chain:<dir>".
	tokChain = "chain:"
	// tokOut is the edges leaving a file and its documents, or a chart: "out:<node>". Dirty-only.
	tokOut = "out:"
	// tokMatched is whether an Application reads an .argocd-source file: "m:<path>".
	tokMatched = "m:"
	// tokSelf is the URLs that address this tree: "opt:self".
	tokSelf = "opt:self"
	// tokTargets is the GitTargets: "opt:targets".
	tokTargets = "opt:targets"
	// tokDyesNames is whether the renderer attributes an images: entry's newName, a decision over
	// every kustomization of the tree: "dye:names".
	tokDyesNames = "dye:names"
	// tokAlways is never the same: a piece that reads it is drawn again on every update.
	tokAlways = "always"
)

// dirtyOnly reports a token class that has no value: a change it names is always a change.
func dirtyOnly(token string) bool {
	for _, p := range []string{tokUnder, tokSubtree, tokDocsUnder, tokKind, tokBuildsUnder, tokOut} {
		if strings.HasPrefix(token, p) {
			return true
		}
	}
	return token == tokAlways
}

// joined is a list of strings as one token value.
func joined(items []string) string { return strings.Join(items, "\x00") }
