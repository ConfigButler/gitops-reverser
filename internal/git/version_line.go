// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/sanitize"
)

// The versions of one object that Git and the cluster are still apart by (docs/spec/merge-edits-by-field.md):
//
//	agreed  ->  cut  ->  cut  ->  live
//
// agreed is the last version that Git and the cluster both had, live is the last one the watch showed, and between them
// is the version at which each commit that is not pushed yet was cut. The difference between two neighbors is what one
// commit writes, and the difference between the last two is an edit that no commit has yet.
//
// Each end has one owner. Only Git moves agreed: a commit that is pushed (landed), and a push that folder-apply put in
// the cluster (moved). Only the watch moves live (see). So it does not matter in which order the two are heard of. What
// belongs before what is read from the resourceVersion: of one object, the API server gives a later write a higher one.
//
// A pushed change goes through the whole line at once, by the rule that folder-apply itself merges by: it goes into
// every version, but for the fields that were edited there (carry).
type versionLine struct {
	agreed *clusterVersion
	// kept is what agreed was before a push took the file away of an object that stays, since it was edited, and keptFile
	// is what that file held. A new file that somebody pushes before Git has the object again is compared with these.
	kept, keptFile *clusterVersion
	cuts           []versionCut
	live           *clusterVersion
	// seen is the resourceVersion that live was seen at, also when that is the object's deletion. Empty for an object
	// that the watch did not show yet.
	seen string
	// moves are what folder-apply did that the watch did not show yet, oldest first. An event from before one of them
	// goes through it.
	moves []versionMove

	// applied is the agreed version at the commit that was applied last, when ahead says that agreed is past it: an
	// apply that failed wrote a part of a push, or a commit landed beside a push that is not applied yet.
	applied *clusterVersion
	ahead   bool
	// wanted is then what Git wanted at the agreed version, before the API server filled in its defaults; nil when that is
	// the same.
	wanted *clusterVersion

	declared *fieldmerge.Declaration
}

// clusterVersion is one version of an object, and is never changed. Nil is an object that is not there.
type clusterVersion struct {
	uid string
	// object is it as JSON, whole (WholeObject). Nil for an object that is written encrypted: its content is not kept,
	// and mark tells its versions apart.
	object []byte
	mark   string
}

// versionCut is the version that a commit which is not pushed yet writes, and what resourceVersion it was seen at.
type versionCut struct {
	write   uint64
	version *clusterVersion
	seen    string
}

// versionMove is what folder-apply did to the version that Git and the cluster agree on, at a resourceVersion.
type versionMove struct {
	from, to *clusterVersion
	at       string
}

// before reports whether resourceVersion a is from before b. It is not known to be for one that is no number.
func before(a, b string) bool {
	x, errA := strconv.ParseUint(a, 10, 64)
	y, errB := strconv.ParseUint(b, 10, 64)
	return errA == nil && errB == nil && x < y
}

// decoded is a version as an object, and nil for one whose content is not kept.
func (v *clusterVersion) decoded() map[string]any {
	if v == nil || v.object == nil {
		return nil
	}
	object := map[string]any{}
	if utiljson.Unmarshal(v.object, &object) != nil {
		return nil
	}
	return object
}

// desired is a version as Git would hold it.
func (v *clusterVersion) desired() map[string]any {
	object := v.decoded()
	if object == nil {
		return nil
	}
	return sanitize.Sanitize(&unstructured.Unstructured{Object: object}).Object
}

// is reports whether two versions are one object with, in all that Git holds, one content.
func (v *clusterVersion) is(o *clusterVersion) bool {
	switch {
	case v == o:
		return true
	case v == nil || o == nil || v.uid != o.uid || (v.object == nil) != (o.object == nil):
		return false
	case v.object == nil:
		return v.mark == o.mark
	}
	return bytes.Equal(v.object, o.object) || equality.Semantic.DeepEqual(v.desired(), o.desired())
}

// carry is version v with what changed between from and to in it, but for the fields that v has otherwise than from:
// those were edited, and the edit stays. An object that was deleted stays deleted, and one that was made again or
// edited stays when to has none.
func carry(from, to, v *clusterVersion, d *fieldmerge.Declaration) *clusterVersion {
	switch {
	case v.is(from):
		return to
	case v == nil, to == nil, v.object == nil, to.object == nil, v.uid != to.uid, from != nil && from.uid != v.uid:
		return v
	}
	live, draft := v.decoded(), to.decoded()
	base := from.decoded()
	if base == nil {
		base = namedAs(draft)
	}
	merged, _ := fieldmerge.Merge(base, draft, live, d)
	unstructured.RemoveNestedField(merged, "metadata", "resourceVersion") // it is at no version
	object, err := json.Marshal(merged)
	if err != nil {
		return v
	}
	return &clusterVersion{uid: v.uid, object: object}
}

