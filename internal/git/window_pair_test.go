// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// Whether two open windows depend on each other, decided by planning (docs/future/commit-window-use-cases.md,
// "How windows find overlap"). This is the reference the graph's selection is held to
// (window_pair_graph_test.go, window_pair_model_test.go).
//
// Two windows may stay open side by side when the order they close in does not matter: whichever
// commits first, each commits the same change, and the branch ends where processing every write
// in queue order would have left it. These tests check that directly, by planning each window over
// the tree the other leaves behind, rather than predicting it from the files a write may touch
// (footprint.go). For every pair they report:
//
//   - whether a window writes a file the other window's plan reads (today's footprint rules
//     would keep such a pair serial);
//   - whether both windows change a file, and whether Git merges their versions of it;
//   - whether each window commits the same change in both orders (its effect on what the
//     GitTargets deploy, object by object);
//   - whether both orders deploy what the queue order deploys, and whether their bytes agree.
//
// A pair is independent when each window's change is the same in both orders and both orders
// deploy what the queue order deploys. Bytes may differ: two creates appended to one file follow
// close order, not arrival order.
//
// The same check answers whether an incoming commit (G6) concerns an open window: plan the window
// over the tree before and after the commit, and compare.

// pairTarget is a GitTarget a window plans for: its folder, and the folder its render reads
// from (spec.path, or the common ancestor of spec.path and the bases it reads).
type pairTarget struct {
	path, renderBase string
	opts             candidateOptions
}

// pairWindow is one open window: the GitTarget it writes for and the writes it collected.
type pairWindow struct {
	name   string
	target pairTarget
	events []Event
}

// queueStep is one write in queue order: window index and event index.
type queueStep struct{ window, event int }

type pairHarness struct {
	t       *testing.T
	w       *BranchWorker
	targets []pairTarget
}

func newPairHarness(t *testing.T, targets ...pairTarget) pairHarness {
	t.Helper()
	return pairHarness{t: t, w: pairWorker(), targets: targets}
}

func pairWorker() *BranchWorker {
	return &BranchWorker{
		contentWriter: newContentWriter(types.SensitiveResourcePolicy{}),
		mapper:        deploymentAndConfigMapMapper(),
	}
}

// plan plans a window's writes as the branch worker commits them: one write per object, the
// last, in the order objects were first written (openWindow.add keys a window by the object's
// path). The queue order plans each write alone, so it commits every write a window replaced.
func (h pairHarness) plan(tree plannedTree, target pairTarget, events []Event) (candidate, error) {
	return h.w.planCandidate(context.Background(), tree, target.path, lastWritePerObject(events), target.opts)
}

// lastWritePerObject keeps the last write of each object, in the order objects were first written.
func lastWritePerObject(events []Event) []Event {
	var order []string
	last := map[string]Event{}
	for _, e := range events {
		key := e.Identifier.String()
		if _, seen := last[key]; !seen {
			order = append(order, key)
		}
		last[key] = e
	}
	out := make([]Event, 0, len(order))
	for _, key := range order {
		out = append(out, last[key])
	}
	return out
}

