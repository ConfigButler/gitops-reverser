// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/sanitize"
)

// A request that says what its push changed (protocol.Request.Before) has that change merged into the objects as they
// are in the cluster, so an edit made through the Kubernetes API is never written over. It works as Save does in a form:
// the push is a draft, made on the last version that Git and the cluster both had, and it is put in the object there is
// now. Each write lands only in the content that was merged, and after an edit the object is read and merged again, from
// the push. A status update is no edit.
//
// An object that GitOps Reverser does not follow is not merged: no edit of it would ever reach Git, so it is written as
// the folder has it. docs/future/merge-while-applying-plan.md has the reasons.

// push is what the request's push changed, by object.
type push struct {
	// changes are the objects of the folder that are merged, or were not changed. One that is in neither is written as
	// the folder has it.
	changes map[objectKey]*change
	// removed are the objects that the push took out of the folder.
	removed map[objectKey]*change
	// declared is how the lists and maps of an object merge.
	declared func(ctx context.Context, obj *unstructured.Unstructured) (*fieldmerge.Declaration, error)

	mu sync.Mutex
	// conflicts are the fields of each object that its last merge kept as the cluster has them.
	conflicts map[objectKey][]string
	kept      []protocol.Kept
	// merges are the last merge of each object, and agreed what the run answers of it (agree).
	merges map[objectKey]merge
	agreed []protocol.Agreed
}

// merge is what an object was merged from: the version the folder wants, and where the cluster had an edit.
type merge struct {
	wanted map[string]any
	edits  *fieldmerge.Change
}

// change is what the push did to one object.
type change struct {
	// unchanged is an object that the push did not touch.
	unchanged bool
	// before is the object as the folder had it, as JSON; nil for one that the push added.
	before []byte
	// base is the last version in the cluster that Git had too, as JSON. Nil for a removed object that is not followed.
	base []byte
	// fromFile says base is the file's, which does not hold what the API server filled in.
	fromFile bool
	// apiVersion is that of base, for an object that the push removed.
	apiVersion string
	// uid is the object's in the cluster, when it was there; empty when nobody saw it there.
	uid string
	// unfinished says that base is past the version that went with before: a run that failed wrote a part of a push. That
	// version is start, and wanted is what that run wanted of the object, nil for base.
	unfinished    bool
	start, wanted []byte
	// forgotten says that a run that failed wrote a part of a push, and that this process does not know what: it started
	// since, and the content of an encrypted object is in no request. What that run wrote then looks like an edit.
	forgotten bool
}

// knownObject is an entry of protocol.Request.Known.
type knownObject struct {
	apiVersion, uid string
	// whole says the entry has more than what names the object.
	whole bool
	raw   []byte
}

func readKnown(raw []json.RawMessage) (map[objectKey]knownObject, error) {
	out := make(map[objectKey]knownObject, len(raw))
	for i, entry := range raw {
		var meta metav1.PartialObjectMetadata
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &meta) != nil || json.Unmarshal(entry, &fields) != nil ||
			meta.APIVersion == "" || meta.Kind == "" || meta.Name == "" {
			return nil, fmt.Errorf("entry %d of the request's known is no object", i)
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(fields["metadata"], &metadata); err != nil {
			return nil, fmt.Errorf("entry %d of the request's known is no object: %w", i, err)
		}
		for _, name := range []string{"apiVersion", "kind", "metadata"} {
			delete(fields, name)
		}
		for _, name := range []string{"namespace", "name", "uid"} {
			delete(metadata, name)
		}
		out[keyOf(&meta)] = knownObject{
			apiVersion: meta.APIVersion, uid: string(meta.UID), whole: len(fields)+len(metadata) > 0, raw: entry,
		}
	}
	return out, nil
}

// unfinished is an entry of protocol.Request.Unfinished.
type unfinished struct{ known, wanted []byte }

func readUnfinished(entries []protocol.Unfinished) (map[objectKey]unfinished, error) {
	out := make(map[objectKey]unfinished, len(entries))
	for i, entry := range entries {
		var meta metav1.PartialObjectMetadata
		if json.Unmarshal(entry.Known, &meta) != nil || meta.APIVersion == "" || meta.Kind == "" || meta.Name == "" {
			return nil, fmt.Errorf("entry %d of the request's unfinished names no object", i)
		}
		out[keyOf(&meta)] = unfinished{known: entry.Known, wanted: entry.Wanted}
	}
	return out, nil
}