// namedAs is an object with nothing but what names it.
func namedAs(object map[string]any) map[string]any {
	u := unstructured.Unstructured{Object: object}
	metadata := map[string]any{"name": u.GetName()}
	if namespace := u.GetNamespace(); namespace != "" {
		metadata["namespace"] = namespace
	}
	return map[string]any{"apiVersion": u.GetAPIVersion(), "kind": u.GetKind(), "metadata": metadata}
}

// common is the last version that a push can be merged on: the agreed one, also when Git has no file of it for a moment.
func (o *versionLine) common() *clusterVersion {
	if o.agreed == nil {
		return o.kept
	}
	return o.agreed
}

// last is the version that the next commit starts from: that of the last cut, or else the agreed one.
func (o *versionLine) last() *clusterVersion {
	if n := len(o.cuts); n > 0 {
		return o.cuts[n-1].version
	}
	return o.agreed
}

// edited reports whether the cluster has an edit that no commit has.
func (o *versionLine) edited() bool { return !o.live.is(o.last()) }

// waits reports whether the cluster has an edit that is not in Git.
func (o *versionLine) waits() bool { return len(o.cuts) > 0 || o.edited() }

// empty reports whether there is nothing to remember: neither side has the object, and nothing is on its way.
func (o *versionLine) empty() bool {
	return o.live == nil && o.agreed == nil && o.kept == nil && len(o.cuts) == 0 && len(o.moves) == 0 && !o.ahead
}

// see takes version v, nil for a deletion, as the watch or a snapshot shows it at the resourceVersion at. One from
// before what was seen already changes nothing.
func (o *versionLine) see(v *clusterVersion, at string) {
	if before(at, o.seen) {
		return
	}
	for len(o.moves) > 0 && o.moves[0].isIn(v, at) {
		o.moves = o.moves[1:] // and it is in every later version
	}
	for _, m := range o.moves {
		v = m.in(v, o.declared)
	}
	o.live, o.seen = v, at
	if len(o.cuts) == 0 && o.agreed.is(v) {
		o.agreed = v // only what Git never holds changed: one version to keep
	}
}

// isIn reports whether version v, seen at a resourceVersion, has the move. folder-apply found no object when it says no
// resourceVersion: then the deletion shows that, or another object under the name.
func (m versionMove) isIn(v *clusterVersion, at string) bool {
	if m.at == "" {
		return v == nil || m.to == nil || v.uid != m.to.uid
	}
	return !before(at, m.at)
}

// in is version v of the cluster, from before the move, with the move in it. Nothing is left to write of an object that is
// gone, but its deletion:
//
//   - the one that folder-apply found deleted: its edits and the push were never in one object;
//   - another one that had the name before the object that folder-apply made.
func (m versionMove) in(v *clusterVersion, d *fieldmerge.Declaration) *clusterVersion {
	switch {
	case m.to != nil && m.at == "":
		if v != nil && v.uid == m.to.uid {
			return m.to
		}
		return v
	case m.to != nil && v != nil && v.uid != m.to.uid && (m.from == nil || m.from.uid != m.to.uid):
		return m.to
	}
	return carry(m.from, m.to, v, d)
}

// covers reports whether the worker was told what the write at a resourceVersion made of the edits before it.
func (o *versionLine) covers(at string) bool {
	return slices.ContainsFunc(o.moves, func(m versionMove) bool { return m.at != "" && !before(m.at, at) })
}

// through has a move go through the agreed version, and through the cuts of which lacks says that they were seen before
// it.
func (o *versionLine) through(m versionMove, lacks func(seen string) bool) {
	o.agreed = carry(m.from, m.to, o.agreed, o.declared)
	for i := range o.cuts {
		if cut := &o.cuts[i]; lacks(cut.seen) {
			cut.version = m.in(cut.version, o.declared)
		}
	}
}

// moved takes what folder-apply says of an object: the version that Git and the cluster agree on was from when it was
// asked, and is to since the resourceVersion at. The watch may have shown that version already, or show it later.
//
// wanted is what Git wanted of it, nil for to.
func (o *versionLine) moved(from, to, wanted *clusterVersion, at string) {
	o.passApplied()
	o.wanted = wanted
	if to != nil && to.object == nil && !o.agreed.is(o.live) {
		to = &clusterVersion{
			uid:  to.uid,
			mark: to.mark + " without the edits",
		} // encrypted, so an edit is all that tells
	}
	lacks := func(seen string) bool { return at == "" || seen == "" || before(seen, at) }
	m := versionMove{from: from, to: to, at: at}
	if o.agreed, o.kept = o.common(), nil; to == nil && at != "" {
		o.kept = from // the object is still there
	}
	if o.kept == nil {
		o.keptFile = nil
	}
	o.through(m, lacks)
	if lacks(o.seen) && (at != "" || o.live != nil) {
		o.live = m.in(o.live, o.declared)
		o.moves = append(o.moves, m)
	}
}