// view is what the tree deploys: each GitTarget's render, as kustomize builds it from the target's
// render base, keyed by target, and the whole tree's, keyed "tree". The whole tree's view holds
// every render root, so a root no GitTarget names, such as a second overlay of a base a window
// edits, is compared as well.
func (h pairHarness) view(tree plannedTree) map[string]string {
	h.t.Helper()
	whole, err := deployedView(treeFiles(tree))
	require.NoError(h.t, err, "render of the whole tree")
	out := make(map[string]string, len(whole))
	for key, value := range whole {
		out["tree#"+deployedKey(key)] = value
	}
	for _, target := range h.targets {
		var files []manifestedit.FileContent
		for p, content := range tree {
			if !pathWithin(p, target.renderBase) || p == target.renderBase {
				continue
			}
			files = append(files, manifestedit.FileContent{Path: relUnder(target.renderBase, p), Content: content})
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		view, err := deployedView(files)
		require.NoError(h.t, err, "render of %s", target.path)
		writeSubdir := relUnder(target.renderBase, target.path)
		for key, value := range view {
			scope, _, _ := strings.Cut(key, "|")
			if writeSubdir != "" && !pathWithin(scope, writeSubdir) {
				continue // deployed by another target's render, not this one's
			}
			out[target.path+"#"+deployedKey(key)] = value
		}
	}
	return out
}

// deployedKey is a view key as a deployer sees it. A render root's objects keep the root. A plain
// document is keyed by its identity alone, without its file: the GitTarget, a Flux path and an
// Argo CD directory source with recurse each apply every file of their folder, so the same object
// written to another file of the folder deploys the same thing. The view already refuses one
// identity from two files.
func deployedKey(key string) string {
	scope, identity, _ := strings.Cut(key, "|")
	if path.Ext(scope) == ".yaml" || path.Ext(scope) == ".yml" {
		return "files|" + identity
	}
	return key
}

// effect is what changed between two views: the new value of every key that changed, and "" for
// a key that went away.
func effect(before, after map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range after {
		if before[key] != value {
			out[key] = value
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			out[key] = ""
		}
	}
	return out
}

// pairVerdict is what planning both orders found for two windows.
type pairVerdict struct {
	// readsWritten: a window writes a file the other window's plan reads.
	readsWritten bool
	// sharedFiles are the files both windows write; mergeClean is whether Git merges them.
	sharedFiles []string
	mergeClean  bool
	// sameObject: both windows change one deployed object, today's serialization rule.
	sameObject bool
	// sameChangeAB: B commits the same change after A as on the base; sameChangeBA the reverse.
	sameChangeAB, sameChangeBA bool
	// errAB and errBA are a refusal of the second window's plan in that order.
	errAB, errBA error
	// deploysAsQueued: both orders deploy what the queue order deploys.
	deploysAsQueued bool
	// bytesAgree: both orders leave the same bytes; bytesAsQueued: and those of the queue order.
	bytesAgree, bytesAsQueued bool
}

func (v pairVerdict) independent() bool {
	return !v.sameObject && v.sameChangeAB && v.sameChangeBA && v.deploysAsQueued
}

func (v pairVerdict) String() string {
	return fmt.Sprintf("readsWritten=%t sharedFiles=%v mergeClean=%t sameObject=%t sameChange(AB,BA)=(%t,%t) "+
		"deploysAsQueued=%t bytesAgree=%t bytesAsQueued=%t independent=%t errAB=%v errBA=%v",
		v.readsWritten, v.sharedFiles, v.mergeClean, v.sameObject, v.sameChangeAB, v.sameChangeBA,
		v.deploysAsQueued, v.bytesAgree, v.bytesAsQueued, v.independent(), v.errAB, v.errBA)
}

// pair plans windows a and b over base in both orders and in queue order.
func (h pairHarness) pair(base plannedTree, a, b pairWindow, queue []queueStep) pairVerdict {
	h.t.Helper()
	var v pairVerdict
	baseView := h.view(base)

	candA, err := h.plan(base, a.target, a.events)
	require.NoError(h.t, err, "%s alone", a.name)
	candB, err := h.plan(base, b.target, b.events)
	require.NoError(h.t, err, "%s alone", b.name)
	effA, effB := effect(baseView, h.view(candA.tree)), effect(baseView, h.view(candB.tree))

	v.readsWritten = intersects(candA.changed, candB.reads) || intersects(candB.changed, candA.reads)
	v.sharedFiles = intersection(candA.changed, candB.changed)
	v.mergeClean = h.mergeClean(base, candA.tree, candB.tree, v.sharedFiles)
	v.sameObject = intersects(slices.Sorted(maps.Keys(effA)), slices.Sorted(maps.Keys(effB)))

	afterAB, sameAB, errAB := h.second(candA.tree, b, effB)
	afterBA, sameBA, errBA := h.second(candB.tree, a, effA)
	v.sameChangeAB, v.errAB = sameAB, errAB
	v.sameChangeBA, v.errBA = sameBA, errBA

	queued, queueErr := h.queued(base, []pairWindow{a, b}, queue)
	if errAB == nil && errBA == nil && queueErr == nil {
		viewQ := h.view(queued)
		v.deploysAsQueued = maps.Equal(h.view(afterAB), viewQ) && maps.Equal(h.view(afterBA), viewQ)
		v.bytesAgree = treesEqual(afterAB, afterBA)
		v.bytesAsQueued = v.bytesAgree && treesEqual(afterAB, queued)
	}
	return v
}

// second plans w over after, the tree the other window left, and reports whether w then commits
// the change it would commit over the base (want).
func (h pairHarness) second(after plannedTree, w pairWindow, want map[string]string) (plannedTree, bool, error) {
	cand, err := h.plan(after, w.target, w.events)
	if err != nil {
		return nil, false, err
	}
	return cand.tree, maps.Equal(effect(h.view(after), h.view(cand.tree)), want), nil
}

// queued processes every write in queue order, each one planned over the tree the write before it
// left: one commit per write, the reference result.
func (h pairHarness) queued(base plannedTree, windows []pairWindow, queue []queueStep) (plannedTree, error) {
	tree := base
	for _, step := range queue {
		w := windows[step.window]
		cand, err := h.plan(tree, w.target, []Event{w.events[step.event]})
		if err != nil {
			return nil, err
		}
		tree = cand.tree
	}
	return tree, nil
}

// mergeClean asks Git (git merge-file) to merge both windows' versions of every file both write.
func (h pairHarness) mergeClean(base, a, b plannedTree, shared []string) bool {
	h.t.Helper()
	if len(shared) == 0 {
		return true
	}
	if _, err := exec.LookPath("git"); err != nil {
		h.t.Skip("git is needed for the merge check")
	}
	dir := h.t.TempDir()
	for _, p := range shared {
		write := func(name string, tree plannedTree) string {
			full := filepath.Join(dir, name)
			require.NoError(h.t, os.WriteFile(full, tree[p], 0o600))
			return full
		}
		ours, original, theirs := write("a", a), write("base", base), write("b", b)
		cmd := exec.Command("git", "merge-file", "-p", "--quiet", ours, original, theirs)
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			require.ErrorAs(h.t, err, &exit, "git merge-file")
			return false
		}
	}
	return true
}