// lastKnown is what is known of the objects in the cluster: what the request says, the inventory, and what the last run
// did with the objects whose content the request does not say.
type lastKnown struct {
	objects    map[objectKey]knownObject
	unfinished map[objectKey]unfinished
	uids       map[objectKey]string
	opened     map[objectKey]protocol.Agreed
	// encrypted reports an object that GitOps Reverser normally knows no content of: what the folder had before the
	// push is then taken for it.
	encrypted func(client.Object) bool
}

// changeOf is the push's change of obj, which the folder had as was before, nil for an object it did not have. It is nil for an object that is not merged:
// it is not followed, or the versions are of two apiVersions.
func (l lastKnown) changeOf(obj *unstructured.Unstructured, was []byte) *change {
	key := keyOf(obj)
	named := key
	k, followed := l.objects[named]
	if !followed {
		// kustomize puts spec.targetNamespace on a custom resource it does not know to be cluster-scoped.
		named = objectKey{group: key.group, kind: key.kind, name: key.name}
		k, followed = l.objects[named]
	}
	c := &change{before: was, uid: k.uid, base: k.raw}
	if u, is := l.unfinished[named]; is {
		c.unfinished, c.start, c.wanted = true, u.known, u.wanted
	}
	if was != nil {
		// The inventory can still list one that left the folder before, and it may be long gone.
		c.uid = cmp.Or(c.uid, l.uids[key])
	}
	switch {
	case l.encrypted(obj) && !k.whole:
		if c.base, c.fromFile = was, true; was == nil {
			c.base = []byte("{}")
		}
		// The request does not say what the last run made of it, so this process remembers that.
		last, remembered := l.opened[named]
		remembered = remembered && last.UID == k.uid
		c.forgotten = c.unfinished && !remembered
		if c.unfinished = c.unfinished && remembered; c.unfinished {
			c.start, c.base, c.wanted, c.fromFile = c.base, last.Content, last.Wanted, false
		}
	case !followed, k.apiVersion != obj.GetAPIVersion():
		return nil
	}
	return c
}

// newPush compares the folder before the push with the folder after it, whose objects are packed in manifests.
func newPush(before, after []*unstructured.Unstructured, manifests map[*unstructured.Unstructured][]byte,
	known lastKnown) (*push, error) {
	p := &push{changes: map[objectKey]*change{}, removed: map[objectKey]*change{},
		conflicts: map[objectKey][]string{}, merges: map[objectKey]merge{}}
	was, err := pack(before)
	if err != nil {
		return nil, err
	}
	left := make(map[objectKey]*unstructured.Unstructured, len(before))
	for _, obj := range before {
		left[keyOf(obj)] = obj
	}
	for _, obj := range after {
		key := keyOf(obj)
		old, had := left[key]
		raw := was[old]
		delete(left, key)
		switch {
		case had && bytes.Equal(raw, manifests[obj]) && !known.isUnfinished(key):
			p.changes[key] = &change{unchanged: true}
		case had && old.GetAPIVersion() != obj.GetAPIVersion():
		default:
			if c := known.changeOf(obj, raw); c != nil {
				p.changes[key] = c
			}
		}
	}
	for key, obj := range left {
		p.removed[key] = known.removalOf(obj, was[obj])
	}
	p.removesUnfinished(after, known)
	return p, nil
}

// removalOf is the push's change of an object that it took out of the folder, which had it as was.
func (l lastKnown) removalOf(obj *unstructured.Unstructured, was []byte) *change {
	c := l.changeOf(obj, was)
	if c == nil {
		c = &change{}
	}
	if c.base != nil {
		c.apiVersion = obj.GetAPIVersion()
	}
	return c
}

// removesUnfinished adds the objects that a run that failed made, and whose file is gone again: neither folder has them.
func (p *push) removesUnfinished(after []*unstructured.Unstructured, known lastKnown) {
	for key, u := range known.unfinished {
		k := known.objects[key]
		if p.changes[key] != nil || p.removed[key] != nil || k.uid == "" || inFolder(key, after) {
			continue
		}
		c := &change{uid: k.uid, apiVersion: k.apiVersion, unfinished: true, start: u.known, wanted: u.wanted}
		if k.whole {
			c.base = k.raw
		} else if last := known.opened[key]; last.UID == k.uid {
			c.base = last.Content
		}
		p.removed[key] = c
	}
}

func inFolder(key objectKey, objects []*unstructured.Unstructured) bool {
	return slices.ContainsFunc(objects, func(obj *unstructured.Unstructured) bool {
		k := keyOf(obj)
		return k == key || (key.namespace == "" && k.group == key.group && k.kind == key.kind && k.name == key.name)
	})
}

