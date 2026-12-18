// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/sanitize"
)

// A request that says what its push changed (protocol.Request.Before) has that change merged into the objects as they
// are in the cluster, so an edit made through the Kubernetes API is never written over. It works as Save does in a form:
// the push is a draft, made on the last version that Git and the cluster both had, and it is put in the object there is
// now. Each write is sent at the version that was merged, and after a conflict the object is read and merged again, from
// the push.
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
}

// knownObject is an entry of protocol.Request.Known.
type knownObject struct {
	apiVersion, uid string
	// whole says the entry has more than the object's name.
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
		for _, name := range []string{"apiVersion", "kind", "metadata"} {
			delete(fields, name)
		}
		out[keyOf(&meta)] = knownObject{
			apiVersion: meta.APIVersion, uid: string(meta.UID), whole: len(fields) > 0, raw: entry,
		}
	}
	return out, nil
}

// lastKnown is what is known of the objects in the cluster: what the request says, and the inventory.
type lastKnown struct {
	objects map[objectKey]knownObject
	uids    map[objectKey]string
	// encrypted reports an object that GitOps Reverser normally knows no content of: what the folder had before the
	// push is then taken for it.
	encrypted func(client.Object) bool
}

// changeOf is the push's change of obj, which the folder had as was before, nil for an object it did not have. It is nil for an object that is not merged:
// it is not followed, or the versions are of two apiVersions.
func (l lastKnown) changeOf(obj *unstructured.Unstructured, was []byte) *change {
	key := keyOf(obj)
	k, followed := l.objects[key]
	if !followed {
		// kustomize puts spec.targetNamespace on a custom resource it does not know to be cluster-scoped.
		k, followed = l.objects[objectKey{group: key.group, kind: key.kind, name: key.name}]
	}
	c := &change{before: was, uid: k.uid, base: k.raw}
	if was != nil {
		// The inventory can still list one that left the folder before, and it may be long gone.
		c.uid = cmp.Or(c.uid, l.uids[key])
	}
	switch {
	case l.encrypted(obj) && !k.whole:
		if c.base, c.fromFile = was, true; was == nil {
			c.base = []byte("{}")
		}
	case !followed, k.apiVersion != obj.GetAPIVersion():
		return nil
	}
	return c
}

// newPush compares the folder before the push with the folder after it, whose objects are packed in manifests.
func newPush(before, after []*unstructured.Unstructured, manifests map[*unstructured.Unstructured][]byte,
	known lastKnown) (*push, error) {
	p := &push{changes: map[objectKey]*change{}, removed: map[objectKey]*change{}, conflicts: map[objectKey][]string{}}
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
		case had && bytes.Equal(raw, manifests[obj]):
			p.changes[key] = &change{unchanged: true}
		case had && old.GetAPIVersion() != obj.GetAPIVersion():
		default:
			if c := known.changeOf(obj, raw); c != nil {
				p.changes[key] = c
			}
		}
	}
	for key, obj := range left {
		c := known.changeOf(obj, was[obj])
		if c == nil {
			c = &change{}
		}
		if c.base != nil {
			c.apiVersion = obj.GetAPIVersion()
		}
		p.removed[key] = c
	}
	return p, nil
}

// changeTo is what the push did to an object of the folder. Nil for one that is written as the folder has it, as every
// one is for a request that does not say what its push changed.
func (p *push) changeTo(key objectKey) *change {
	if p == nil {
		return nil
	}
	return p.changes[key]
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

// merge puts c in live, the object as it was read, and returns the result with the paths of the fields where live won.
// after is the object as the folder has it.
func (c *change) merge(after, live map[string]any, d *fieldmerge.Declaration) (map[string]any, []string, error) {
	before, err := contentOfJSON(c.before)
	if err != nil {
		return nil, nil, err
	}
	base, err := contentOfJSON(c.base)
	if err != nil {
		return nil, nil, err
	}
	draft := fieldmerge.Diff(before, after, d).Apply(after, base)
	merged, lost := fieldmerge.Merge(base, draft, live, d)
	paths := make([]string, len(lost))
	for i := range lost {
		paths[i] = lost[i].Path
	}
	return merged, paths, nil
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

// applyChange sends the merge of c into u as it was last read, at that version, and answers nothing when that changes
// nothing. An object that names no FolderApplier gets this one's name, also when the push did not change it: one that
// somebody made through the Kubernetes API would not be pruned otherwise.
func (r *recorder) applyChange(ctx context.Context, u *unstructured.Unstructured, c *change, at string,
	opts ...client.PatchOption) (client.Object, error) {
	key := keyOf(u)
	s := r.state(key)
	if c.unchanged && s.owner == r.owner {
		return nil, nil //nolint:nilnil // as below
	}
	var live unstructured.Unstructured
	if err := live.UnmarshalJSON(s.live); err != nil {
		return nil, err
	}
	contentOf(live.Object)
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
		if merged.Object, lost, err = c.merge(after, live.Object, d); err != nil {
			return nil, err
		}
		r.push.lost(key, lost)
	}
	own(merged, r.owner)
	if apiequality.Semantic.DeepEqual(live.Object, merged.Object) {
		return nil, nil //nolint:nilnil // no answer is a write that was not needed (recorder.send)
	}
	live.SetResourceVersion(at)
	merged.SetResourceVersion(at)
	patch := client.MergeFromWithOptions(&live, client.MergeFromWithOptimisticLock{})
	opts = append(opts, client.FieldOwner(r.manager))
	return merged, r.client.Patch(ctx, merged, patch, opts...)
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

// lost notes the fields where the last merge of an object kept an edit.
func (p *push) lost(key objectKey, paths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conflicts[key] = paths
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

// withoutItems cuts each path at the first item of a list, which is named by its value.
func withoutItems(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i], _, _ = strings.Cut(path, "[")
	}
	return slices.Compact(out)
}
