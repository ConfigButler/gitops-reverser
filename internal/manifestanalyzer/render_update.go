// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"crypto/sha256"
	"path"
	"sort"

	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// FileChange is one file a commit changed: its content after the commit, or its removal.
type FileChange struct {
	// Path is the file's slash path, relative to the tree root.
	Path string
	// Content is the file's content after the change; unused when Removed or when Blob is set.
	Content []byte
	// Blob, when set, names the content without giving it: the renderer reads it through
	// TreeRenderOptions.Read when a build opens the file. A kustomization file that names one could
	// not be read: what it declares is not known, so it is parsed as one that declares nothing, and
	// every build that reads it fails.
	Blob string
	// Removed says the commit deleted the file.
	Removed bool
}

// Update makes the renderer render the tree after changes. It keeps what it parsed and prepared
// for every file the changes leave alone: the kustomizations, the dye of each, and the
// filesystems a build runs over, which it patches in place. A renderer built by NewTreeRenderer
// over the tree after the changes renders the same.
//
// The renderer is not for concurrent use, and Update changes it: a caller that needs the tree
// before as well builds a renderer of its own.
func (r *TreeRenderer) Update(changes []FileChange) {
	if len(changes) == 0 {
		return
	}
	r.sorted = nil
	touched := map[string]struct{}{}
	for _, c := range changes {
		p := filepathToSlash(c.Path)
		touched[p] = struct{}{}
		delete(r.onDemand, p)
		if c.Removed {
			delete(r.content, p)
			if isKustomizationFile(p) {
				r.kustFiles = removedPath(r.kustFiles, p)
			}
			continue
		}
		if _, had := r.content[p]; !had && isKustomizationFile(p) {
			r.kustFiles = insertedPath(r.kustFiles, p)
		}
		if c.Blob != "" {
			r.onDemand[p] = c.Blob
			if !isKustomizationFile(p) {
				delete(r.content, p)
				continue
			}
		}
		r.content[p] = c.Content
	}
	kustChanged := r.reparse(touched)
	if kustChanged {
		r.targets, r.targetsUnder = nil, nil
		r.replanDye()
	}
	if r.plain != nil {
		r.plain.update(touched, r, nil)
	}
	if r.dyed != nil {
		for p := range r.dyeChanged {
			touched[p] = struct{}{}
		}
		r.dyed.update(touched, r, r.dye.replace)
	}
	r.dyeChanged = nil
	r.noNames, r.dyedNoNames = nil, nil
}

// reparse parses again the kustomizations the touched files change: their own, and any that reads
// a touched file as a patch, whose refusal depends on it. It reports whether any changed.
func (r *TreeRenderer) reparse(touched map[string]struct{}) bool {
	dirs := map[string]struct{}{}
	for p := range touched {
		if isKustomizationFile(p) {
			dirs[slashDir(p)] = struct{}{}
		}
		for dir := range r.patchReaders[p] {
			dirs[dir] = struct{}{}
		}
	}
	for dir := range dirs {
		r.parseDir(dir)
	}
	return len(dirs) > 0
}

// parseDir parses the kustomization of one directory again: the last kustomization file of it in
// path order, as parseKustomizations takes it.
func (r *TreeRenderer) parseDir(dir string) {
	if old, ok := r.parsed[dir]; ok {
		for _, p := range old.patchInputs {
			delete(r.patchReaders[p], dir)
			if len(r.patchReaders[p]) == 0 {
				delete(r.patchReaders, p)
			}
		}
	}
	delete(r.parsed, dir)
	delete(r.kusts, dir)
	var file string
	for _, name := range []string{"kustomization.yaml", "kustomization.yml"} {
		p := path.Join(dir, name)
		if dir == "." {
			p = name
		}
		if _, ok := r.content[p]; ok {
			file = p
		}
	}
	if file == "" {
		return
	}
	content := r.content[file]
	doc, _ := parseKustomization(content, file, r.file)
	var head struct {
		Kind string `json:"kind"`
	}
	doc.component = yaml.Unmarshal(content, &head) == nil && head.Kind == "Component"
	r.parsed[dir] = doc
	for _, p := range doc.patchInputs {
		if r.patchReaders[p] == nil {
			r.patchReaders[p] = map[string]struct{}{}
		}
		r.patchReaders[p][dir] = struct{}{}
	}
	if r.opts.NotABuild == nil || !r.opts.NotABuild(file, content) {
		r.kusts[dir] = doc
	}
}

// dyedFile is one kustomization's dye: taken over while its content, the nonce it starts from and
// whether names are dyed stay the same.
type dyedFile struct {
	sum       [sha256.Size]byte
	start     int
	namesDyed bool
	// content is the dyed kustomization, nil when nothing in it is dyed.
	content []byte
	minted  int
	byNonce map[string]dyeMark
	byCount map[int64]dyeMark
	images  []ImageOverride
}

// replanDye makes the dye plan again from each kustomization's own dye, which it takes over when
// the kustomization, its first nonce and the names rule are as they were (planDye). It notes the
// files whose dyed content changed.
func (r *TreeRenderer) replanDye() {
	r.refreshDyeFiles()
	plan := &dyePlan{
		replace:        r.dye.replace,
		byNonce:        map[string]dyeMark{},
		byReplicaCount: map[int64]dyeMark{},
		// Names are always dyed in this plan; a build whose entries form a rename chain is attributed
		// with namesUndyed instead (attributed).
		namesDyed: true,
	}
	if r.dyeChanged == nil {
		r.dyeChanged = map[string]struct{}{}
	}
	next := 0
	for _, p := range r.kustFiles {
		f := r.dyeFiles[p]
		if f.start != next || f.namesDyed != plan.namesDyed {
			f.dye(p, r.content[p], next, plan.namesDyed)
		}
		next += f.minted
		for nonce, mark := range f.byNonce {
			plan.byNonce[nonce] = mark
		}
		for count, mark := range f.byCount {
			plan.byReplicaCount[count] = mark
		}
		r.setDyed(plan.replace, p, f.content)
	}
	for p := range plan.replace {
		if _, ok := r.dyeFiles[p]; !ok {
			r.setDyed(plan.replace, p, nil)
		}
	}
	r.dye = plan
}