// forgotten are the objects of which nobody knows what a run that failed wrote to them, sorted.
func (p *push) forgotten() []string {
	var out []string
	for key, c := range p.changes {
		if c.forgotten {
			out = append(out, strings.Trim(key.kind+"/"+key.namespace+"/"+key.name, "/"))
		}
	}
	slices.Sort(out)
	return out
}

// isUnfinished reports whether a run that failed wrote a part of a push to an object.
func (l lastKnown) isUnfinished(key objectKey) bool {
	_, is := l.unfinished[key]
	_, named := l.unfinished[objectKey{group: key.group, kind: key.kind, name: key.name}]
	return is || named
}

// changeTo is what the push did to an object of the folder. Nil for one that is written as the folder has it, as every
// one is for a request that does not say what its push changed.
func (p *push) changeTo(key objectKey) *change {
	if p == nil {
		return nil
	}
	return p.changes[key]
}

// reapply has objects written as the folder has them, whatever the push did.
func (p *push) reapply(objects []protocol.ObjectRef) {
	for _, ref := range objects {
		gvk := schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind)
		for key := range p.changes {
			// kustomize can put a namespace on a custom resource that has none.
			if key.group == gvk.Group && key.kind == gvk.Kind && key.name == ref.Name &&
				(ref.Namespace == "" || key.namespace == ref.Namespace) {
				delete(p.changes, key)
			}
		}
	}
}

// removes reports whether the push took an object out of the folder that is no longer in it, and what is known of the
// object. One that left in another way, such as a new spec.targetNamespace, is for a request that does not say what its
// push changed: that one removes all of them.
func (p *push) removes(e InventoryEntry) (*change, bool) {
	if p == nil {
		return nil, true
	}
	c := p.removed[e.id()]
	return c, c != nil
}

// leaves reports whether c is not to be made in the object as it was last read, s, and why when the push wanted it.
// owner is the FolderApplier applying.
func (c *change) leaves(s objectState, owner string) (bool, protocol.KeptReason) {
	gone := s.version == "" || s.terminating
	switch {
	case c == nil:
		return false, ""
	case c.unchanged:
		return gone || (s.owner != "" && s.owner != owner), ""
	case c.uid == "":
		return false, "" // nobody saw it in the cluster: it is new, or somebody made it as well
	case gone:
		return true, protocol.KeptDeleted
	case s.uid != c.uid:
		return true, protocol.KeptRecreated
	}
	return false, ""
}

// drafted is a push to an object, before it meets the object in the cluster.
type drafted struct {
	// base is the last version that Git had too, and draft is it with the push in it.
	base, draft map[string]any
	// wanted is what the folder wants of the object: draft, but for what the API server filled in for a run that failed.
	wanted map[string]any
}

// draft makes the push to the object, which the folder has as after.
func (c *change) draft(after map[string]any, d *fieldmerge.Declaration) (drafted, error) {
	var contents [4]map[string]any
	for i, raw := range [][]byte{c.before, c.base, c.start, c.wanted} {
		var err error
		if contents[i], err = contentOfJSON(raw); err != nil {
			return drafted{}, err
		}
	}
	before, base, start, last := contents[0], contents[1], contents[2], contents[3]
	if !c.unfinished {
		draft := fieldmerge.Diff(before, after, d).Apply(after, base)
		return drafted{base: base, draft: draft, wanted: draft}, nil
	}
	if c.wanted == nil {
		last = base
	}
	// What the folder wants now is compared with what it wanted then, and not with base: that holds what the API server
	// filled in for the failed run, which is nothing to take out.
	wanted := fieldmerge.Diff(before, after, d).Apply(after, start)
	return drafted{base: base, draft: fieldmerge.Diff(last, wanted, d).Apply(wanted, base), wanted: wanted}, nil
}

// merge puts c in live, the object as it was read, and returns the result with the paths of the fields where live won.
// after is the object as the folder has it.
func (c *change) merge(after, live map[string]any, d *fieldmerge.Declaration) (map[string]any, []string, merge, error) {
	p, err := c.draft(after, d)
	if err != nil {
		return nil, nil, merge{}, err
	}
	merged, lost := fieldmerge.Merge(p.base, p.draft, live, d)
	paths := make([]string, len(lost))
	for i := range lost {
		paths[i] = lost[i].Path
	}
	return merged, paths, merge{wanted: p.wanted, edits: fieldmerge.Diff(p.base, live, d)}, nil
}

