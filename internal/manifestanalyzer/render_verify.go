// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// This file is the oracle: before a commit that routes anything through a kustomization,
// we render the repository as it would stand AFTER the commit and refuse it unless the
// answer is exactly the one we intended.
//
// ATTRIBUTION MAY BE HEURISTIC. VERIFICATION MAY NOT. Deciding which file an edit belongs
// in is an inference, and this workstream is deliberately replacing one inference with a
// better one. But the check that says "and the result is right" must not be an inference at
// all, because a check that shares the blind spot of the thing it checks turns a wrong guess
// into a CONFIDENT wrong write.
//
// That is precisely what the deleted simulateImageRender did: it replayed OUR chain over the
// images OUR projection had planned, so a case our model got wrong, it got wrong twice — and
// agreed with itself. This cannot do that. It runs the library Flux renders with, over the
// exact bytes we are about to commit.
//
// It runs ONCE PER FLUSH, not once per resource, and that is a correctness requirement
// rather than an optimisation. An images: entry is shared context: converging one Deployment
// through it necessarily moves every other object the entry matches. Asked resource by
// resource, "did anything else move?" is yes for the first of two Deployments that share an
// image and are being bumped together — so a per-resource oracle would refuse a write that
// converges perfectly well. Only the whole batch knows that the sibling is moving because it,
// too, is being written to exactly where it now lives.
//
// See docs/design/support-boundary/render-attribution.md §5 and
// docs/design/support-boundary/render-root-scoping.md §3.

// WriteIntent is one document a flush writes, and what the render must show for it
// afterwards. Everything the batch does NOT declare an intent for must come out of the
// render byte-for-byte unchanged — that is the blast-radius half of the oracle, and it is
// what makes it safe for the projection to guess.
type WriteIntent struct {
	// SourcePath is the file holding the document, slash-relative to the scan root.
	SourcePath string
	// Kind and Name identify the document within that file.
	Kind, Name string
	// Namespace is set only for a generated object, whose SourcePath is the kustomization that
	// generated it: the namespace the render gives it, which tells apart two objects of one name
	// that kustomization generates (see chainKey).
	Namespace string
	// Desired is the live object the document must render to. It is the whole point of
	// the check, and it is nil only when Removed or Unchecked says there is nothing to
	// check against.
	Desired *unstructured.Unstructured
	// Removed marks a document the flush deletes: it must disappear from the render.
	Removed bool
	// Unchecked marks a write whose rendered form we cannot predict, so the object is
	// permitted to move without being compared. There are exactly two: a SENSITIVE
	// document (the file is SOPS-encrypted, so kustomize renders the ciphertext, which
	// no plaintext live object can equal), and a bounded FIELD PATCH (the event carries
	// a few assignments, never a whole object to compare against).
	//
	// Unchecked weakens the oracle for those documents, and it is stated rather than
	// hidden: we can still prove that such a write disturbs nothing ELSE, which is the
	// half that protects other people's environments.
	Unchecked bool
	// Governed marks a document whose write was routed through a kustomization override
	// chain. These are the writes the oracle exists for, so one that turns out not to be
	// rendered by any root at all is a contradiction, and refused rather than skipped.
	Governed bool
}

func (w WriteIntent) key() chainKey {
	return chainKey{originPath: filepathToSlash(w.SourcePath), kind: w.Kind, name: w.Name, namespace: w.Namespace}
}

// RenderRefusedError is the oracle's verdict: the bytes the flush was about to commit do
// not render to the live cluster state, or they move something the flush never intended to
// touch. It aborts the flush — nothing is written — and it names the file and the object,
// because the correct outcome here is a REPORTED refusal, never a resource that is quietly
// not mirrored (render-attribution.md §7).
type RenderRefusedError struct {
	// Reasons are the individual findings, sorted, so the message is stable across runs.
	Reasons []string
}

func (e *RenderRefusedError) Error() string {
	return "kustomize render refused the write: " + strings.Join(e.Reasons, "; ")
}

// VerifyOptions is what the write path knows about the GitTarget that the render comparison cannot
// see in the files.
type VerifyOptions struct {
	// NamespaceSuppliedDownstream is spec.serializeNamespace: false — the target declared that its
	// documents do not encode a deployment namespace, so something outside this repository supplies
	// one. It relaxes the comparison for a rendered object that HAS no namespace, and only for
	// that object: see compareRoot.
	NamespaceSuppliedDownstream bool
}

// RenderSources is where the comparison takes its builds, and which render roots a write may
// change.
type RenderSources struct {
	// Before and After build a directory of the scan in the tree before and after the write. Nil
	// builds the files the call is given with a TreeRenderer of their own.
	Before, After Builds
	// Reached reports a render root, slash-relative to the scan, whose render the write may change:
	// one the dependency graph's Settle reaches past every unchanged render. Nil reaches every
	// root: the graph could not say, and the write is compared in every root of the folder.
	Reached func(root string) bool
}

