// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"path"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------------------------
// Phase 4: deployers.

func (b *builder) updateDeployers(changed []string) {
	b.updateCharts(changed)
	b.updateDocDeployers(changed)
	b.updateTargets()
	b.updateEntries(changed)
	b.updateInstances()
	b.updateObserved()
	b.updateKept()
}

// redrawStale draws again every stale frag of a class with draw, and leaves the others as they are.
func (b *builder) redrawStale(class string, draw func(key string, old *frag)) {
	for _, ref := range b.staleOf(class) {
		f := b.s.frags.at(ref)
		if f == nil {
			continue
		}
		if b.isStale(f) {
			draw(strings.TrimPrefix(ref, class), f)
			continue
		}
		b.done[ref] = struct{}{}
	}
}

// updateCharts draws every local chart: a directory holding a Chart.yaml.
func (b *builder) updateCharts(changed []string) {
	draw := func(dir string, old *frag) {
		b.install(b.drawFrag(fragChart+dir, old, func(*frag) { b.chart(dir) }))
	}
	for _, p := range changed {
		if path.Base(p) != "Chart.yaml" {
			continue
		}
		dir := slashDir(p)
		if b.s.files.has(p) {
			draw(dir, b.s.frags.at(fragChart+dir))
		} else {
			b.uninstall(fragChart + dir)
		}
	}
	b.redrawStale(fragChart, draw)
}

// updateDocDeployers draws every document that describes what it reads and writes: sources, image
// automation, input providers, materialised Secrets.
func (b *builder) updateDocDeployers(changed []string) {
	draw := func(id string, old *frag) {
		f := b.s.frags.at(fragFile + docFile(id))
		var doc *sourceDoc
		if f != nil {
			for i := range f.docs {
				if f.docs[i].id == id {
					doc = &f.docs[i]
				}
			}
		}
		if doc == nil || describesItself(doc.obj) == "" {
			b.uninstall(fragDocDep + id)
			return
		}
		b.install(b.drawFrag(fragDocDep+id, old, func(*frag) { b.documentDeployer(*doc) }))
	}
	for _, id := range b.docsComeOrGone(changed) {
		draw(id, b.s.frags.at(fragDocDep+id))
	}
	b.redrawStale(fragDocDep, draw)
}