// edited reports whether somebody changed an object that the push removed, since the version that Git had too. What
// Git never holds is no edit, such as the status, and what a controller notes in an annotation.
func (p *push) edited(ctx context.Context, c *change, live *unstructured.Unstructured) (bool, error) {
	if c.base == nil {
		return false, nil
	}
	base := &unstructured.Unstructured{}
	if err := base.UnmarshalJSON(c.base); err != nil {
		return false, err
	}
	if v := base.GetResourceVersion(); v != "" && v == live.GetResourceVersion() {
		return false, nil
	}
	was, is := inGit(base), inGit(live)
	if !c.fromFile || isSecret(live) {
		return !apiequality.Semantic.DeepEqual(was, is), nil
	}
	// The file does not hold what the API server filled in, so only what it does hold can be compared.
	d, err := p.declared(ctx, live)
	if err != nil {
		return false, err
	}
	return len(fieldmerge.Kept(was, is, d)) > 0, nil
}

// serverFields are the fields of an object's metadata that only the API server sets.
func serverFields() []string {
	return []string{"uid", "resourceVersion", "generation", "creationTimestamp", "deletionTimestamp",
		"deletionGracePeriodSeconds", "selfLink", "managedFields"}
}

// contentOf is what a push or an edit can change of an object, which it takes the rest out of.
func contentOf(object map[string]any) map[string]any {
	delete(object, "status")
	if metadata, ok := object["metadata"].(map[string]any); ok {
		for _, name := range serverFields() {
			delete(metadata, name)
		}
	}
	return object
}

// contentOfJSON is contentOf of an object as JSON; nil is an empty one.
func contentOfJSON(raw []byte) (map[string]any, error) {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	if raw == nil || string(raw) == "{}" {
		return u.Object, nil
	}
	if err := u.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return contentOf(u.Object), nil
}

// inGit is what GitOps Reverser would write of an object to Git.
func inGit(u *unstructured.Unstructured) map[string]any {
	out := sanitize.Sanitize(u)
	if isSecret(u) && out.Object["type"] == nil {
		out.Object["type"] = "Opaque" // its file may leave it out
	}
	return out.Object
}

// applyChange sends the merge of c into u as it was last read, and answers nothing when that changes nothing. The API
// server takes it only while the object's content is what was read (contentPatch), so an edit is merged again and a
// status update changes nothing. An object that names no FolderApplier gets this one's name, also when the push did not
// change it: one that somebody made through the Kubernetes API would not be pruned otherwise.
func (r *recorder) applyChange(ctx context.Context, u *unstructured.Unstructured, c *change,
	opts ...client.PatchOption) (client.Object, error) {
	key := keyOf(u)
	s := r.state(key)
	if c.unchanged && s.owner == r.owner {
		return nil, nil //nolint:nilnil // as below
	}
	content, err := contentOfJSON(s.live)
	if err != nil {
		return nil, err
	}
	live := &unstructured.Unstructured{Object: content}
	merged := live.DeepCopy()
	if !c.unchanged {
		after, err := contentOfJSON(r.manifests[u])
		if err != nil {
			return nil, err
		}
		d, err := r.push.declared(ctx, u)
		if err != nil {
			return nil, err
		}
		var lost []string
		var from merge
		if merged.Object, lost, from, err = c.merge(after, live.Object, d); err != nil {
			return nil, err
		}
		r.push.merged(key, lost, from)
	}
	own(merged, r.owner)
	if apiequality.Semantic.DeepEqual(live.Object, merged.Object) {
		return nil, nil //nolint:nilnil // no answer is a write that was not needed (recorder.send)
	}
	patch, err := json.Marshal(contentPatch(s.uid, live.Object, merged.Object))
	if err != nil {
		return nil, err
	}
	opts = append(opts, client.FieldOwner(r.manager))
	if err = r.client.Patch(
		ctx,
		merged,
		client.RawPatch(types.JSONPatchType, patch),
		opts...); apierrors.IsInvalid(
		err,
	) {
		return nil, r.invalid(ctx, u, s, err)
	}
	return merged, err
}

// invalid tells an object that is not valid from one whose content changed since it was read as merged: the API server
// answers both alike. The second is a conflict, so the push is merged again (send).
func (r *recorder) invalid(ctx context.Context, u *unstructured.Unstructured, merged objectState, err error) error {
	if end := r.readAgain(ctx, u, "", err, nil); end != nil {
		return end
	}
	if sameContent(merged, r.state(keyOf(u))) {
		return err
	}
	return apierrors.NewConflict(schema.GroupResource{Group: u.GroupVersionKind().Group, Resource: u.GetKind()},
		u.GetName(), errContentChanged)
}