// VerifyBatchRenders compares the render roots of the subtree a write may change, as the flush
// found them and as the flush would leave them, and proves both halves of the oracle:
//
//  1. every document the flush writes renders to exactly the live object, and
//  2. every object it does NOT write is byte-for-byte unchanged.
//
// (2) is not a nicety. A kustomization is shared context: an images: entry edited to
// converge one Deployment governs every other object it matches, and a base is rendered by
// every overlay above it. A proposal that fixes its own target and moves a second object has
// written a live value into a file another render root also reads — the one edit write-fan-in
// exists to forbid.
//
// The roots compared are those sources.Reached names, and every root that renders an object an
// intent checks (one with a desired object, or a removal), before or after the write. The second
// set is compared even when the write's render comes out unchanged, which is exactly what an
// overlay that shadows the edited field produces: the commit would change nothing the cluster
// sees, and half (1) refuses it. An unreached root that renders no checked object cannot hold a
// difference, and is not compared.
//
// before and after are the scan's files: they decide which directories are render roots, and
// whether a root existed before the write. The renders come from sources.
func VerifyBatchRenders(
	before, after []manifestedit.FileContent,
	intents []WriteIntent,
	sources RenderSources,
	opts VerifyOptions,
) error {
	byKey := make(map[chainKey]WriteIntent, len(intents))
	checked := map[chainKey]struct{}{}
	for _, in := range intents {
		byKey[in.key()] = in
		if !in.Unchecked {
			checked[in.key()] = struct{}{}
		}
	}
	if sources.Before == nil {
		sources.Before = NewTreeRenderer(before, TreeRenderOptions{})
	}
	if sources.After == nil {
		sources.After = NewTreeRenderer(after, TreeRenderOptions{})
	}
	seen := map[chainKey]struct{}{}

	// A root the flush CREATED has no before-state to build, and that is not the same fault as a
	// root that was there and did not build. spec.placement.useKustomize writes a kustomization
	// into a folder that had none, so its baseline render is empty rather than unbuildable —
	// which is exactly what "this folder rendered nothing before" means.
	rootsBefore := parseKustomizations(before)

	var reasons []string
	for _, root := range renderTargets(parseKustomizations(after)) {
		_, existed := rootsBefore[root]
		reasons = append(reasons, verifyRoot(
			rootComparison{root: root, existedBefore: existed, opts: opts}, sources, checked, byKey, seen)...)
	}

	for _, in := range intents {
		if _, hit := seen[in.key()]; in.Governed && !hit {
			reasons = append(reasons, fmt.Sprintf(
				"%s/%s in %s was routed through a kustomization override, but no render root renders it",
				in.Kind, in.Name, in.SourcePath))
		}
	}

	if len(reasons) == 0 {
		return nil
	}
	sort.Strings(reasons)
	return &RenderRefusedError{Reasons: reasons}
}

// verifyRoot compares one root when the write reaches it or it renders an object an intent checks,
// and says why the write is refused there.
func verifyRoot(
	rc rootComparison,
	sources RenderSources,
	checked map[chainKey]struct{},
	intents map[chainKey]WriteIntent,
	seen map[chainKey]struct{},
) []string {
	reached := sources.Reached == nil || sources.Reached(rc.root)
	if !reached && len(checked) == 0 {
		return nil
	}
	pair := renderPair(sources, rc.root, rc.existedBefore)
	switch {
	case !reached && !pair.renders(checked):
		return nil
	case pair.beforeErr != nil:
		// The tree did not build BEFORE we touched it. The acceptance gate refuses
		// such a folder, so we should never be writing into one — but an unverifiable
		// root is not a verified root, so say so rather than skip it.
		return []string{fmt.Sprintf("render root %s did not build before the write: %v", rc.root, pair.beforeErr)}
	case pair.afterErr != nil:
		return []string{fmt.Sprintf("render root %s no longer builds with the write applied: %v",
			rc.root, pair.afterErr)}
	}
	return compareRoot(rc, intents, seen, pair.was, pair.now)
}

// rootPair is one root's render before and after a write, keyed by the document each object came
// from, and why either build failed.
type rootPair struct {
	was, now            map[chainKey]renderedObject
	beforeErr, afterErr error
}

// renderPair builds root in both trees. A root that did not exist before renders nothing before.
func renderPair(sources RenderSources, root string, existed bool) rootPair {
	var p rootPair
	var was []RenderedEvidence
	if existed {
		was, p.beforeErr = sources.Before.Render(root)
	}
	now, afterErr := sources.After.Render(root)
	p.afterErr = afterErr
	p.was, p.now = renderedByKey(objectsOf(was)), renderedByKey(objectsOf(now))
	return p
}

// renders reports a root that renders one of keys, before or after the write. A root that failed
// to build in either tree renders nothing to look at.
func (p rootPair) renders(keys map[chainKey]struct{}) bool {
	if p.beforeErr != nil || p.afterErr != nil {
		return false
	}
	for key := range keys {
		_, before := p.was[key]
		_, after := p.now[key]
		if before || after {
			return true
		}
	}
	return false
}

// rootComparison is which root is being checked and whether it is one this flush CREATED. The
// second half changes what the blast-radius rule can honestly claim; see compareRoot.
type rootComparison struct {
	root          string
	existedBefore bool
	opts          VerifyOptions
}