// docsComeOrGone lists the documents of the changed files that appeared or went away, sorted. A
// document that stayed is drawn again only when an input it read changed.
func (b *builder) docsComeOrGone(changed []string) []string {
	var out []string
	for _, p := range changed {
		before := map[string]struct{}{}
		for _, id := range fragDocIDs(b.old.frags.at(fragFile + p)) {
			before[id] = struct{}{}
		}
		after := map[string]struct{}{}
		for _, id := range b.s.fileDocs(p) {
			after[id] = struct{}{}
			if _, ok := before[id]; !ok {
				out = append(out, id)
			}
		}
		for id := range before {
			if _, ok := after[id]; !ok {
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// docFile is the file of a document node.
func docFile(id string) string {
	file, _, _ := strings.Cut(strings.TrimPrefix(id, string(KindDocument)+":"), "#")
	return file
}

// updateTargets draws every GitTarget again when the targets changed, and a GitTarget whose
// kustomizations came or went otherwise.
func (b *builder) updateTargets() {
	if _, changed := b.dirty[tokTargets]; !changed {
		b.redrawStale(fragTarget, func(name string, old *frag) {
			for _, t := range b.s.opts.Targets {
				if t.Name == name {
					b.install(b.drawFrag(fragTarget+t.Name, old, func(*frag) { b.target(t) }))
				}
			}
		})
		return
	}
	for _, t := range b.old.opts.Targets {
		b.uninstall(fragTarget + t.Name)
	}
	for _, t := range b.s.opts.Targets {
		b.install(b.drawFrag(fragTarget+t.Name, nil, func(*frag) { b.target(t) }))
	}
}

// updateEntries draws every entry: each deployer document, which is one when no build reads it,
// and each render target, whose deployers are.
func (b *builder) updateEntries(changed []string) {
	for _, id := range b.docsComeOrGone(changed) {
		key := strings.TrimPrefix(id, string(KindDocument)+":")
		if !contains(b.done, fragEntry+key) {
			b.drawDocEntry(key, b.s.frags.at(fragEntry+key))
		}
	}
	for _, dir := range b.rootsChanged() {
		key := string(KindBuild) + ":" + dir
		if !contains(b.done, fragEntry+key) {
			b.drawRootEntry(dir, b.s.frags.at(fragEntry+key))
		}
	}
	b.redrawStale(fragEntry, func(key string, old *frag) {
		if dir, ok := strings.CutPrefix(key, string(KindBuild)+":"); ok {
			b.drawRootEntry(dir, old)
			return
		}
		b.drawDocEntry(key, old)
	})
}

// drawDocEntry draws the entry of a deployer document, or takes it away when the document is gone.
func (b *builder) drawDocEntry(key string, old *frag) {
	id := string(KindDocument) + ":" + key
	f := b.s.frags.at(fragFile + docFile(id))
	index := -1
	if f != nil {
		for i, d := range f.docs {
			if d.id == id && deployerKind(d.obj) != "" {
				index = i
			}
		}
	}
	if index < 0 {
		b.replaceEntry(key, nil)
		return
	}
	doc := f.docs[index]
	b.replaceEntry(key, b.drawFrag(fragEntry+key, old, func(e *frag) { b.docEntry(e, key, doc, index) }))
}

// drawRootEntry draws the entry of a render target, or takes it away when it is no longer one.
func (b *builder) drawRootEntry(dir string, old *frag) {
	key := string(KindBuild) + ":" + dir
	if !b.s.roots.has(dir) {
		b.replaceEntry(key, nil)
		return
	}
	b.replaceEntry(key, b.drawFrag(fragEntry+key, old, func(e *frag) { b.rootEntry(e, dir) }))
}

// rootsChanged lists the builds whose status as a render target changed, sorted.
func (b *builder) rootsChanged() []string {
	var out []string
	for token := range b.dirty {
		if dir, ok := strings.CutPrefix(token, tokRoot); ok {
			out = append(out, dir)
		}
	}
	sort.Strings(out)
	return out
}

// replaceEntry puts an entry in place of the one it replaces, and starts or stops the deployer
// instances it runs.
func (b *builder) replaceEntry(key string, next *frag) {
	old := b.s.frags.at(fragEntry + key)
	b.entriesChanged = true
	var before, after []instance
	if old != nil {
		before = old.insts
	}
	if next != nil {
		after = next.insts
		b.install(next)
	} else {
		b.uninstall(fragEntry + key)
	}
	b.respawn(before, after)
}

// respawn starts the instances in after that are new or changed, and stops the ones gone.
func (b *builder) respawn(before, after []instance) {
	kept := map[string]struct{}{}
	for _, in := range after {
		kept[in.chain] = struct{}{}
		b.spawn(in)
	}
	for _, in := range before {
		if _, ok := kept[in.chain]; !ok {
			b.unspawn(in.chain)
		}
	}
}

// spawn records an instance its parent starts. A new or changed one is drawn (updateInstances).
func (b *builder) spawn(in instance) {
	if old, ok := b.s.spawns.get(in.chain); ok && old.sig == in.sig {
		return
	}
	b.s.spawns = b.s.spawns.set(in.chain, in)
	b.markDirty(tokSpawn + in.chain)
	b.pending[in.chain] = in.depth
}

// unspawn stops an instance, and every instance it starts.
func (b *builder) unspawn(chain string) {
	if !b.s.spawns.has(chain) {
		return
	}
	b.s.spawns = b.s.spawns.del(chain)
	b.markDirty(tokSpawn + chain)
	delete(b.pending, chain)
	if f := b.s.frags.at(fragInst + chain); f != nil {
		b.retire(f, nil)
		b.uninstall(fragInst + chain)
		for _, in := range spawnsOf(f) {
			b.unspawn(in.chain)
		}
	}
}

// spawnsOf lists the instances a frag starts.
func spawnsOf(f *frag) []instance {
	if f == nil {
		return nil
	}
	var out []instance
	for _, p := range f.pieces {
		if p.spawn != nil {
			out = append(out, *p.spawn)
		}
	}
	return out
}

// updateInstances draws every deployer instance that is new, changed or stale, parents before
// children: a parent's drawing decides how each child runs.
func (b *builder) updateInstances() {
	for _, ref := range b.staleOf(fragInst) {
		chain := strings.TrimPrefix(ref, fragInst)
		if f := b.s.frags.at(ref); f != nil && b.isStale(f) {
			b.pending[chain] = f.in.depth
		} else {
			b.done[ref] = struct{}{}
		}
	}
	for len(b.pending) > 0 {
		next, depth := "", -1
		for chain, d := range b.pending {
			if depth < 0 || d < depth || (d == depth && chain < next) {
				next, depth = chain, d
			}
		}
		delete(b.pending, next)
		in, alive := b.s.spawns.get(next)
		if !alive {
			continue
		}
		b.drawInstance(in)
	}
}

// drawInstance draws one deployer instance in place of the frag it replaces.
func (b *builder) drawInstance(in instance) {
	ref := fragInst + in.chain
	old := b.s.frags.at(ref)
	saved := b.saveDrawing()
	f := b.drawFrag(ref, old, func(f *frag) {
		f.in, f.entry = &in, in.entry
		f.base = newDrawing()
		b.cur = &instCtx{f: f, in: in, sets: map[string]string{}}
		b.g.read(tokSpawn+in.chain, in.sig)
		if !carriesItsObject(in.decl) {
			in.obj = b.object(in.decl)
			b.cur.in = in
		}
		if in.obj != nil {
			b.coversObserved(in)
			b.run(in)
		}
	})
	f.base.seal()
	b.work.Drawn += f.base.size()
	b.restoreDrawing(saved)
	b.retire(old, f)
	b.install(f)
	b.respawn(spawnsOf(old), spawnsOf(f))
}

// retire moves what an instance contributes beyond its drawing from old to next: the builds it
// applies, which keep them in use, the builds and documents it covers, the override files it
// reads.
func (b *builder) retire(old, next *frag) {
	b.countDeclared(old, next)
	var before, after *frag
	before, after = old, next
	reqs := func(f *frag) []string {
		if f == nil {
			return nil
		}
		return f.requests
	}
	for _, key := range reqs(after) {
		b.s.users = b.s.users.set(key, b.s.users.at(key)+1)
	}
	for _, key := range reqs(before) {
		b.release(key)
	}
	if before != nil && after != nil && coversSig(before.covers) == coversSig(after.covers) {
		before, after = &frag{matched: before.matched}, &frag{matched: after.matched}
	}
	if before != nil {
		for _, c := range before.covers {
			b.dropCover(c)
		}
		for _, p := range before.matched {
			b.setMatched(p, -1)
		}
	}
	if after != nil {
		for _, c := range after.covers {
			b.addCover(c)
		}
		for _, p := range after.matched {
			b.setMatched(p, 1)
		}
	}
}

// coversSig is what an instance covers, as one comparable value.
func coversSig(covers []coverRec) string {
	out := make([]string, len(covers))
	for i, c := range covers {
		out[i] = c.key + "\x01" + c.entry + "\x01" + c.chain + "\x01" + joined(c.by)
	}
	return joined(out)
}

// coverKey is the key under which a deployer applying an entry is recorded: the build of a render
// target, a document, or the observed applier an entry is drawn from.
func (b *builder) coverKey(entryKey string) string {
	if strings.HasPrefix(entryKey, string(KindBuild)+":") {
		return entryKey
	}
	if f := b.s.frags.at(fragEntry + entryKey); f != nil && len(f.insts) > 0 && isObserved(f.insts[0].decl) {
		return f.insts[0].decl
	}
	return string(KindDocument) + ":" + entryKey
}

func (b *builder) addCover(c coverRec) {
	b.entriesChanged = true
	b.s.covers = b.s.covers.set(c.key, append(append([]coverRec(nil), b.s.covers.at(c.key)...), c))
}

func (b *builder) dropCover(c coverRec) {
	b.entriesChanged = true
	list := b.s.covers.at(c.key)
	for i, x := range list {
		if x.chain == c.chain && joined(x.by) == joined(c.by) {
			rest := append(append([]coverRec(nil), list[:i]...), list[i+1:]...)
			if len(rest) == 0 {
				b.s.covers = b.s.covers.del(c.key)
			} else {
				b.s.covers = b.s.covers.set(c.key, rest)
			}
			return
		}
	}
}

func (b *builder) setMatched(p string, delta int) {
	n := b.s.matched.at(p) + delta
	if n <= 0 {
		b.s.matched = b.s.matched.del(p)
	} else {
		b.s.matched = b.s.matched.set(p, n)
	}
	b.markDirty(tokMatched + p)
}

// updateKept decides which entries are applied by hand, and puts the instances of each entry in
// the graph or takes them out when that changed.
func (b *builder) updateKept() {
	if !b.entriesChanged {
		return
	}
	var entries []*frag
	b.s.frags.each(func(ref string, f *frag) {
		if strings.HasPrefix(ref, fragEntry) && len(f.insts) > 0 {
			entries = append(entries, f)
		}
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].order < entries[j].order })
	kept := b.keptEntries(entries)
	var flipped []string
	for _, e := range entries {
		key := strings.TrimPrefix(e.ref, fragEntry)
		if b.s.kept.at(key) != kept[key] {
			flipped = append(flipped, key)
		}
	}
	var gone []string
	b.s.kept.each(func(key string, _ bool) {
		if _, ok := kept[key]; !ok {
			gone = append(gone, key)
		}
	})
	b.flipKept(flipped, kept)
	for _, key := range gone {
		b.s.kept = b.s.kept.del(key)
	}
	for key, k := range kept {
		if b.s.kept.at(key) != k || !b.s.kept.has(key) {
			b.s.kept = b.s.kept.set(key, k)
		}
	}
}

// flipKept puts the instances of each flipped entry in the graph, or takes them out.
func (b *builder) flipKept(flipped []string, kept map[string]bool) {
	if len(flipped) == 0 {
		return
	}
	flip := map[string]struct{}{}
	for _, key := range flipped {
		flip[key] = struct{}{}
	}
	var insts []*frag
	b.s.frags.each(func(ref string, f *frag) {
		if _, ok := flip[f.entry]; ok && strings.HasPrefix(ref, fragInst) {
			insts = append(insts, f)
		}
	})
	for _, f := range insts {
		now := kept[f.entry]
		b.swapDrawings(f.inUse(!now), f.inUse(now))
	}
}

// keptEntries decides which entries are applied by hand: every entry except one that another
// kept entry's deployers apply. Two entries that apply each other are both kept. entries are in
// the order New finds them: documents, then render targets, then observed appliers.
//
// It decides from the top down: an entry is dropped once one that applies it is kept for sure, and kept
// once every one that applies it is dropped. Two versions of one deployer, as its cluster runs it and as
// the tree declares it, can start different children, so a dropped entry's children are not all the
// children of the entry that replaced it. In a longer ring of entries nothing is sure: its first is kept,
// and the rest follow from that, so no entry is dropped that no kept one applies.
func (b *builder) keptEntries(entries []*frag) map[string]bool {
	open := make([]string, len(entries))
	for i, e := range entries {
		open[i] = strings.TrimPrefix(e.ref, fragEntry)
	}
	above := b.appliedByEntries(open)
	kept := make(map[string]bool, len(entries))
	for len(open) > 0 {
		var left []string
		for _, t := range open {
			if keep, sure := keptUnder(above[t], kept); sure {
				kept[t] = keep
			} else {
				left = append(left, t)
			}
		}
		if len(left) == len(open) {
			kept[left[0]], left = true, left[1:]
		}
		open = left
	}
	return kept
}

// keptUnder is whether an entry the entries of above apply is kept, and whether that is sure yet from the
// ones decided in kept.
func keptUnder(above []string, kept map[string]bool) (bool, bool) {
	sure := true
	for _, other := range above {
		keep, decided := kept[other]
		if keep {
			return false, true
		}
		sure = sure && decided
	}
	return true, sure
}

// appliedByEntries is, by entry, the other entries whose deployers apply it and that it does not apply
// in turn.
func (b *builder) appliedByEntries(keys []string) map[string][]string {
	by := make(map[string]map[string]struct{}, len(keys))
	for _, t := range keys {
		by[t] = map[string]struct{}{}
		for _, c := range b.s.covers.at(b.coverKey(t)) {
			by[t][c.entry] = struct{}{}
		}
	}
	out := make(map[string][]string, len(keys))
	for _, t := range keys {
		for other := range by[t] {
			_, mutual := by[other][t]
			if _, entry := by[other]; entry && other != t && !mutual {
				out[t] = append(out[t], other)
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------------------------
// Phase 5 and 6: what is derived from the rest.

func (b *builder) updateDerived(changed []string) {
	b.updateChains()
	b.updateRoutes(changed)
	b.updatePromotions()
	b.updateOverrides(changed)
	b.updateUnconsumed(changed)
	b.updateChartGaps(changed)
}

// updateChains computes crossObjectChain again for every build when what it reads changed.
func (b *builder) updateChains() {
	if !b.chainsDirty {
		return
	}
	seen := map[string]struct{}{}
	b.s.builds.each(func(dir string, _ string) {
		seen[dir] = struct{}{}
		v := b.chainValue(dir)
		if b.s.chains.at(dir) != v {
			b.s.chains = b.s.chains.set(dir, v)
			b.markDirty(tokChain + dir)
		}
	})
	var gone []string
	b.s.chains.each(func(dir string, _ string) {
		if _, ok := seen[dir]; !ok {
			gone = append(gone, dir)
		}
	})
	for _, dir := range gone {
		b.s.chains = b.s.chains.del(dir)
		b.markDirty(tokChain + dir)
	}
}

// updateRoutes draws the routing of every file of documents (routeFile).
func (b *builder) updateRoutes(changed []string) {
	draw := func(p string, old *frag) {
		if !b.s.frags.has(fragFile + p) {
			b.uninstall(fragRoute + p)
			return
		}
		b.install(b.drawFrag(fragRoute+p, old, func(*frag) { b.routeFile(p) }))
	}
	for _, p := range changed {
		draw(p, b.s.frags.at(fragRoute+p))
	}
	b.redrawStale(fragRoute, draw)
}

// updatePromotions draws, for every entry that is not kept, what keeps it from being one.
func (b *builder) updatePromotions() {
	if !b.entriesChanged {
		return
	}
	live := map[string]struct{}{}
	b.s.frags.each(func(ref string, f *frag) {
		key, ok := strings.CutPrefix(ref, fragEntry)
		if !ok || len(f.insts) == 0 || b.s.kept.at(key) {
			return
		}
		live[key] = struct{}{}
	})
	var gone []string
	b.s.frags.each(func(ref string, _ *frag) {
		if key, ok := strings.CutPrefix(ref, fragPromotion); ok {
			if _, still := live[key]; !still {
				gone = append(gone, key)
			}
		}
	})
	for _, key := range gone {
		b.uninstall(fragPromotion + key)
	}
	for _, key := range sortedKeys(live) {
		b.drawPromotion(key)
	}
}

// updateOverrides records a gap at every .argocd-source file no Application reads.
func (b *builder) updateOverrides(changed []string) {
	draw := func(p string, old *frag) {
		if !b.s.files.has(p) || !strings.HasPrefix(path.Base(p), ".argocd-source") {
			b.uninstall(fragOverride + p)
			return
		}
		b.install(b.drawFrag(fragOverride+p, old, func(*frag) { b.overrideGap(p) }))
	}
	for _, p := range changed {
		draw(p, b.s.frags.at(fragOverride+p))
	}
	b.redrawStale(fragOverride, draw)
}

// updateUnconsumed records a gap at every file of documents nothing is known to read.
func (b *builder) updateUnconsumed(changed []string) {
	draw := func(p string, old *frag) {
		if !b.s.frags.has(fragFile + p) {
			b.uninstall(fragUnconsumed + p)
			return
		}
		b.install(b.drawDerived(fragUnconsumed+p, old, func() string { return b.unconsumedSig(p) },
			func() { b.unconsumed(p) }))
	}
	for _, p := range changed {
		draw(p, b.s.frags.at(fragUnconsumed+p))
	}
	b.redrawStale(fragUnconsumed, draw)
}

// updateChartGaps records a gap at every chart no deployer renders.
func (b *builder) updateChartGaps(changed []string) {
	draw := func(dir string, old *frag) {
		if !b.s.frags.has(fragChart + dir) {
			b.uninstall(fragChartGap + dir)
			return
		}
		b.install(b.drawDerived(fragChartGap+dir, old, func() string { return b.chartGapSig(dir) },
			func() { b.chartGap(dir) }))
	}
	for _, p := range changed {
		if path.Base(p) == "Chart.yaml" {
			draw(slashDir(p), b.s.frags.at(fragChartGap+slashDir(p)))
		}
	}
	b.redrawStale(fragChartGap, draw)
}

// drawDerived draws a frag whose drawing follows from a signature: the old one is taken over
// when the signature and what it read are the same.
func (b *builder) drawDerived(ref string, old *frag, sig func() string, draw func()) *frag {
	saved := b.saveDrawing()
	probe := newDrawing()
	b.g = probe
	s := sig()
	b.restoreDrawing(saved)
	reads := probe.seal().reads
	if old != nil && old.sig == s {
		if sameReads(old.head.reads, reads) {
			return old
		}
		next := *old
		next.head = &drawing{
			nodes: old.head.nodes, edges: old.head.edges, gaps: old.head.gaps,
			content: old.head.content, reads: reads,
		}
		return &next
	}
	f := b.drawFrag(ref, old, func(*frag) {
		sig()
		draw()
	})
	f.sig = s
	return f
}

func sameReads(a, b []tokenRead) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