// errContentChanged says why a merge was not written. The operator reads in it that the API server refused nothing.
var errContentChanged = errors.New("the object has been modified since the push was merged into it")

// patchOp is one operation of a JSON patch.
type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// contentPatch makes merged of live, the content of the object uid as it was read. It tests all of it, which a status
// update does not change: the API server refuses the whole patch once the object has anything else there. A field that
// live does not hold and merged does is tested for null, which holds while it is missing.
func contentPatch(uid string, live, merged map[string]any) []patchOp {
	ops := []patchOp{{Op: "test", Path: "/metadata/uid", Value: uid}}
	tests := func(path string, live, merged map[string]any) {
		for _, name := range fieldsOf(live, merged) {
			if path != "" || name != "metadata" { // the metadata as a whole holds the resourceVersion
				ops = append(ops, patchOp{Op: "test", Path: pointer(path, name), Value: live[name]})
			}
		}
	}
	tests("", live, merged)
	was, _ := live["metadata"].(map[string]any)
	is, _ := merged["metadata"].(map[string]any)
	tests("/metadata", was, is)
	return append(ops, changeOps("", live, merged)...)
}

// changeOps makes is of was, the map at path. A list is replaced as a whole.
func changeOps(path string, was, is map[string]any) []patchOp {
	var ops []patchOp
	for _, name := range fieldsOf(was, is) {
		old, had := was[name]
		value, has := is[name]
		oldMap, wasMap := old.(map[string]any)
		newMap, isMap := value.(map[string]any)
		at := pointer(path, name)
		switch {
		case !has:
			ops = append(ops, patchOp{Op: "remove", Path: at})
		case !had:
			ops = append(ops, patchOp{Op: "add", Path: at, Value: value})
		case wasMap && isMap:
			ops = append(ops, changeOps(at, oldMap, newMap)...)
		case !apiequality.Semantic.DeepEqual(old, value):
			ops = append(ops, patchOp{Op: "replace", Path: at, Value: value})
		}
	}
	return ops
}

// fieldsOf are the names of the fields that either map holds, sorted.
func fieldsOf(a, b map[string]any) []string {
	names := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.Sort(names)
	return slices.Compact(names)
}

// pointer is the JSON pointer of a field of the map at path.
func pointer(path, name string) string {
	return path + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
}

// sameContent reports whether an object is, in all that a push is merged into, what it was when it was read before.
func sameContent(before, now objectState) bool {
	was, err := contentOfJSON(before.live)
	if err != nil || before.uid != now.uid {
		return false
	}
	is, err := contentOfJSON(now.live)
	return err == nil && apiequality.Semantic.DeepEqual(was, is)
}

// own names the FolderApplier owner on obj.
func own(obj *unstructured.Unstructured, owner string) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[protocol.OwnerAnnotation] = owner
	obj.SetAnnotations(annotations)
}

// merged notes the last merge of an object, and the fields where it kept an edit.
func (p *push) merged(key objectKey, lost []string, from merge) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conflicts[key], p.merges[key] = lost, from
}

// agree notes what Git and the cluster agree on of u since the run: what the cluster has, with the fields of every edit
// as the folder wants them. An edit can only be told from the push here, where the two were put together.
func (r *recorder) agree(ctx context.Context, u *unstructured.Unstructured) error {
	key := keyOf(u)
	c, s := r.push.changeTo(key), r.state(key)
	if c == nil || c.unchanged || reconcileDisabled(u) || s.disabled {
		return nil
	}
	manifest, err := contentOfJSON(r.manifests[u])
	if err != nil {
		return err
	}
	out := protocol.Agreed{Object: *refOf(u), UID: s.uid, Version: s.version}
	content, wanted, err := r.agreedOn(ctx, u, c, manifest)
	if err != nil {
		return err
	}
	if left, _ := c.leaves(s, r.owner); left {
		out.UID, out.Version = c.uid, ""
	}
	if !apiequality.Semantic.DeepEqual(content, wanted) {
		if out.Wanted, err = agreedContent(u, out.UID, wanted); err != nil {
			return err
		}
	}
	if out.Content, err = agreedContent(u, out.UID, content); err != nil {
		return err
	}
	r.push.mu.Lock()
	defer r.push.mu.Unlock()
	r.push.agreed = append(r.push.agreed, out)
	return nil
}