// influence is what replanning found for an incoming commit and one open window.
type influence struct {
	// readsChanged: the commit changes a file the window's plan reads or writes. It is recorded,
	// not trusted: the reads are the files the plan opened, and they do not include a file whose
	// presence changes how the target is read (a new .gittargetignore, a new kustomization.yaml).
	// The reference therefore replans whatever this says.
	readsChanged bool
	// sameObject: the commit and the window change one deployed object.
	sameObject bool
	// sameChange: replanned over the commit, the window commits the change it would have.
	sameChange bool
	err        error
}

func (i influence) influenced() bool {
	return i.sameObject || !i.sameChange || i.err != nil
}

func (i influence) String() string {
	return fmt.Sprintf("readsChanged=%t sameObject=%t sameChange=%t influenced=%t err=%v",
		i.readsChanged, i.sameObject, i.sameChange, i.influenced(), i.err)
}

// incoming plans w over before and over after, the tree an incoming commit leaves. It replans
// over after unconditionally: as the oracle for the graph's selection it must not share the
// graph's blind spots, and a read set can miss a file that only matters by being there.
func (h pairHarness) incoming(before, after plannedTree, w pairWindow) influence {
	h.t.Helper()
	var out influence
	cand, err := h.plan(before, w.target, w.events)
	require.NoError(h.t, err, "%s alone", w.name)
	beforeView := h.view(before)
	want := effect(beforeView, h.view(cand.tree))
	commitPaths := changedPaths(before, after)
	out.readsChanged = intersects(commitPaths, cand.reads) || intersects(commitPaths, cand.changed)
	commitEffect := effect(beforeView, h.view(after))
	out.sameObject = intersects(slices.Sorted(maps.Keys(commitEffect)), slices.Sorted(maps.Keys(want)))
	_, out.sameChange, out.err = h.second(after, w, want)
	return out
}

