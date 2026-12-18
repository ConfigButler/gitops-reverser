// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"crypto/sha256"
	"encoding/json"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// desiredStateChangeFilter is one stream's memory of the desired state the branch worker last
// accepted for each object it delivers, keyed by UID. It passes CREATE, DELETE, and every UPDATE
// that changes Git-visible content, retained labels and annotations included, and drops an UPDATE
// whose sanitized content equals that baseline: the classic /status-only update.
//
// Dropping it is not about Git content, since a routed no-op finds no diff. A /status update has no
// audit author (the policy drops /status writes), so routing one would close a named author's open
// commit window on the author change and split a save in two. It is also most of the churn.
//
// The stream owns the map, and only the stream goroutine reads or writes it. It survives the
// stream's reconnects and goes with the stream. Two things write it, both only once the worker
// took what they describe: an accepted live event records its own object (accept), and an accepted
// replay snapshot replaces the whole map (adopt), so a baseline older than the replay never
// outlives it. One stream per object, which collection-overlap refusal guarantees per GitTarget, is
// what makes a per-stream baseline the worker's.
//
// A missing baseline and content that cannot be hashed both pass: never drop a change that cannot
// be proven a no-op.
//
// For a GitTarget whose folder folder-apply applies, an UPDATE of something else that is no status, such as the
// reclaimPolicy of a StorageClass, passes as a version (git.Event.VersionOnly): a push is merged into what the cluster
// had, and the worker has to know all of that. The baseline then holds the hash of the whole object too.
type desiredStateChangeFilter struct {
	baselines map[k8stypes.UID]baseline
}

// baseline is the hash of the desired state of an object, and that of the whole object when the worker follows it.
type baseline struct{ desired, whole string }

func newDesiredStateChangeFilter() *desiredStateChangeFilter {
	return &desiredStateChangeFilter{baselines: map[k8stypes.UID]baseline{}}
}

// desiredStateChange is one live event's verdict, taken before it is routed and recorded only
// once the worker accepted it.
type desiredStateChange struct {
	uid    k8stypes.UID
	remove bool
	hash   baseline
	hashed bool
}

// check reports whether a live event changes no desired state the worker accepted. It reads the map
// and never writes it: recording before the worker took the event let a refused UPDATE, redelivered
// from the unchanged cursor, match its own hash and be skipped.
//
// A nil filter passes everything.
func (f *desiredStateChangeFilter) check(
	u *unstructured.Unstructured, event *git.Event, op string,
) (desiredStateChange, bool) {
	change := desiredStateChange{uid: u.GetUID()}
	if op == string(types.OperationDelete) {
		change.remove = true
		return change, false
	}
	change.hash, change.hashed = baselineOf(event.Object, u, event.Whole != nil)
	if f == nil || !change.hashed || change.uid == "" {
		return change, false
	}
	held, ok := f.baselines[change.uid]
	if op != string(types.OperationUpdate) || !ok || held.desired != change.hash.desired {
		return change, false
	}
	event.VersionOnly = held.whole != change.hash.whole && change.hash.whole != ""
	return change, !event.VersionOnly
}

// accept records what the worker just accepted: a DELETE clears the object's baseline, so a
// recreate under the same UID can never match its predecessor, and anything else stores its hash.
func (f *desiredStateChangeFilter) accept(change desiredStateChange) {
	if f == nil || change.uid == "" {
		return
	}
	if change.remove {
		delete(f.baselines, change.uid)
		return
	}
	if change.hashed {
		f.baselines[change.uid] = change.hash
	}
}

// adopt replaces every baseline with an accepted snapshot's. An object the snapshot does not hold
// loses its baseline with it.
func (f *desiredStateChangeFilter) adopt(baselines map[k8stypes.UID]baseline) {
	if f == nil {
		return
	}
	if baselines == nil {
		baselines = map[k8stypes.UID]baseline{}
	}
	f.baselines = baselines
}