// written takes a write of an applier's that says nothing of the edits before it: it has what Git has, and what it
// wrote over is gone. It reports whether an edit was.
func (o *versionLine) written(v *clusterVersion, at string) bool {
	if before(at, o.seen) {
		return false
	}
	waited, all := o.waits(), func(string) bool { return true }
	m := versionMove{from: o.live, to: v, at: at}
	if o.ahead {
		o.applied = carry(m.from, m.to, o.applied, o.declared)
	}
	if o.wanted != nil {
		o.wanted = carry(m.from, m.to, o.wanted, o.declared)
	}
	o.through(m, all)
	o.live, o.seen = v, at
	return waited && o.live.is(o.agreed)
}

// deleted takes that folder-apply deleted the object uid, whose file a push took away. It deletes none with an edit that
// Git does not have, so the commits that were cut cancel each other out. Writing them would bring the file back.
func (o *versionLine) deleted(uid string) {
	o.passApplied()
	o.wanted, o.kept, o.keptFile = nil, nil, nil
	of := func(v *clusterVersion) bool { return v != nil && v.uid == uid }
	if of(o.agreed) {
		o.agreed = nil
	}
	if of(o.live) {
		o.live, o.moves = nil, nil
	}
	for i := range o.cuts {
		if of(o.cuts[i].version) {
			o.cuts[i].version = nil
		}
	}
}

// cut records the version that a commit writes.
func (o *versionLine) cut(write uint64) {
	o.cuts = append(o.cuts, versionCut{write: write, version: o.live, seen: o.seen})
}

// cutFirst records a version that is written before every commit that was cut.
func (o *versionLine) cutFirst(write uint64, v *clusterVersion) {
	o.cuts = slices.Insert(o.cuts, 0, versionCut{write: write, version: v, seen: o.seen})
}

func (o *versionLine) cutOf(write uint64) int {
	return slices.IndexFunc(o.cuts, func(c versionCut) bool { return c.write == write })
}

// of is the version that a commit writes, and the one before it.
func (o *versionLine) of(write uint64) (*clusterVersion, *clusterVersion) {
	i := o.cutOf(write)
	switch {
	case i < 0:
		return o.last(), o.live
	case i == 0:
		return o.agreed, o.cuts[0].version
	}
	return o.cuts[i-1].version, o.cuts[i].version
}

// landed records that Git has what a commit writes. When a commit before it is still on its way, that one is said to
// bring it: the tree that held all of this one held that one too.
func (o *versionLine) landed(write uint64) {
	i := o.cutOf(write)
	switch {
	case i < 0:
		return
	case i == 0:
		o.passApplied()
		if o.wanted != nil {
			o.wanted = carry(o.agreed, o.cuts[0].version, o.wanted, o.declared)
		}
		o.agreed, o.kept, o.keptFile = o.cuts[0].version, nil, nil
	default:
		o.cuts[i-1].version, o.cuts[i-1].seen = o.cuts[i].version, o.cuts[i].seen
	}
	o.cuts = slices.Delete(o.cuts, i, i+1)
}

// dropped records that a commit is not made. What it was to write is part of the next one.
func (o *versionLine) dropped(write uint64) {
	if i := o.cutOf(write); i >= 0 {
		o.cuts = slices.Delete(o.cuts, i, i+1)
	}
}

// refused records that a commit was refused. What it was to write stays an edit that Git does not have, and the
// commits after it do not write it either.
func (o *versionLine) refused(write uint64) {
	i := o.cutOf(write)
	if i < 0 {
		return
	}
	was, is := o.of(write)
	for j := i + 1; j < len(o.cuts); j++ {
		o.cuts[j].version = carry(is, was, o.cuts[j].version, o.declared)
	}
	o.cuts = slices.Delete(o.cuts, i, i+1)
}

// passApplied remembers the agreed version at the commit that was applied last, before agreed moves on.
func (o *versionLine) passApplied() {
	if !o.ahead {
		o.applied, o.ahead = o.agreed, true
	}
}

// appliedAt records that another commit was applied last, at which v was agreed.
func (o *versionLine) appliedAt(v *clusterVersion) {
	if o.applied, o.ahead = v, !v.is(o.agreed); !o.ahead {
		o.applied, o.wanted = nil, nil
	}
}

// knownAs is version v as a request tells folder-apply of it: whole, and what Git never holds as the cluster has it
// now, since no edit of that waits for Git.
func (o *versionLine) knownAs(v *clusterVersion) map[string]any {
	object := v.decoded()
	if object == nil || o.live == nil || o.live.object == nil || o.live.uid != v.uid || v == o.live {
		return object
	}
	if v.is(o.live) {
		return o.live.decoded()
	}
	is, was := o.live.desired(), v.desired()
	object = fieldmerge.Diff(is, was, o.declared).Apply(was, o.live.decoded())
	unstructured.RemoveNestedField(object, "metadata", "resourceVersion") // it is at no version
	return object
}