func changedPaths(a, b plannedTree) []string {
	var out []string
	for p, content := range b {
		if old, ok := a[p]; !ok || string(old) != string(content) {
			out = append(out, p)
		}
	}
	for p := range a {
		if _, ok := b[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func treesEqual(a, b plannedTree) bool {
	return maps.EqualFunc(a, b, func(x, y []byte) bool { return string(x) == string(y) })
}

func intersects(a, b []string) bool { return len(intersection(a, b)) > 0 }

func intersection(a, b []string) []string {
	set := map[string]struct{}{}
	for _, x := range a {
		set[x] = struct{}{}
	}
	var out []string
	for _, y := range b {
		if _, ok := set[y]; ok {
			out = append(out, y)
			delete(set, y)
		}
	}
	sort.Strings(out)
	return out
}

func withFile(tree plannedTree, p, content string) plannedTree {
	out := maps.Clone(tree)
	out[p] = []byte(content)
	return out
}

// --- Fixtures -------------------------------------------------------------------------------

func configMapWrite(namespace, name string, data map[string]string) Event {
	values := map[string]interface{}{}
	for k, v := range data {
		values[k] = v
	}
	return Event{
		Object: &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": name, "namespace": namespace},
			"data":     values,
		}},
		Identifier: types.ResourceIdentifier{Version: "v1", Resource: "configmaps", Namespace: namespace, Name: name},
		Operation:  "UPDATE",
	}
}

func configMapDoc(namespace, name string, data map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\ndata:\n", name, namespace)
	for _, k := range slices.Sorted(maps.Keys(data)) {
		fmt.Fprintf(&b, "  %s: %s\n", k, data[k])
	}
	return b.String()
}

func deploymentEventIn(namespace, image string) Event {
	event := overlayDeploymentEvent(image)
	event.Object.SetNamespace(namespace)
	event.Identifier.Namespace = namespace
	return event
}

const frontendBaseDeploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: podinfo
          image: ghcr.io/example/podinfo:6.3.0
`

const frontendBaseKustomizationYAML = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - deployment.yaml
`

// frontendOverlayKustomization is the production overlay over ../../base, with or without an images:
// entry that pins the tag.
func frontendOverlayKustomization(pinnedTag string) string {
	k := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: production\n" +
		"resources:\n  - ../../base\n"
	if pinnedTag != "" {
		k += fmt.Sprintf("images:\n  - name: ghcr.io/example/podinfo\n    newTag: %q\n", pinnedTag)
	}
	return k
}

var (
	// The base declares itself namespace-free (spec.serializeNamespace: false), so its one source
	// namespace is not in the bytes, and the overlay's namespace: transformer supplies production.
	frontendBaseTarget = pairTarget{
		path:       "apps/frontend/base",
		renderBase: "apps/frontend/base",
		opts: candidateOptions{namespaces: namespacePolicy{
			Serialize:        new(false),
			SourceNamespaces: []string{"frontend-base"},
		}},
	}
	frontendOverlayTarget = pairTarget{path: "apps/frontend/overlays/production", renderBase: "apps/frontend"}
)

func baseOverlayTree(pinnedTag string) plannedTree {
	return plannedTree{
		"apps/frontend/base/deployment.yaml":                   []byte(frontendBaseDeploymentYAML),
		"apps/frontend/base/kustomization.yaml":                []byte(frontendBaseKustomizationYAML),
		"apps/frontend/overlays/production/kustomization.yaml": []byte(frontendOverlayKustomization(pinnedTag)),
	}
}

// clusterRootOverOverlay is a cluster root that includes the production overlay: the overlay is
// then not a root of the tree, though its GitTarget's writer builds it on its own.
const clusterRootOverOverlay = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
	"resources:\n  - ../../apps/frontend/overlays/production\n"

// baseOverlayUnderClusterTree is baseOverlayTree with clusters/prod including the overlay.
func baseOverlayUnderClusterTree(pinnedTag string) plannedTree {
	return withFile(baseOverlayTree(pinnedTag), "clusters/prod/kustomization.yaml", clusterRootOverOverlay)
}

var (
	teamATarget = pairTarget{path: "teams/a", renderBase: "teams/a"}
	teamBTarget = pairTarget{path: "teams/b", renderBase: "teams/b"}
	webTarget   = pairTarget{path: "apps/web", renderBase: "apps/web"}
)

func twoTeamsTree() plannedTree {
	return plannedTree{
		"teams/a/settings.yaml": []byte(configMapDoc("team-a", "settings", map[string]string{"color": "blue"})),
		"teams/b/settings.yaml": []byte(configMapDoc("team-b", "settings", map[string]string{"color": "blue"})),
	}
}

func kustomizeWebTree() plannedTree {
	return plannedTree{
		"apps/web/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources:\n  - one.yaml\n  - two.yaml\n"),
		"apps/web/one.yaml": []byte(configMapDoc("web", "one", map[string]string{"size": "small"})),
		"apps/web/two.yaml": []byte(configMapDoc("web", "two", map[string]string{"size": "small"})),
	}
}

