// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// builder runs one update: it turns the state of a graph and a set of changed files into the
// state of the graph after them. New is an update from the empty graph, so a fresh build and an
// incremental one are the same code, and differ only in what they find to take over.
//
// An update runs in phases, each finishing what the next one reads (the token classes name who
// produces each input):
//
//  1. the tree: the changed files;
//  2. files: the documents of every changed file;
//  3. builds: which directories hold a kustomization, and what each kustomization names;
//  4. renders: the render targets, and every build a render target or a deployer builds;
//  5. deployers: charts, documents that describe themselves, GitTargets, entries and the
//     deployer instances they run, depth first;
//  6. what is derived from all of it: entries kept, promotions, routing, the gaps of files no
//     one reads and charts no one renders.
//
// In every phase a frag is drawn again only when it is new, or when it read a token whose value
// changed: the frags the phase finds through the tokens marked dirty so far.
type builder struct {
	old, s *state
	asm    *assembler
	// dirty are the tokens whose value may have changed in this update; stale the frags that read
	// one of them, found through state.deps when the token was marked.
	dirty map[string]struct{}
	stale map[string]struct{}
	// done are the frags this update has drawn or checked.
	done map[string]struct{}
	work Work

	renderer *manifestanalyzer.TreeRenderer

	// The drawing in progress, and what it belongs to.
	g    *drawing
	near string
	cur  *instCtx
	// old frag of the one being drawn, whose pieces may be taken over.
	prev *frag
	// next pieces of the frag being drawn.
	pieces []*piece
	// chainsDirty says the inputs of crossObjectChain changed.
	chainsDirty bool
	// pending are the deployer instances to draw, by chain, with their depth.
	pending map[string]int
	// entriesChanged says an entry, or what a deployer applies, changed: which entries are kept,
	// and what keeps the others from being entries, are decided again.
	entriesChanged bool
	// appliers are the observed appliers of the options, by key: looked up once per deployer, and
	// once per key in optionsChanged, so a list of thousands costs what it holds, not its square.
	appliers map[string][]Applier
}

// instCtx is the deployer instance being drawn.
type instCtx struct {
	f    *frag
	in   instance
	sets map[string]string
}

func emptyState() *state {
	return &state{}
}

// advance builds the state after changes. changes must be effective (Graph.effective).
func advance(old *state, changes []FileChange, opts Options) *Graph {
	s := *old
	s.opts = opts
	b := &builder{
		old: old, s: &s,
		dirty: map[string]struct{}{}, stale: map[string]struct{}{}, done: map[string]struct{}{},
		pending: map[string]int{},
	}
	b.asm = &assembler{s: b.s, dirty: b.markDirty}
	b.appliers = appliersByKey(opts.Appliers)
	// A failed build is drawn again on every update (readBuild).
	b.markDirty(tokAlways)
	b.optionsChanged(old.opts, opts)
	changed := b.applyTree(changes)
	b.updateFiles(changed)
	b.updateBuilds(changed)
	b.updateRenders()
	b.updateDeployers(changed)
	b.updateDerived(changed)
	b.retryFailedReads()
	return &Graph{st: b.s, work: b.work}
}

// retryFailedReads marks the files whose read on demand failed while the graph was drawn, so that a
// change naming one again reads it again (Graph.Unread).
func (b *builder) retryFailedReads() {
	for p := range b.s.rend.failed.take() {
		if e, held := b.s.files.get(p); held && e.onDemand {
			e.retry = true
			b.s.files = b.s.files.set(p, e)
		}
	}
}

// ---------------------------------------------------------------------------------------------
// Tokens: marking, values, staleness.

// markDirty notes that a token's value may have changed, and the frags that read it.
func (b *builder) markDirty(token string) {
	if _, ok := b.dirty[token]; ok {
		return
	}
	b.dirty[token] = struct{}{}
	b.s.deps.at(token).each(func(ref string, _ struct{}) { b.stale[ref] = struct{}{} })
}

// value is a token's value in the state being built. Only the phases before the reader's own
// produce it, so it is final when read.
func (b *builder) value(token string) string {
	cls, key, _ := strings.Cut(token, ":")
	if v, ok := b.treeValue(cls+":", key); ok {
		return v
	}
	if v, ok := b.derivedValue(cls+":", key); ok {
		return v
	}
	switch token {
	case tokSelf:
		return joined(b.s.opts.SelfURLs)
	case tokTargets:
		return targetsValue(b.s.opts.Targets)
	}
	if key, ok := strings.CutPrefix(token, tokApplier); ok {
		return appliersValue(b.appliers[key])
	}
	panic("depgraph: no value for token " + token)
}

// treeValue is the value of a token about the files and what they hold.
func (b *builder) treeValue(cls, key string) (string, bool) {
	switch cls {
	case tokContent:
		return b.s.files.at(key).sum, true
	case tokExists:
		return boolValue(b.s.files.has(key)), true
	case tokFileDocs:
		return joined(b.s.fileDocs(key)), true
	case tokObject:
		if o, ok := b.s.objects.get(key); ok {
			return "1" + o.digest, true
		}
		return "", true
	case tokNamed:
		return joined(b.s.named.at(key)), true
	case tokBuild:
		return b.s.builds.at(key), true
	case tokRoot:
		return boolValue(b.s.roots.has(key)), true
	}
	return "", false
}

