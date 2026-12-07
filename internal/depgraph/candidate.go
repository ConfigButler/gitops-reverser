// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"sort"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// What the writer asks about a change it plans and may never commit: the graph of the tree after
// it, without taking the lineage's renderer from the graph it is planned on, and the nodes a
// change it cannot plan may reach (a whole folder rewritten).

// Candidate is Apply for a tree the caller plans and may never commit, such as an open commit
// window's: the graph of the tree after changes, under the same options. Unlike Apply, it leaves
// the lineage's renderer with g, so the next Apply of g, or a second candidate of g, takes it over
// instead of building one over the whole tree. The renderer is patched for the candidate's build
// and patched back after it. The candidate holds every render it drew; a build of another
// directory on it (Render) builds a renderer of its own.
func (g *Graph) Candidate(changes []FileChange) *Graph {
	slot := g.st.rend
	owned := slot != nil && slot.at == g.st
	c := g.Apply(changes)
	if c == g || !owned || slot.at != c.st {
		return c
	}
	var undo []manifestanalyzer.FileChange
	for _, change := range g.effective(changes) {
		e, held := g.st.files.get(change.Path)
		undo = append(undo, manifestanalyzer.FileChange{Path: change.Path, Content: e.content, Removed: !held})
	}
	slot.r.Update(undo)
	slot.at = g.st
	return c
}

// NodesUnder is every node a change to the files at or under dir can change, in the vocabulary of
// ChangedNodes: each file, each of its documents, and the membership and the subtree of every
// directory above it. A caller that rewrites a whole folder, such as a resync, which the graph
// cannot plan, takes these as its changed nodes. Sorted.
func (g *Graph) NodesUnder(dir string) []string {
	set := map[string]struct{}{}
	for _, p := range g.FilesUnder(dir) {
		set[string(KindFile)+":"+p] = struct{}{}
		if !fault(faultNodesUnderSkipsDocuments) {
			for _, d := range g.st.fileDocs(p) {
				set[d] = struct{}{}
			}
		}
		for _, anc := range ancestorDirs(p) {
			set[dirNode(anc)] = struct{}{}
			set[subtreeNode(anc)] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ObjectsNamed lists the documents of the tree, and the objects its render targets render, of one
// kind and name in any namespace: what a write of that object edits or re-renders. kind is the
// object's kind without its group. Sorted.
func (g *Graph) ObjectsNamed(kind, name string) []string {
	return append([]string(nil), g.st.named.at(kind+"/"+name)...)
}

// IsMembershipNode reports a node that stands for which files a directory holds, or for everything
// under it, rather than for a file or an object: the address of a reader whose reads the graph
// does not list by file. Two changes that each add or remove a file of their own both reach such a
// node without changing anything the other reads.
func IsMembershipNode(id string) bool {
	key, ok := cutKind(id, KindFile)
	if !ok {
		return false
	}
	return len(key) > 0 && key[len(key)-1] == '/' || len(key) > 3 && key[len(key)-3:] == "/**"
}

// cutKind is the key of a node of kind k.
func cutKind(id string, k NodeKind) (string, bool) {
	prefix := string(k) + ":"
	if len(id) < len(prefix) || id[:len(prefix)] != prefix {
		return "", false
	}
	return id[len(prefix):], true
}