// --- Window pairs --------------------------------------------------------------------------

// Plain files in two GitTargets: today's footprint proofs already keep these apart; planning agrees.
func TestWindowPair_PlainFilesInTwoTargetsAreIndependent(t *testing.T) {
	h := newPairHarness(t, teamATarget, teamBTarget)
	a := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "settings", map[string]string{"color": "red"})}}
	b := pairWindow{name: "bob", target: teamBTarget,
		events: []Event{configMapWrite("team-b", "settings", map[string]string{"color": "green"})}}

	v := h.pair(twoTeamsTree(), a, b, []queueStep{{0, 0}, {1, 0}})
	t.Log(v)
	assert.False(t, v.readsWritten)
	assert.True(t, v.independent())
	assert.True(t, v.bytesAsQueued)
}

// Two files under one kustomization (G2): every write reads the whole folder, so a read set alone
// keeps them serial, as today. Planned in both orders, each commits the same change.
func TestWindowPair_TwoFilesUnderOneKustomizationAreIndependent(t *testing.T) {
	h := newPairHarness(t, webTarget)
	a := pairWindow{name: "alice", target: webTarget,
		events: []Event{configMapWrite("web", "one", map[string]string{"size": "large"})}}
	b := pairWindow{name: "bob", target: webTarget,
		events: []Event{configMapWrite("web", "two", map[string]string{"size": "medium"})}}

	v := h.pair(kustomizeWebTree(), a, b, []queueStep{{0, 0}, {1, 0}})
	t.Log(v)
	assert.True(t, v.readsWritten, "each plan reads the other's file: a read set alone keeps them serial")
	assert.Empty(t, v.sharedFiles)
	assert.True(t, v.independent())
	assert.True(t, v.bytesAsQueued)
}

// Two documents of one file (G1): both windows write the file, and each edits only its own
// document, so both orders leave the same bytes.
func TestWindowPair_TwoDocumentsOfOneFileAreIndependent(t *testing.T) {
	h := newPairHarness(t, teamATarget)
	tree := plannedTree{"teams/a/all.yaml": []byte(
		configMapDoc("team-a", "x", map[string]string{"color": "blue"}) + "---\n" +
			configMapDoc("team-a", "y", map[string]string{"color": "blue"}))}
	a := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "x", map[string]string{"color": "red"})}}
	b := pairWindow{name: "bob", target: teamATarget,
		events: []Event{configMapWrite("team-a", "y", map[string]string{"color": "green"})}}

	v := h.pair(tree, a, b, []queueStep{{1, 0}, {0, 0}})
	t.Log(v)
	assert.Equal(t, []string{"teams/a/all.yaml"}, v.sharedFiles)
	assert.True(t, v.independent())
	assert.True(t, v.bytesAsQueued)
}