// derivedValue is the value of a token about what the pieces drew from the files.
func (b *builder) derivedValue(cls, key string) (string, bool) {
	switch cls {
	case tokFileReads:
		return readsValue(b.s.fileReads.at(key)), true
	case tokRecordedBy:
		return joined(b.s.recordedBy.at(key)), true
	case tokRendered:
		return renderedValue(b.s.frags.at(fragRender + key)), true
	case tokAppliesDir:
		return appliesDirValue(b.s.objects.at(key).obj), true
	case tokSpawn:
		return b.s.spawns.at(key).sig, true
	case tokChain:
		return b.s.chains.at(key), true
	case tokMatched:
		return boolValue(b.s.matched.at(key) > 0), true
	}
	return "", false
}

func boolValue(v bool) string {
	if v {
		return "1"
	}
	return ""
}

func readsValue(reads []buildRead) string {
	out := make([]string, len(reads))
	for i, r := range reads {
		out[i] = r.entry + "\x01" + r.field
	}
	return joined(out)
}

func renderedValue(f *frag) string {
	if f == nil {
		return "absent"
	}
	errText := ""
	if f.res.err != nil {
		errText = f.res.err.Error()
	}
	return joined(f.ids) + "\x01" + errText
}

func appliesDirValue(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	return deployerKind(obj) + "\x00" + appliesDir(obj)
}

// appliersValue is what a list of observed appliers says, in an order that does not depend on the
// caller's.
func appliersValue(appliers []Applier) string {
	out := make([]string, len(appliers))
	for i, a := range appliers {
		out[i] = a.Key() + "\x01" + cleanPath(a.Path) + "\x01" + boolValue(a.Held)
		if a.Path == "" {
			out[i] = a.Key() + "\x01\x01" + boolValue(a.Held)
		}
		out[i] += "\x01" + a.Declaration
	}
	sort.Strings(out)
	return joined(out)
}

// appliersByKey is the observed appliers by key, each list in the order given.
func appliersByKey(appliers []Applier) map[string][]Applier {
	out := make(map[string][]Applier, len(appliers))
	for _, a := range appliers {
		key := a.Key()
		out[key] = append(out[key], a)
	}
	return out
}

func targetsValue(targets []Target) string {
	out := make([]string, len(targets))
	for i, t := range targets {
		out[i] = t.Name + "\x01" + t.Path
	}
	return joined(out)
}

// isStale reports a frag that read a token whose value changed in this update.
func (b *builder) isStale(f *frag) bool {
	if _, ok := b.stale[f.ref]; !ok {
		return false
	}
	for _, d := range f.drawings() {
		if b.readsChanged(d) {
			return true
		}
	}
	return false
}