// compareRoot checks one render root's before/after pair against the flush's intents.
func compareRoot(
	rc rootComparison,
	intents map[chainKey]WriteIntent,
	seen map[chainKey]struct{},
	was, now map[chainKey]renderedObject,
) []string {
	root := rc.root
	var reasons []string
	for key := range unionKeys(was, now) {
		before, existed := was[key]
		after, exists := now[key]
		intent, intended := intents[key]
		if intended {
			seen[key] = struct{}{}
		}

		switch {
		case !intended:
			// The blast radius. This object is nobody's target, so the flush has no
			// business changing it — in this root or any other.
			//
			// "Appears" means something different under a root this flush CREATED, and reading it
			// as a blast radius would be wrong. spec.placement.useKustomize adopts the folder's
			// existing documents into the root it writes, so every one of them renders for the
			// first time — not because the flush touched the object (it did not touch a byte of
			// those files) but because nothing rendered them before. The check that matters there
			// is that the root builds at all, and it is enforced above.
			if !rc.existedBefore {
				continue
			}
			if !existed || !exists {
				reasons = append(reasons, fmt.Sprintf(
					"the write adds or removes %s/%s in render root %s, which it never set out to write",
					key.kind, key.name, root))
				continue
			}
			if !sameObject(before.Object, after.Object) {
				reasons = append(reasons, fmt.Sprintf(
					"the write also changes what render root %s renders for %s/%s (from %s), "+
						"which it never set out to write",
					root, key.kind, key.name, key.originPath))
			}
		case intent.Removed:
			if exists {
				reasons = append(reasons, fmt.Sprintf(
					"%s/%s was deleted, but render root %s still renders it", key.kind, key.name, root))
			}
		case intent.Unchecked:
			// A sensitive document or a bounded field patch: it is allowed to move, and
			// there is nothing to compare it against. The other cases above still hold it
			// to not disturbing anything else.
		case !exists:
			reasons = append(reasons, fmt.Sprintf(
				"%s/%s was written, but render root %s no longer renders it", key.kind, key.name, root))
		case !rc.rendersAsIntended(after.Object, intent.Desired):
			reasons = append(reasons, fmt.Sprintf(
				"in render root %s, %s/%s (from %s) does not render to the live object after the write",
				root, key.kind, key.name, key.originPath))
		}
	}
	return reasons
}

// rendersAsIntended compares what the folder renders with the live object the write meant to
// mirror, and holds the one place the namespace is allowed not to match.
//
// The relaxation is scoped by the RENDER, not by the setting alone. spec.serializeNamespace: false
// says the artifact does not encode its deployment namespace, so when the render agrees — the
// object comes out with no namespace, because no kustomization in its chain supplies one — the
// difference against a live object in some namespace is the shape working as declared, and every
// other field is still compared.
//
// When the render DOES produce a namespace, some kustomization set one, and that is a concrete
// claim the folder makes: a root declaring `namespace: shop` rendering a live `billing` object is a
// relocation, which is exactly the failure this gate exists to catch. So the namespace is compared
// there whatever the target declared.
//
// Asking the render rather than re-reading the kustomization files is deliberate: the chain can
// have several roots and kustomize decides which transformer wins, so the built output is the only
// answer that cannot disagree with what will actually be applied.
func (rc rootComparison) rendersAsIntended(rendered, desired *unstructured.Unstructured) bool {
	if sameObject(rendered, desired) {
		return true
	}
	if !rc.opts.NamespaceSuppliedDownstream || rendered == nil || desired == nil {
		return false
	}
	if rendered.GetNamespace() != "" {
		return false
	}
	withoutNamespace := desired.DeepCopy()
	withoutNamespace.SetNamespace("")
	return sameObject(rendered, withoutNamespace)
}

func unionKeys(a, b map[chainKey]renderedObject) map[chainKey]struct{} {
	out := make(map[chainKey]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// sameObject compares two rendered/live objects by canonical JSON.
//
// Canonical JSON rather than reflect.DeepEqual on purpose: kustomize hands numbers back as
// Go int where the API machinery uses int64 — measured, and it is why
// unstructured.NestedInt64 reports found=false on a rendered spec.replicas — and a
// comparison that called those two different would refuse every replica write there is.
// json.Marshal also sorts map keys, so this is key-order independent.
func sameObject(a, b *unstructured.Unstructured) bool {
	if a == nil || b == nil {
		return a == b
	}
	left, err := json.Marshal(a.Object)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b.Object)
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

// renderedByKey indexes a render by the document each object came from. The key carries the
// ORIGIN FILE, not just kind/name, so two same-named objects rendered from different source
// files stay distinct. A generated object is keyed by the kustomization that generated it, which
// is also the SourcePath its write intent names, and by its namespace.
func renderedByKey(objects []renderedObject) map[chainKey]renderedObject {
	out := make(map[chainKey]renderedObject, len(objects))
	for _, o := range objects {
		key := chainKey{originPath: o.sourceKey(), kind: o.Object.GetKind(), name: o.Object.GetName()}
		if o.OriginPath == "" {
			key.namespace = o.Object.GetNamespace()
		}
		out[key] = o
	}
	return out
}