// A base and the overlay that reads it, two GitTargets. The overlay pins the image tag, so the
// base's tag is shadowed: a changed input that leaves the overlay's result unchanged.
func TestWindowPair_OverlayPinningTheBaseTagIsIndependent(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	a := pairWindow{name: "alice (base)", target: frontendBaseTarget,
		events: []Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")}}
	b := pairWindow{name: "bob (overlay)", target: frontendOverlayTarget,
		events: []Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")}}

	v := h.pair(baseOverlayTree("6.4.0"), a, b, []queueStep{{0, 0}, {1, 0}})
	t.Log(v)
	assert.True(t, v.readsWritten, "the overlay reads the base alice writes")
	assert.Empty(t, v.sharedFiles)
	assert.True(t, v.independent(), "the overlay pins the tag, so the base's change does not reach it")
}

// The #505 regression: the overlay does not pin the tag. Bob's later write asks for 6.3.0, which
// is what Git renders before alice's base change, so his window alone changes nothing. If his
// empty commit lands first and alice's base commit after it, the overlay renders 6.5.0: Git sees
// no conflict, and bob's intent is lost. Planned after alice, bob's window must change.
func TestWindowPair_OverlayRelyingOnTheBaseTagDepends(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	a := pairWindow{name: "alice (base)", target: frontendBaseTarget,
		events: []Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")}}
	b := pairWindow{name: "bob (overlay)", target: frontendOverlayTarget,
		events: []Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")}}

	v := h.pair(baseOverlayTree(""), a, b, []queueStep{{0, 0}, {1, 0}})
	t.Log(v)
	assert.Empty(t, v.sharedFiles, "no file in common: a merge sees nothing wrong")
	assert.True(t, v.mergeClean)
	assert.True(t, v.sameChangeBA, "alice's base change is the same whichever goes first")
	assert.False(t, v.sameChangeAB && v.errAB == nil, "after alice, bob's window must change, or refuse")
	assert.False(t, v.independent())

	// Planned after alice, bob's window keeps his 6.3.0 in the overlay, which is what the queue
	// order commits.
	afterA, err := h.plan(baseOverlayTree(""), a.target, a.events)
	require.NoError(t, err)
	afterAB, err := h.plan(afterA.tree, b.target, b.events)
	require.NoError(t, err)
	t.Logf("bob after alice:\n%s", afterAB.tree["apps/frontend/overlays/production/kustomization.yaml"])
	assert.Equal(t, []string{"apps/frontend/overlays/production/kustomization.yaml"}, afterAB.changed)
	assert.Contains(t, string(afterAB.tree["apps/frontend/overlays/production/kustomization.yaml"]), "6.3.0")
}

// Two creates under one kustomization: both append to its resources:, so both write the
// kustomization. Both orders deploy the same objects; the entries follow close order.
func TestWindowPair_TwoCreatesUnderOneKustomizationAreIndependent(t *testing.T) {
	h := newPairHarness(t, webTarget)
	tree := plannedTree{
		"apps/web/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources:\n  - one.yaml\n"),
		"apps/web/one.yaml": []byte(configMapDoc("web", "one", map[string]string{"size": "small"})),
	}
	a := pairWindow{name: "alice", target: webTarget,
		events: []Event{configMapWrite("web", "new-a", map[string]string{"owner": "alice"})}}
	b := pairWindow{name: "bob", target: webTarget,
		events: []Event{configMapWrite("web", "new-b", map[string]string{"owner": "bob"})}}

	v := h.pair(tree, a, b, []queueStep{{0, 0}, {1, 0}})
	t.Log(v)
	assert.Equal(t, []string{"apps/web/kustomization.yaml"}, v.sharedFiles)
	assert.True(t, v.independent(), "both orders deploy both objects")
	assert.False(t, v.bytesAgree, "the resources: entries follow close order")
}

// --- Incoming commits (G6) -------------------------------------------------------------------

// A push to another GitTarget's folder: the window's plan reads nothing it changed.
func TestIncomingCommit_OtherTargetLeavesTheWindowAlone(t *testing.T) {
	h := newPairHarness(t, teamATarget, teamBTarget)
	before := twoTeamsTree()
	after := withFile(before, "teams/b/settings.yaml",
		configMapDoc("team-b", "settings", map[string]string{"color": "red"}))
	w := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.False(t, i.readsChanged)
	assert.False(t, i.influenced())
}

// A push to another file of the window's kustomize folder: the plan read it, and replanned it
// commits the same change.
func TestIncomingCommit_OtherFileOfTheKustomizationLeavesTheWindowAlone(t *testing.T) {
	h := newPairHarness(t, webTarget)
	before := kustomizeWebTree()
	after := withFile(before, "apps/web/two.yaml", configMapDoc("web", "two", map[string]string{"size": "huge"}))
	w := pairWindow{name: "alice", target: webTarget,
		events: []Event{configMapWrite("web", "one", map[string]string{"size": "large"})}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.True(t, i.readsChanged)
	assert.False(t, i.influenced())
}

// A push to the base, under an overlay window that pins the tag the push changes.
func TestIncomingCommit_BaseTagTheOverlayPinsLeavesTheWindowAlone(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	before := baseOverlayTree("6.4.0")
	after := withFile(before, "apps/frontend/base/deployment.yaml",
		strings.Replace(frontendBaseDeploymentYAML, "6.3.0", "6.5.0", 1))
	w := pairWindow{name: "bob (overlay)", target: frontendOverlayTarget,
		events: []Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.True(t, i.readsChanged)
	assert.False(t, i.influenced())
}

// A push to the base, under an overlay window whose write relies on the base's old tag.
func TestIncomingCommit_BaseTagTheOverlayReliesOnChangesTheWindow(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	before := baseOverlayTree("")
	after := withFile(before, "apps/frontend/base/deployment.yaml",
		strings.Replace(frontendBaseDeploymentYAML, "6.3.0", "6.5.0", 1))
	w := pairWindow{name: "bob (overlay)", target: frontendOverlayTarget,
		events: []Event{deploymentEventIn("production", "ghcr.io/example/podinfo:6.3.0")}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.True(t, i.influenced())
}

// A push to the object the window holds.
func TestIncomingCommit_SameObjectChangesTheWindow(t *testing.T) {
	h := newPairHarness(t, teamATarget)
	before := twoTeamsTree()
	after := withFile(before, "teams/a/settings.yaml",
		configMapDoc("team-a", "settings", map[string]string{"color": "blue", "size": "large"}))
	w := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.True(t, i.sameObject)
	assert.True(t, i.influenced())
}

// A push that adds a .gittargetignore hiding the window's file. The window's plan never read the
// ignore file, because it did not exist: only a replan finds that the write is now refused.
func TestIncomingCommit_IgnoreFileHidingTheWindowsFileRefusesIt(t *testing.T) {
	h := newPairHarness(t, teamATarget)
	before := twoTeamsTree()
	after := withFile(before, "teams/a/.gittargetignore", "settings.yaml\n")
	w := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})}}

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.False(t, i.readsChanged, "the read set cannot see a file that did not exist")
	require.Error(t, i.err)
	assert.True(t, i.influenced())
}

// A push that adds a kustomization.yaml listing only the other file of the window's folder. The
// window's plan still edits settings.yaml, which a deployer no longer applies: the write that
// deployed alice's change now deploys nothing, so the commit influences the window.
func TestIncomingCommit_KustomizationLeavingOutTheFileChangesTheWindow(t *testing.T) {
	h := newPairHarness(t, teamATarget)
	before := withFile(twoTeamsTree(), "teams/a/other.yaml",
		configMapDoc("team-a", "other", map[string]string{"color": "blue"}))
	after := withFile(before, "teams/a/kustomization.yaml",
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - other.yaml\n")
	w := pairWindow{name: "alice", target: teamATarget,
		events: []Event{configMapWrite("team-a", "settings", map[string]string{"color": "green"})}}

	cand, err := h.plan(after, w.target, w.events)
	require.NoError(t, err)
	assert.Equal(t, []string{"teams/a/settings.yaml"}, cand.changed, "the plan still edits the unlisted file")
	assert.Empty(t, effect(h.view(after), h.view(cand.tree)), "and the edit deploys nothing")

	i := h.incoming(before, after, w)
	t.Log(i)
	assert.False(t, i.readsChanged, "the read set cannot see a file that did not exist")
	assert.True(t, i.influenced())
}

// The view compares every render root of the tree, not only those of the named GitTargets: a base
// change reaches the staging overlay, which no GitTarget of the harness names.
func TestPlannedView_HoldsRootsNoTargetNames(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	tree := baseOverlayTree("")
	delete(tree, "apps/frontend/overlays/production/kustomization.yaml")
	tree["apps/frontend/overlays/staging/kustomization.yaml"] = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
		"kind: Kustomization\nnamespace: staging\nresources:\n  - ../../base\n")
	cand, err := h.plan(tree, frontendBaseTarget,
		[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")})
	require.NoError(t, err)
	eff := effect(h.view(tree), h.view(cand.tree))
	assert.Contains(t, eff, "tree#apps/frontend/overlays/staging|Deployment.apps|staging|web")
}

// The fan-in of a file counts the render roots of the whole tree, whichever GitTarget's folder they
// are in: a base that one target writes and two overlays read is not edited in place, though no
// root under the base's own folder reads it twice.
func TestPlanCandidate_RefusesABaseTwoOverlaysElsewhereRead(t *testing.T) {
	h := newPairHarness(t, frontendBaseTarget, frontendOverlayTarget)
	tree := baseOverlayTree("")
	_, err := h.plan(
		tree,
		frontendBaseTarget,
		[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")},
	)
	require.NoError(t, err, "one overlay reads the base: a fan-in of one")

	tree["apps/frontend/overlays/staging/kustomization.yaml"] = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
		"kind: Kustomization\nnamespace: staging\nresources:\n  - ../../base\n")
	_, err = h.plan(
		tree,
		frontendBaseTarget,
		[]Event{deploymentEventIn("frontend-base", "ghcr.io/example/podinfo:6.5.0")},
	)
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, manifestanalyzer.IssueWriteFanIn, refused.Issues[0].Kind)
	assert.Equal(t, "deployment.yaml", refused.Issues[0].Path)
}

// --- Isolation and parity ----------------------------------------------------------------------

// A candidate commits what the worktree path commits, and leaves the checkout alone.
func TestPlanCandidate_CommitsWhatTheWorktreeFlushCommits(t *testing.T) {
	writer := newContentWriter(types.SensitiveResourcePolicy{})
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	tree := baseOverlayTree("6.4.0")
	require.NoError(t, materializeTree(root, tree))
	event := deploymentEventIn("production", "ghcr.io/example/podinfo:6.6.0")

	w := &BranchWorker{contentWriter: writer, mapper: deploymentAndConfigMapMapper()}
	cand, err := w.planCandidate(context.Background(), tree, frontendOverlayTarget.path, []Event{event},
		candidateOptions{})
	require.NoError(t, err)
	for p, content := range tree {
		assertFileBytes(t, filepath.Join(root, filepath.FromSlash(p)), string(content), "planning a candidate wrote "+p)
	}

	changed, err := flushAtBase(t, writer, worktree, deploymentAndConfigMapMapper(), frontendOverlayTarget.path, event)
	require.NoError(t, err)
	require.True(t, changed)
	for p, content := range cand.tree {
		assertFileBytes(t, filepath.Join(root, filepath.FromSlash(p)), string(content),
			"candidate and commit differ at "+p)
	}
	assert.Equal(t, []string{path.Join(frontendOverlayTarget.path, "kustomization.yaml")}, cand.changed)
}

// A refused plan is refused as a candidate too.
func TestPlanCandidate_RefusesWhatTheCommitRefuses(t *testing.T) {
	w := pairWorker()
	event := deploymentEventIn("production", "ghcr.io/example/podinfo:6.4.0")
	require.NoError(t, unstructured.SetNestedField(event.Object.Object, "backend",
		"spec", "template", "metadata", "labels", "tier"))
	_, err := w.planCandidate(context.Background(), baseOverlayTree("6.4.0"), frontendOverlayTarget.path,
		[]Event{event}, candidateOptions{})
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused, "an edit of the read-only base is refused")
}

// --- Cost --------------------------------------------------------------------------------------

// BenchmarkPlanCandidate measures one candidate in a folder of n plain files and in
// a kustomize folder of n resources: the cost of a replan, paid per open window a commit touches.
func BenchmarkPlanCandidate(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		for _, kustomize := range []bool{false, true} {
			tree := plannedTree{}
			var resources strings.Builder
			for i := range n {
				name := fmt.Sprintf("cm-%04d", i)
				content := configMapDoc("web", name, map[string]string{"size": "small"})
				tree["apps/web/"+name+".yaml"] = []byte(content)
				fmt.Fprintf(&resources, "  - %s.yaml\n", name)
			}
			if kustomize {
				tree["apps/web/kustomization.yaml"] = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
					"kind: Kustomization\nresources:\n" + resources.String())
			}
			w := pairWorker()
			event := configMapWrite("web", "cm-0000", map[string]string{"size": "large"})
			b.Run(fmt.Sprintf("files=%d/kustomize=%t", n, kustomize), func(b *testing.B) {
				for b.Loop() {
					_, err := w.planCandidate(context.Background(), tree, "apps/web", []Event{event},
						candidateOptions{})
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