// agreedOn is what Git and the cluster agree on of u, and what the folder wants of it.
func (r *recorder) agreedOn(ctx context.Context, u *unstructured.Unstructured, c *change, manifest map[string]any,
) (map[string]any, map[string]any, error) {
	s := r.state(keyOf(u))
	if left, _ := c.leaves(s, r.owner); left { // it is gone, and Git has it with the push
		d, err := r.push.declared(ctx, u)
		if err != nil {
			return nil, nil, err
		}
		p, err := c.draft(manifest, d)
		return p.draft, p.wanted, err
	}
	live, err := contentOfJSON(s.live)
	if err != nil {
		return nil, nil, err
	}
	r.push.mu.Lock()
	from, merged := r.push.merges[keyOf(u)]
	r.push.mu.Unlock()
	switch {
	case !merged && s.joined: // all that the file does not have is somebody's, who made the object meanwhile
		return manifest, manifest, nil
	case !merged: // this run made it
		return live, manifest, nil
	}
	return from.edits.Apply(from.wanted, live), from.wanted, nil
}

// agreedContent is content, of the object u with that uid, as JSON.
func agreedContent(u *unstructured.Unstructured, uid string, content map[string]any) (json.RawMessage, error) {
	object := unstructured.Unstructured{Object: content}
	object.SetGroupVersionKind(u.GroupVersionKind())
	object.SetName(u.GetName())
	object.SetUID(types.UID(uid))
	return object.MarshalJSON()
}

// gone notes that Git has the object of e no more. version is that of the object when it is kept in the cluster, "" when
// it is not there either.
func (p *push) gone(e InventoryEntry, version string) {
	if _, byPush := p.removes(e); p == nil || !byPush {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.agreed = append(p.agreed, protocol.Agreed{Object: *e.ref(), Version: version})
}

// settled notes what an edit kept of u, once the run is done with it.
func (r *recorder) settled(u *unstructured.Unstructured) {
	key := keyOf(u)
	c := r.push.changeTo(key)
	if c == nil || c.unchanged || reconcileDisabled(u) || r.state(key).disabled {
		return
	}
	left, reason := c.leaves(r.state(key), r.owner)
	r.push.mu.Lock()
	defer r.push.mu.Unlock()
	fields := r.push.conflicts[key]
	switch {
	case left:
		r.push.kept = append(r.push.kept, protocol.Kept{Object: *refOf(u), Reason: reason})
	case len(fields) > 0:
		if r.confidential(u) {
			fields = withoutItems(fields)
		}
		r.push.kept = append(r.push.kept, protocol.Kept{
			Object: *refOf(u), Reason: protocol.KeptFieldsEdited, Fields: fields,
		})
	}
}

// refusedPush notes that the API server refused the push to u with err, when somebody edited u. What could not be found
// out is no edit: the push is then refused as one to an object that nobody edited.
func (r *recorder) refusedPush(ctx context.Context, u *unstructured.Unstructured, err error) {
	key := keyOf(u)
	c, s := r.push.changeTo(key), r.state(key)
	if c == nil || c.unchanged || s.live == nil || !refusesContent(err) {
		return
	}
	live := &unstructured.Unstructured{}
	if live.UnmarshalJSON(s.live) != nil {
		return
	}
	if edited, err := r.push.edited(ctx, c, live); err != nil || !edited {
		return
	}
	after, err := contentOfJSON(r.manifests[u])
	if err != nil {
		return
	}
	d, err := r.push.declared(ctx, u)
	if err != nil {
		return
	}
	p, err := c.draft(after, d)
	if err != nil {
		return
	}
	fields := fieldmerge.Kept(p.draft, p.base, d)
	if r.confidential(u) {
		fields = withoutItems(fields)
	}
	r.push.mu.Lock()
	defer r.push.mu.Unlock()
	r.push.kept = append(r.push.kept, protocol.Kept{Object: *refOf(u), Reason: protocol.KeptRefused, Fields: fields})
}

// refusesContent reports whether err is the API server, or an admission webhook, refusing what an object holds. A quota
// that is full, or a right that is missing, says nothing about it.
func refusesContent(err error) bool {
	var status apierrors.APIStatus
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		errors.As(err, &status) && strings.Contains(status.Status().Message, "denied the request")
}

// withoutItems cuts each path at the first item of a list, which is named by its value.
func withoutItems(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i], _, _ = strings.Cut(path, "[")
	}
	return slices.Compact(out)
}