// refreshDyeFiles keeps a dye per kustomization file, new for a file whose content changed, with
// the file's images: entries.
func (r *TreeRenderer) refreshDyeFiles() {
	held := make(map[string]struct{}, len(r.kustFiles))
	for _, p := range r.kustFiles {
		held[p] = struct{}{}
		sum := sha256.Sum256(r.content[p])
		cached, ok := r.dyeFiles[p]
		if !ok || cached.sum != sum {
			cached = &dyedFile{sum: sum, start: -1, images: fileImageOverrides(p, r.content[p])}
			r.dyeFiles[p] = cached
		}
	}
	for p := range r.dyeFiles {
		if _, ok := held[p]; !ok {
			delete(r.dyeFiles, p)
		}
	}
}

// setDyed sets one file's dyed content in replace, nil for none, and notes it when it changed.
func (r *TreeRenderer) setDyed(replace map[string][]byte, p string, content []byte) {
	old, dyed := replace[p]
	switch {
	case content == nil && dyed:
		delete(replace, p)
	case content != nil && (!dyed || string(old) != string(content)):
		replace[p] = content
	default:
		return
	}
	r.dyeChanged[p] = struct{}{}
}

// dye mints the nonces of one kustomization from start, as planDye does.
func (f *dyedFile) dye(p string, content []byte, start int, namesDyed bool) {
	f.start, f.namesDyed = start, namesDyed
	f.content, f.minted = nil, 0
	part := &dyePlan{byNonce: map[string]dyeMark{}, byReplicaCount: map[int64]dyeMark{}, namesDyed: namesDyed}
	f.byNonce, f.byCount = part.byNonce, part.byReplicaCount
	var k kustypes.Kustomization
	if err := k.Unmarshal(content); err != nil {
		return
	}
	k.FixKustomization()
	next := start
	mint := func() int { next++; return next }
	dyed := part.dyeImages(&k, p, mint)
	dyed = part.dyeReplicas(&k, p, mint) || dyed
	f.minted = next - start
	if !dyed {
		return
	}
	if out, err := yaml.Marshal(&k); err == nil {
		f.content = out
	}
}

// fileImageOverrides is the images: entries of one kustomization (allImageOverrides).
func fileImageOverrides(p string, content []byte) []ImageOverride {
	var k kustypes.Kustomization
	if err := k.Unmarshal(content); err != nil {
		return nil
	}
	k.FixKustomization()
	entries, ok := imageOverrides(k.Images, p)
	if !ok {
		return nil
	}
	return entries
}

// update writes the touched files of r into a prepared tree, with replace layered over them, and
// takes away the ones the tree no longer holds, with any directory left empty. It takes away
// first: a file can take the place of a directory, as item does of item/cm.yaml, and the cleanup
// of the emptied directory would otherwise remove the file written there.
func (t *preparedTree) update(touched map[string]struct{}, r *TreeRenderer, replace map[string][]byte) {
	if t.err != nil {
		return
	}
	paths := sortedSet(touched)
	for _, p := range paths {
		_, held := r.content[p]
		if _, named := r.onDemand[p]; !held && !named {
			t.remove(p)
		}
	}
	for _, p := range paths {
		blob, named := r.onDemand[p]
		c, held := r.content[p]
		if !held && !named {
			continue
		}
		if dyed, ok := replace[p]; ok {
			c = dyed
		}
		if isKustomizationFile(p) {
			t.roots[slashDir(p)] = kustomizationFilesOf(t.roots[slashDir(p)], p, c, true)
		}
		if err := t.fSys.WriteFile(path.Join(renderMountPoint, p), c); err != nil {
			t.err = err
		}
		if named {
			t.named.name(p, blob)
		}
	}
}

// remove takes a file away from a prepared tree, and every directory above it that it leaves
// empty.
func (t *preparedTree) remove(p string) {
	full := path.Join(renderMountPoint, p)
	if isKustomizationFile(p) {
		t.roots[slashDir(p)] = kustomizationFilesOf(t.roots[slashDir(p)], p, nil, false)
	}
	_ = t.fSys.RemoveAll(full)
	for dir := path.Dir(full); dir != renderMountPoint && dir != "/" && dir != "."; dir = path.Dir(dir) {
		if entries, err := t.fSys.ReadDir(dir); err != nil || len(entries) > 0 {
			break
		}
		_ = t.fSys.RemoveAll(dir)
	}
}

// kustomizationFilesOf is a directory's kustomization files with one of them written or removed,
// in path order.
func kustomizationFilesOf(files []manifestedit.FileContent, p string, content []byte, held bool,
) []manifestedit.FileContent {
	var out []manifestedit.FileContent
	for _, f := range files {
		if f.Path != p {
			out = append(out, f)
		}
	}
	if held {
		out = append(out, manifestedit.FileContent{Path: p, Content: content})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func insertedPath(list []string, p string) []string {
	i := sort.SearchStrings(list, p)
	if i < len(list) && list[i] == p {
		return list
	}
	list = append(list, "")
	copy(list[i+1:], list[i:])
	list[i] = p
	return list
}

func removedPath(list []string, p string) []string {
	i := sort.SearchStrings(list, p)
	if i == len(list) || list[i] != p {
		return list
	}
	return append(list[:i], list[i+1:]...)
}