// readsChanged reports a drawing that read a token whose value changed.
func (b *builder) readsChanged(d *drawing) bool {
	for _, r := range d.reads {
		if _, ok := b.dirty[r.token]; !ok {
			continue
		}
		if dirtyOnly(r.token) || (keptValue(b.value(r.token)) != r.value && !fault(faultValueBlind)) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------
// Frags in and out of the state.

// install puts a frag in the state in place of the one with its ref, if any: its drawings into
// the graph, its reads into the index. A drawing both share stays as it is.
func (b *builder) install(f *frag) {
	old, _ := b.s.frags.get(f.ref)
	b.done[f.ref] = struct{}{}
	if old == f {
		return
	}
	kept := b.inUseKept(f.entry)
	if old != nil {
		keptOld := b.inUseKept(old.entry)
		b.swapDrawings(old.inUse(keptOld), f.inUse(kept))
		b.swapReads(old, f)
	} else {
		b.swapDrawings(nil, f.inUse(kept))
		b.swapReads(nil, f)
	}
	b.s.frags = b.s.frags.set(f.ref, f)
}

// uninstall takes a frag out of the state.
func (b *builder) uninstall(ref string) *frag {
	old, ok := b.s.frags.get(ref)
	if !ok {
		return nil
	}
	b.done[ref] = struct{}{}
	b.swapDrawings(old.inUse(b.inUseKept(old.entry)), nil)
	b.swapReads(old, nil)
	b.s.frags = b.s.frags.del(ref)
	return old
}

// inUseKept is whether the drawings of an entry's instances are in the graph now.
func (b *builder) inUseKept(entry string) bool {
	return entry == "" || b.s.kept.at(entry)
}

func (b *builder) swapDrawings(before, after []*drawing) {
	keep := make(map[*drawing]struct{}, len(after))
	for _, d := range after {
		keep[d] = struct{}{}
	}
	drop := make(map[*drawing]struct{}, len(before))
	for _, d := range before {
		if _, ok := keep[d]; ok {
			delete(keep, d)
			continue
		}
		drop[d] = struct{}{}
	}
	for _, d := range before {
		if _, ok := drop[d]; ok {
			b.asm.remove(d)
		}
	}
	for _, d := range after {
		if _, ok := keep[d]; ok {
			b.asm.add(d)
		}
	}
}

func (b *builder) swapReads(before, after *frag) {
	tokens := func(f *frag) map[string]struct{} {
		out := map[string]struct{}{}
		if f == nil {
			return out
		}
		for _, d := range f.drawings() {
			for _, r := range d.reads {
				out[r.token] = struct{}{}
			}
		}
		return out
	}
	old, cur := tokens(before), tokens(after)
	ref := ""
	if before != nil {
		ref = before.ref
	} else if after != nil {
		ref = after.ref
	}
	for t := range old {
		if _, ok := cur[t]; ok {
			continue
		}
		set := b.s.deps.at(t).del(ref)
		if set.len() == 0 {
			b.s.deps = b.s.deps.del(t)
			continue
		}
		b.s.deps = b.s.deps.set(t, set)
	}
	for t := range cur {
		if _, ok := old[t]; ok {
			continue
		}
		b.s.deps = b.s.deps.set(t, b.s.deps.at(t).set(ref, struct{}{}))
	}
}

// staleOf lists the frags of one class this update must look at again, sorted.
func (b *builder) staleOf(class string) []string {
	var out []string
	for ref := range b.stale {
		if _, done := b.done[ref]; !done && strings.HasPrefix(ref, class) {
			out = append(out, ref)
		}
	}
	sort.Strings(out)
	return out
}

// drawFrag draws a frag of the given ref with fn, which draws into b.g, and seals what it drew.
// prev is the frag it replaces, whose pieces may be taken over.
func (b *builder) drawFrag(ref string, prev *frag, fn func(f *frag)) *frag {
	f := &frag{ref: ref}
	savedG, savedPrev, savedPieces := b.g, b.prev, b.pieces
	b.g, b.prev, b.pieces = newDrawing(), prev, nil
	fn(f)
	f.head = b.g.seal()
	f.pieces = b.pieces
	b.work.Drawn += f.head.size()
	b.g, b.prev, b.pieces = savedG, savedPrev, savedPieces
	return f
}

// drawPiece draws the part of a frag for one object: taken over from the frag it replaces when it
// drew the same key with the same signature and none of its reads changed, drawn by fn otherwise.
func (b *builder) drawPiece(key, sig string, fn func(p *piece)) {
	if b.prev != nil {
		for _, old := range b.prev.pieces {
			if old.key == key && old.sig == sig && !b.readsChanged(old.d) {
				b.pieces = append(b.pieces, old)
				return
			}
		}
	}
	p := &piece{key: key, sig: sig}
	saved := b.g
	b.g = newDrawing()
	fn(p)
	p.d = b.g.seal()
	b.work.Drawn += p.d.size()
	b.g = saved
	b.pieces = append(b.pieces, p)
}

// prevPiece is the piece of the frag being replaced with the given key.
func (b *builder) prevPiece(key string) *piece {
	if b.prev == nil {
		return nil
	}
	for _, p := range b.prev.pieces {
		if p.key == key {
			return p
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Phase 0: options and the tree.

// optionsChanged marks what depends on the options.
func (b *builder) optionsChanged(before, after Options) {
	if joined(before.SelfURLs) != joined(after.SelfURLs) {
		b.markDirty(tokSelf)
	}
	if targetsValue(before.Targets) != targetsValue(after.Targets) {
		b.markDirty(tokTargets)
	}
	if appliersValue(before.Appliers) == appliersValue(after.Appliers) {
		return
	}
	was := appliersByKey(before.Appliers)
	for key, named := range b.appliers {
		if appliersValue(was[key]) != appliersValue(named) {
			b.markDirty(tokApplier + key)
		}
	}
	for key := range was {
		if _, kept := b.appliers[key]; !kept {
			b.markDirty(tokApplier + key)
		}
	}
}

// applyTree writes the changes into the tree and marks what each changes. It returns the
// changed paths, sorted.
func (b *builder) applyTree(changes []FileChange) []string {
	var paths []string
	for _, c := range changes {
		p := filepathToSlash(c.Path)
		existed := b.s.files.has(p)
		if c.Removed {
			b.s.files = b.s.files.del(p)
		} else {
			c.Path = p
			before, next := b.s.files.at(p), entryOf(c, b.s.opts.Read)
			if before.retry && next.blob == before.blob {
				next.tries = before.tries + 1
				next.sum = fmt.Sprintf("%s\x00%d", next.sum, next.tries)
			}
			b.s.files = b.s.files.set(p, next)
		}
		paths = append(paths, p)
		b.markDirty(tokContent + p)
		appeared := existed == c.Removed
		if appeared {
			b.markDirty(tokExists + p)
		}
		for _, dir := range ancestorDirs(p) {
			b.markDirty(tokSubtree + dir)
			if appeared {
				b.markDirty(tokUnder + dir)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

// newRenderer is a renderer of the tree.
func (s *state) newRenderer(failed *failedReads) *manifestanalyzer.TreeRenderer {
	r := manifestanalyzer.NewTreeRenderer(nil, treeRenderOptions(s.opts.Read, failed))
	paths := s.files.keys()
	changes := make([]manifestanalyzer.FileChange, len(paths))
	for i, p := range paths {
		changes[i] = s.rendererChange(p)
	}
	r.Update(changes)
	return r
}

// ---------------------------------------------------------------------------------------------
// Phase 1: the documents of every changed file.

// updateFiles parses them, and lets go of the content of a large file that declares no object
// (maxIdleBytes): nothing but its bytes says what it is, so it is read once to know.
func (b *builder) updateFiles(changed []string) {
	for _, p := range changed {
		old, _ := b.s.frags.get(fragFile + p)
		entry, present := b.s.files.get(p)
		var next *frag
		if present && (holdsDocuments(p, entry.content) || entry.unread != nil) {
			next = b.fileFrag(p, entry, old)
		}
		b.replaceFile(p, old, next)
		if next != nil && len(next.docs) == 0 && entry.blob != "" && len(entry.content) > maxIdleBytes &&
			!isKustomizationFile(p) {
			entry.content, entry.onDemand = nil, true
			b.s.files = b.s.files.set(p, entry)
		}
	}
}

// replaceFile puts the documents a file holds now in place of the ones it held, and marks what
// changed: the document identities, each document's content, the references they can resolve.
func (b *builder) replaceFile(p string, old, next *frag) {
	if old == next {
		return
	}
	before, after := fragDocIDs(old), fragDocIDs(next)
	idsChanged := joined(before) != joined(after)
	if idsChanged {
		b.markDirty(tokFileDocs + p)
		for _, dir := range ancestorDirs(p) {
			b.markDirty(tokDocsUnder + dir)
		}
	}
	oldDocs, newDocs := docsByID(old), docsByID(next)
	for id, d := range oldDocs {
		if n, kept := newDocs[id]; kept && n.digest == d.digest {
			continue
		}
		b.dropObject(id, d.obj, true)
		b.markDirty(tokKind + d.obj.GetKind())
	}
	for _, id := range sortedKeys(newDocs) {
		d := newDocs[id]
		if o, kept := oldDocs[id]; kept && o.digest == d.digest {
			b.s.objects = b.s.objects.set(id, objRec{obj: d.obj, digest: d.digest})
			continue
		}
		b.putObject(id, d.obj, d.digest, true)
		b.markDirty(tokKind + d.obj.GetKind())
	}
	// The whole-file edges of the documents follow the documents (wholeFile): drop those of the
	// old ones while they are in the graph, and draw those of the new ones once they are.
	if idsChanged {
		b.asm.redoWholeFile(p, before, nil)
	}
	if next == nil {
		b.uninstall(fragFile + p)
		return
	}
	b.install(next)
	if idsChanged {
		b.asm.redoWholeFile(p, nil, after)
	}
}

func fragDocIDs(f *frag) []string {
	if f == nil {
		return nil
	}
	out := make([]string, len(f.docs))
	for i, d := range f.docs {
		out[i] = d.id
	}
	return out
}

func docsByID(f *frag) map[string]sourceDoc {
	out := map[string]sourceDoc{}
	if f == nil {
		return out
	}
	for _, d := range f.docs {
		out[d.id] = d
	}
	return out
}

// putObject records an object a reference can resolve to: a document, or what a build renders.
// Only the documents and the objects of render targets are named (lookups).
func (b *builder) putObject(id string, obj *unstructured.Unstructured, digest string, named bool) {
	b.s.objects = b.s.objects.set(id, objRec{obj: obj, digest: digest})
	b.markDirty(tokObject + id)
	b.markDirty(tokAppliesDir + id)
	if named {
		b.addNamed(id, obj)
	}
}

// dropObject forgets an object.
func (b *builder) dropObject(id string, obj *unstructured.Unstructured, named bool) {
	b.s.objects = b.s.objects.del(id)
	b.markDirty(tokObject + id)
	b.markDirty(tokAppliesDir + id)
	if named {
		b.dropNamed(id, obj)
	}
}

func namedKey(obj *unstructured.Unstructured) string { return obj.GetKind() + "/" + obj.GetName() }

func (b *builder) addNamed(id string, obj *unstructured.Unstructured) {
	key := namedKey(obj)
	ids := b.s.named.at(key)
	i := sort.SearchStrings(ids, id)
	if i < len(ids) && ids[i] == id {
		return
	}
	next := make([]string, 0, len(ids)+1)
	next = append(append(append(next, ids[:i]...), id), ids[i:]...)
	b.s.named = b.s.named.set(key, next)
	b.markDirty(tokNamed + key)
}

func (b *builder) dropNamed(id string, obj *unstructured.Unstructured) {
	key := namedKey(obj)
	ids := b.s.named.at(key)
	i := sort.SearchStrings(ids, id)
	if i == len(ids) || ids[i] != id {
		return
	}
	next := append(append([]string(nil), ids[:i]...), ids[i+1:]...)
	if len(next) == 0 {
		b.s.named = b.s.named.del(key)
	} else {
		b.s.named = b.s.named.set(key, next)
	}
	b.markDirty(tokNamed + key)
}

// ---------------------------------------------------------------------------------------------
// Phase 2: kustomization directories and what each kustomization names.

func (b *builder) updateBuilds(changed []string) {
	b.takeRenderer(changed)
	for _, dir := range b.refreshBuilds(changed) {
		if b.s.builds.has(dir) && !contains(b.done, fragDecl+dir) {
			b.replaceDecl(dir, b.declFrag(dir))
		}
	}
	for _, ref := range b.staleOf(fragDecl) {
		f := b.s.frags.at(ref)
		if b.isStale(f) {
			b.replaceDecl(strings.TrimPrefix(ref, fragDecl), b.declFrag(strings.TrimPrefix(ref, fragDecl)))
		} else {
			b.done[ref] = struct{}{}
		}
	}
}

// takeRenderer is the renderer of the tree after the update: the lineage's, patched with the
// changed files, when it renders the tree before; a new one otherwise.
func (b *builder) takeRenderer(changed []string) {
	slot := b.old.rend
	if slot == nil || slot.at != b.old {
		slot = &rendererSlot{failed: &failedReads{}}
		slot.r = b.s.newRenderer(slot.failed)
	} else {
		updates := make([]manifestanalyzer.FileChange, len(changed))
		for i, p := range changed {
			updates[i] = b.s.rendererChange(p)
		}
		slot.failed.take() // of a build asked for after the graph was drawn: nothing was drawn from it
		slot.r.ReadWith(treeRenderOptions(b.s.opts.Read, slot.failed).Read)
		slot.r.Update(updates)
	}
	slot.at = b.s
	b.s.rend = slot
	b.renderer = slot.r
}

// refreshBuilds takes over from the renderer which directories hold a kustomization, for the
// directories of the changed kustomization files, and returns those directories. A directory that
// stops being a build loses what its kustomization named.
func (b *builder) refreshBuilds(changed []string) []string {
	var dirs []string
	for _, p := range changed {
		if isKustomizationFile(p) {
			dirs = append(dirs, slashDir(p))
		}
	}
	for _, dir := range dirs {
		file, now := b.renderer.Build(dir)
		if b.s.builds.at(dir) == file {
			continue
		}
		if now {
			b.s.builds = b.s.builds.set(dir, file)
		} else {
			b.s.builds = b.s.builds.del(dir)
			b.replaceDecl(dir, nil)
		}
		b.markDirty(tokBuild + dir)
		for _, anc := range ancestorDirs(dir) {
			b.markDirty(tokBuildsUnder + anc)
		}
	}
	return dirs
}

// replaceDecl puts what a kustomization names now in place of what it named, and marks the files
// whose readers changed.
func (b *builder) replaceDecl(dir string, next *frag) {
	old := b.s.frags.at(fragDecl + dir)
	if old == nil && next == nil {
		return
	}
	var oldReads, newReads []buildRead
	var oldComps, newComps, oldCross, newCross []string
	if old != nil {
		oldReads, oldComps, oldCross = old.reads, old.comps, old.cross
	}
	if next != nil {
		newReads, newComps, newCross = next.reads, next.comps, next.cross
	}
	for _, r := range oldReads {
		b.dropRead(dir, r)
	}
	for _, r := range newReads {
		b.addRead(dir, r)
	}
	if joined(oldComps) != joined(newComps) {
		b.s.components = setList(b.s.components, dir, newComps)
		b.chainsDirty = true
	}
	if joined(oldCross) != joined(newCross) {
		b.chainsDirty = true
	}
	if next == nil {
		b.uninstall(fragDecl + dir)
	} else {
		b.install(next)
	}
	b.refreshCross(dir)
}

// addRead records that the build in dir names r.entry: a build (readers) or a file (fileReads).
func (b *builder) addRead(dir string, r buildRead) {
	rec := buildRead{entry: dir, field: r.field}
	if r.isBuild {
		b.s.readers = b.s.readers.set(r.entry, append(append([]buildRead(nil), b.s.readers.at(r.entry)...), rec))
		b.chainsDirty = true
		return
	}
	b.s.fileReads = b.s.fileReads.set(r.entry, sortedReads(append(append([]buildRead(nil),
		b.s.fileReads.at(r.entry)...), rec)))
	b.markDirty(tokFileReads + r.entry)
}

func (b *builder) dropRead(dir string, r buildRead) {
	rec := buildRead{entry: dir, field: r.field}
	m := &b.s.fileReads
	if r.isBuild {
		m = &b.s.readers
		b.chainsDirty = true
	} else {
		b.markDirty(tokFileReads + r.entry)
	}
	list := m.at(r.entry)
	for i, x := range list {
		if x == rec {
			rest := append(append([]buildRead(nil), list[:i]...), list[i+1:]...)
			if len(rest) == 0 {
				*m = m.del(r.entry)
			} else {
				*m = m.set(r.entry, rest)
			}
			return
		}
	}
}

// sortedReads orders a file's readers as New draws them: by build directory, then field order is
// kept.
func sortedReads(reads []buildRead) []buildRead {
	sort.SliceStable(reads, func(i, j int) bool { return reads[i].entry < reads[j].entry })
	return reads
}

func setList(m pmap[[]string], key string, list []string) pmap[[]string] {
	if len(list) == 0 {
		return m.del(key)
	}
	return m.set(key, list)
}

// refreshCross is the cross-object features of a build: its kustomization's, and the objects its
// render reports no origin for.
func (b *builder) refreshCross(dir string) {
	var out []string
	if f := b.s.frags.at(fragDecl + dir); f != nil {
		out = append(out, f.cross...)
	}
	if f := b.s.frags.at(fragRender + dir); f != nil {
		out = append(out, f.notes...)
	}
	if joined(b.s.cross.at(dir)) != joined(out) {
		b.s.cross = setList(b.s.cross, dir, out)
		b.chainsDirty = true
	}
}

// ---------------------------------------------------------------------------------------------
// Phase 3: render targets, and every build already in use.

func (b *builder) updateRenders() {
	lost, gained := setChanges(b.s.roots, b.renderer.RenderTargets())
	lostTargets, gainedTargets := b.targetBuildChanges()
	// A build a GitTarget starts using is counted before a root lets go of it, so a build that stops
	// being a root and stays a GitTarget's is not released and drawn again.
	for _, dir := range gainedTargets {
		b.s.targetBuilds = b.s.targetBuilds.set(dir, struct{}{})
		b.s.users = b.s.users.set(dir, b.s.users.at(dir)+1)
	}
	for _, dir := range lost {
		b.setRoot(dir, false)
	}
	for _, dir := range gained {
		b.setRoot(dir, true)
	}
	for _, dir := range lostTargets {
		b.s.targetBuilds = b.s.targetBuilds.del(dir)
		b.release(dir)
	}
	// A failed build reads tokAlways (readBuild): it is stale on every update.
	for _, ref := range b.staleOf(fragRender) {
		if f := b.s.frags.at(ref); f != nil && b.isStale(f) {
			b.replaceRender(f.spec, f)
		} else {
			b.done[ref] = struct{}{}
		}
	}
	for _, dir := range gained {
		b.ensureRender(renderSpec{dir: dir})
	}
	for _, dir := range gainedTargets {
		b.ensureRender(renderSpec{dir: dir})
	}
}

// targetBuildChanges are the builds the GitTargets of the options stop and start using, each
// sorted: every render target of a GitTarget's folder alone, as its writer builds the folder, so a
// folder a higher root includes has a build of its own in the graph.
func (b *builder) targetBuildChanges() ([]string, []string) {
	var want []string
	if !fault(faultTargetBuildsNotDrawn) {
		for _, t := range b.s.opts.Targets {
			want = append(want, b.renderer.RenderTargetsUnder(cleanPath(t.Path))...)
		}
	}
	return setChanges(b.s.targetBuilds, want)
}

// setChanges are the keys of have that want does not hold, and the entries of want that have does
// not hold, each sorted and once.
func setChanges(have pmap[struct{}], want []string) ([]string, []string) {
	wanted := make(map[string]struct{}, len(want))
	for _, k := range want {
		wanted[k] = struct{}{}
	}
	var lost, gained []string
	have.each(func(k string, _ struct{}) {
		if _, ok := wanted[k]; !ok {
			lost = append(lost, k)
		}
	})
	for k := range wanted {
		if !have.has(k) {
			gained = append(gained, k)
		}
	}
	sort.Strings(lost)
	sort.Strings(gained)
	return lost, gained
}

// setRoot changes whether a build is a render target: its objects become, or stop being, what a
// reference resolves to, and the files it reads are, or stop being, read by a render target.
func (b *builder) setRoot(dir string, root bool) {
	b.markDirty(tokRoot + dir)
	f := b.s.frags.at(fragRender + dir)
	if root {
		b.s.roots = b.s.roots.set(dir, struct{}{})
		b.s.users = b.s.users.set(dir, b.s.users.at(dir)+1)
		if f != nil {
			b.rootContributions(f, true)
		}
		return
	}
	b.s.roots = b.s.roots.del(dir)
	if f != nil {
		b.rootContributions(f, false)
	}
	b.release(dir)
}

// rootContributions adds or takes away what a render target contributes beyond its drawing: its
// objects to the references that can resolve to them, its reads to the files render targets read.
func (b *builder) rootContributions(f *frag, add bool) {
	for _, id := range f.ids {
		obj := b.s.objects.at(id).obj
		if obj == nil {
			continue
		}
		if add {
			b.addNamed(id, obj)
		} else {
			b.dropNamed(id, obj)
		}
	}
	for _, file := range f.res.reads.Files {
		list := b.s.recordedBy.at(file)
		if add {
			list = insertedString(list, f.spec.dir)
		} else {
			list = removedString(list, f.spec.dir)
		}
		b.s.recordedBy = setList(b.s.recordedBy, file, list)
		b.markDirty(tokRecordedBy + file)
	}
}

func insertedString(list []string, s string) []string {
	i := sort.SearchStrings(list, s)
	if i < len(list) && list[i] == s {
		return list
	}
	out := make([]string, 0, len(list)+1)
	return append(append(append(out, list[:i]...), s), list[i:]...)
}

func removedString(list []string, s string) []string {
	i := sort.SearchStrings(list, s)
	if i == len(list) || list[i] != s {
		return list
	}
	return append(append([]string(nil), list[:i]...), list[i+1:]...)
}

// ensureRender is the frag of a build, drawn if no frag of it is in use yet.
func (b *builder) ensureRender(spec renderSpec) *frag {
	if f := b.s.frags.at(fragRender + spec.key()); f != nil {
		return f
	}
	return b.replaceRender(spec, nil)
}

// replaceRender draws a build again in place of old, and marks what changed: the objects it
// renders, their content, and what its reads contribute.
func (b *builder) replaceRender(spec renderSpec, old *frag) *frag {
	saved := b.saveDrawing()
	next := b.renderFrag(spec, old)
	b.restoreDrawing(saved)
	root := !spec.withComponents() && b.s.roots.has(spec.dir)
	if old != nil && root {
		b.rootContributions(old, false)
	}
	b.swapRendered(old, next)
	if renderedValue(old) != renderedValue(next) {
		b.markDirty(tokRendered + spec.key())
	}
	b.install(next)
	if root {
		b.rootContributions(next, true)
	}
	if !spec.withComponents() {
		b.refreshCross(spec.dir)
	}
	return next
}

// swapRendered replaces the objects a build rendered with the ones it renders now, marking those
// that changed.
func (b *builder) swapRendered(old, next *frag) {
	oldIDs := map[string]struct{}{}
	if old != nil {
		for _, id := range old.ids {
			oldIDs[id] = struct{}{}
		}
	}
	newIDs := make(map[string]struct{}, len(next.ids))
	for _, id := range next.ids {
		newIDs[id] = struct{}{}
	}
	for id := range oldIDs {
		if _, ok := newIDs[id]; !ok {
			b.dropObject(id, b.s.objects.at(id).obj, false)
		}
	}
	for i, id := range next.ids {
		obj, digest := next.res.objects[i].Object, next.res.digests[i]
		if prev, ok := b.s.objects.get(id); ok && contains(oldIDs, id) && prev.digest == digest {
			b.s.objects = b.s.objects.set(id, objRec{obj: obj, digest: digest})
			continue
		}
		b.putObject(id, obj, digest, false)
	}
}

// release drops one user of a build; a build no render target or deployer uses goes.
func (b *builder) release(key string) {
	n := b.s.users.at(key) - 1
	if n > 0 {
		b.s.users = b.s.users.set(key, n)
		return
	}
	b.s.users = b.s.users.del(key)
	f := b.uninstall(fragRender + key)
	if f == nil {
		return
	}
	for _, id := range f.ids {
		b.dropObject(id, b.s.objects.at(id).obj, false)
	}
	b.markDirty(tokRendered + key)
	if !f.spec.withComponents() {
		b.refreshCross(f.spec.dir)
	}
}

// savedDrawing is the drawing in progress, put aside while another frag is drawn.
type savedDrawing struct {
	g      *drawing
	near   string
	cur    *instCtx
	prev   *frag
	pieces []*piece
}

func (b *builder) saveDrawing() savedDrawing {
	return savedDrawing{g: b.g, near: b.near, cur: b.cur, prev: b.prev, pieces: b.pieces}
}

func (b *builder) restoreDrawing(s savedDrawing) {
	b.g, b.near, b.cur, b.prev, b.pieces = s.g, s.near, s.cur, s.prev, s.pieces
}

// ---------------------------------------------------------------------------------------------
// Phase 5 and 6 helpers shared by the deployers: reads with their tokens.

// content is a file's bytes, read as an input: nil for a file that is not there or cannot be read.
func (b *builder) content(p string) []byte {
	if !b.dependsOn(p) {
		return nil
	}
	content, _ := b.bytesOf(p)
	return content
}

// dependsOn reports whether a file is there, with its content read as an input: for a piece that
// changes with the content, and does not need the bytes itself.
func (b *builder) dependsOn(p string) bool {
	e, ok := b.s.files.get(p)
	b.g.read(tokContent+p, e.sum)
	return ok
}

// bytesOf is a file's bytes, or why they cannot be read, which the caller draws as a gap. It records
// no input: the caller did. A read on demand that may succeed another time is noted for it
// (retryFailedReads).
func (b *builder) bytesOf(p string) ([]byte, error) {
	e := b.s.files.at(p)
	content, err := b.s.bytesOf(p, e)
	if err != nil && e.unread == nil && !manifestanalyzer.IsFileTooLarge(err) {
		b.s.rend.failed.note(p)
	}
	return content, err
}

// exists reports whether a file is there, read as an input.
func (b *builder) exists(p string) bool {
	ok := b.s.files.has(p)
	b.g.read(tokExists+p, boolValue(ok))
	return ok
}

// buildOf is the kustomization file of a directory, read as an input.
func (b *builder) buildOf(dir string) (string, bool) {
	file, ok := b.s.builds.get(dir)
	b.g.read(tokBuild+dir, file)
	return file, ok
}

// dirExists reports a directory holding a file, read as an input.
func (b *builder) dirExists(dir string) bool {
	if !fault(faultUnrecordedListing) {
		b.g.read(tokUnder+dir, "")
	}
	found := false
	b.s.files.each(func(p string, _ fileEntry) { found = found || under(p, dir) })
	return found
}

// pathsUnder lists the files under a directory, sorted, read as an input.
func (b *builder) pathsUnder(dir string) []string {
	if !fault(faultUnrecordedListing) {
		b.g.read(tokUnder+dir, "")
	}
	var out []string
	b.s.files.each(func(p string, _ fileEntry) {
		if under(p, dir) {
			out = append(out, p)
		}
	})
	sort.Strings(out)
	return out
}

// filesUnder lists the files under a directory, sorted, with the content of each read as an input: the
// caller takes the bytes of the ones it needs (bytesOf).
func (b *builder) filesUnder(dir string) []string {
	b.g.read(tokSubtree+dir, "")
	var out []string
	b.s.files.each(func(p string, _ fileEntry) {
		if under(p, dir) {
			out = append(out, p)
		}
	})
	sort.Strings(out)
	return out
}

// fileDocsOf lists the document nodes of a file, read as an input.
func (b *builder) fileDocsOf(p string) []string {
	ids := b.s.fileDocs(p)
	b.g.read(tokFileDocs+p, joined(ids))
	return ids
}

// docsOfFile is the documents of a file, read as an input.
func (b *builder) docsOfFile(p string) []sourceDoc {
	f := b.s.frags.at(fragFile + p)
	b.g.read(tokFileDocs+p, joined(fragDocIDs(f)))
	if f == nil {
		return nil
	}
	return f.docs
}

// docsUnder lists the documents of every file under a directory, in path order, read as an input.
// The content of each is read on its own (object).
func (b *builder) docsUnder(dir string) []sourceDoc {
	b.g.read(tokDocsUnder+dir, "")
	var files []string
	b.s.frags.each(func(ref string, _ *frag) {
		if p, ok := strings.CutPrefix(ref, fragFile); ok && under(p, dir) {
			files = append(files, p)
		}
	})
	sort.Strings(files)
	var out []sourceDoc
	for _, p := range files {
		out = append(out, b.s.frags.at(fragFile+p).docs...)
	}
	return out
}

// docsOfKind lists every document of a kind, in path order, read as an input.
func (b *builder) docsOfKind(kind string) []sourceDoc {
	b.g.read(tokKind+kind, "")
	var files []string
	b.s.frags.each(func(ref string, f *frag) {
		p, ok := strings.CutPrefix(ref, fragFile)
		if !ok {
			return
		}
		for _, d := range f.docs {
			if d.obj.GetKind() == kind {
				files = append(files, p)
				return
			}
		}
	})
	sort.Strings(files)
	var out []sourceDoc
	for _, p := range files {
		for _, d := range b.s.frags.at(fragFile + p).docs {
			if d.obj.GetKind() == kind {
				out = append(out, d)
			}
		}
	}
	return out
}

// object is a document or rendered object, read as an input.
func (b *builder) object(id string) *unstructured.Unstructured {
	o, ok := b.s.objects.get(id)
	if ok {
		b.g.read(tokObject+id, "1"+o.digest)
	} else {
		b.g.read(tokObject+id, "")
	}
	return o.obj
}

// digestOf is the content digest of a document or rendered object, without reading it as an input:
// the caller has read the object already.
func (b *builder) digestOf(id string) (string, bool) {
	o, ok := b.s.objects.get(id)
	return o.digest, ok && o.digest != ""
}

// lookup lists the documents and render-target objects of a kind and name, read as an input.
func (b *builder) lookup(kind, name string) []string {
	key := kind + "/" + name
	ids := b.s.named.at(key)
	if len(ids) > 0 || !fault(faultUnrecordedLookup) {
		b.g.read(tokNamed+key, joined(ids))
	}
	return ids
}

// isChart reports a local chart directory, read as an input.
func (b *builder) isChart(dir string) bool {
	return b.exists(path.Join(dir, "Chart.yaml"))
}

// isSelf reports whether a Git URL addresses this tree, read as an input.
func (b *builder) isSelf(url string) bool {
	b.g.read(tokSelf, joined(b.s.opts.SelfURLs))
	for _, s := range b.s.opts.SelfURLs {
		if strings.TrimSuffix(url, ".git") == strings.TrimSuffix(s, ".git") {
			return true
		}
	}
	return false
}

// fileReadsOf lists the builds whose kustomization names a file, read as an input.
func (b *builder) fileReadsOf(p string) []buildRead {
	reads := b.s.fileReads.at(p)
	b.g.read(tokFileReads+p, readsValue(reads))
	return reads
}

// recordedByOf lists the render targets kustomize recorded reading a file, read as an input.
func (b *builder) recordedByOf(p string) []string {
	dirs := b.s.recordedBy.at(p)
	b.g.read(tokRecordedBy+p, joined(dirs))
	return dirs
}

// buildsUnder lists the kustomization directories under dir, sorted, read as an input.
func (b *builder) buildsUnder(dir string) []string {
	b.g.read(tokBuildsUnder+dir, "")
	var out []string
	b.s.builds.each(func(k string, _ string) {
		if k != dir && under(k, dir) {
			out = append(out, k)
		}
	})
	sort.Strings(out)
	return out
}

// allDirs lists every directory of the tree, sorted, read as an input.
func (b *builder) allDirs() []string {
	b.g.read(tokUnder+".", "")
	set := map[string]struct{}{}
	b.s.files.each(func(p string, _ fileEntry) {
		for dir := slashDir(p); dir != "." && dir != ""; dir = slashDir(dir) {
			set[dir] = struct{}{}
		}
	})
	return sortedKeys(set)
}

// fmtOrder is the order of a document entry: the documents of a tree in path order, then in file
// order, before every render target (keptEntries).
func fmtOrder(file string, index int) string {
	return fmt.Sprintf("0\x00%s\x00%08d", file, index)
}