// baselineOf is the baseline of an observed object, u: obj is it sanitized, and whole says the worker follows all of it.
func baselineOf(obj, u *unstructured.Unstructured, whole bool) (baseline, bool) {
	desired, hashed := desiredStateHash(obj, u)
	b := baseline{desired: desired}
	if whole {
		sum := sha256.Sum256(git.WholeObject(u, "resourceVersion", "generation")) // which every write changes
		b.whole = string(sum[:])
	}
	return b, hashed
}

// desiredStateHash hashes a sanitized object, the content Git holds for it, with the change
// annotations of the raw object it came from. ok=false means it cannot be hashed (nil, or a marshal
// error).
//
// Sanitize keeps configbutler.ai/change-key and configbutler.ai/commit-message out of Git, but a
// write that only sets one of them is not a no-op: "scale, then annotate with my reason" saves the
// scale (docs/design/change-carriers.md). Hashing their raw values keeps such a write from being
// dropped here, before attribution could read the message it carries.
func desiredStateHash(obj, raw *unstructured.Unstructured) (string, bool) {
	if obj == nil {
		return "", false
	}
	content, err := json.Marshal(obj)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	h.Write(content)
	if raw != nil {
		annotations := raw.GetAnnotations()
		for _, key := range []string{git.ChangeKeyAnnotation, git.CommitMessageAnnotation} {
			value, set := annotations[key]
			h.Write([]byte{0})
			if set {
				h.Write([]byte(key + "=" + value))
			}
		}
	}
	return string(h.Sum(nil)), true
}

// replaySnapshot is one session's snapshot as it is gathered: the desired set the resync carries,
// and each object's desired-state hash by UID, for the stream's filter to adopt once the worker
// accepted the resync. A snapshot that is refused, or a session that ends before it is complete,
// is discarded with both.
type replaySnapshot struct {
	desired   []manifestanalyzer.DesiredResource
	baselines map[k8stypes.UID]baseline
	// whole says the worker needs the whole objects (Manager.followsWholeObjects).
	whole bool
	// held is each object's resourceVersion by UID, for the stream's progress to adopt with the
	// baselines: what a barrier compares its list with (streamProgress.await).
	held map[k8stypes.UID]uint64
	// start is the branch worker's ApplyState read when the collection started, nil when it could
	// not be read. The worker discards a snapshot an apply made stale (git.ResyncRequest).
	start *git.ApplyState
	// owners is the applier that owns each object some applier owns, read from the raw object
	// before sanitize strips it (git.AppliedByOf).
	owners map[types.ResourceIdentifier]git.AppliedBy
	// generated counts the cluster-generated objects left out (clusterGenerated), for the log.
	generated int
}

// add folds one observed object into the snapshot. An object desiredFromObject excludes (a
// Terminating one) gets no baseline either: Git does not hold it.
func (r *replaySnapshot) add(gvr schema.GroupVersionResource, u *unstructured.Unstructured) {
	if clusterGenerated(gvr, u) {
		r.generated++
	}
	desired, ok := desiredFromObject(gvr, u)
	if !ok {
		return
	}
	if r.whole {
		desired.Whole = git.WholeObject(u)
	}
	r.desired = append(r.desired, desired)
	if owner := git.AppliedByOf(u); !owner.IsZero() {
		if r.owners == nil {
			r.owners = map[types.ResourceIdentifier]git.AppliedBy{}
		}
		r.owners[desired.Resource] = owner
	}
	if r.baselines == nil {
		r.baselines = map[k8stypes.UID]baseline{}
	}
	if hash, hashed := baselineOf(desired.Object, u, r.whole); hashed && u.GetUID() != "" {
		r.baselines[u.GetUID()] = hash
	}
	if u.GetUID() != "" {
		if r.held == nil {
			r.held = map[k8stypes.UID]uint64{}
		}
		r.held[u.GetUID()] = parseVersion(u.GetResourceVersion())
	}
}

// snapshotFromList folds a LIST fallback's items exactly as a replay folds its events. whole is replaySnapshot's.
func snapshotFromList(gvr schema.GroupVersionResource, list *unstructured.UnstructuredList, whole bool) replaySnapshot {
	snapshot := replaySnapshot{whole: whole}
	if list == nil {
		return snapshot
	}
	for i := range list.Items {
		snapshot.add(gvr, &list.Items[i])
	}
	return snapshot
}
