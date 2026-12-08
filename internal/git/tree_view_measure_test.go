// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// TestMeasureCheckoutView prints what the worker's view costs on the path production takes: the
// graph built from a Git repository's objects and index, a commit's change caught up through the
// index, the index compared when nothing changed, and one folder's scan. The repository is shaped
// like the dependency graph's measurements (internal/depgraph/measure_test.go): per app a base of a
// Deployment and five ConfigMaps, a staging and a production overlay, and a Flux Kustomization per
// cluster. It runs only when DEPGRAPH_MEASURE is set; DEPGRAPH_MEASURE_APPS picks the sizes.
func TestMeasureCheckoutView(t *testing.T) {
	if os.Getenv("DEPGRAPH_MEASURE") == "" {
		t.Skip("set DEPGRAPH_MEASURE=1 to measure")
	}
	sizes := []int{10, 222}
	if raw := os.Getenv("DEPGRAPH_MEASURE_APPS"); raw != "" {
		sizes = nil
		for _, field := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(field))
			require.NoError(t, err)
			sizes = append(sizes, n)
		}
	}
	t.Logf("GOMAXPROCS=%d", runtime.GOMAXPROCS(0))
	t.Log("| Apps | Files | First view | Retained heap | Edit caught up | Index unchanged | Scan of one app |")
	t.Log("| --- | --- | --- | --- | --- | --- | --- |")
	for _, apps := range sizes {
		t.Log(measureCheckoutView(t, apps))
	}
	t.Log("A push of one value edit, inspected without a reset, every staging Kustomization held by a claim:")
	t.Log("| Apps | Read the move | Inspect | Of which Incoming | Affected | Window check |")
	t.Log("| --- | --- | --- | --- | --- | --- |")
	for _, apps := range sizes {
		t.Log(measureInspection(t, apps))
	}
}

// measureInspection times one inspection of a pushed value edit on the path a push hint takes: the
// move read from the repository's objects, its touch over the checkout's view (which holds the tree
// before the push), and every claim's applier judged; and one window checked against it.
func measureInspection(t *testing.T, apps int) string {
	t.Helper()
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	require.NoError(t, materializeTree(root, measureTree(apps)))
	stageWorktree(t, worktree)
	sign := &gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com"}}
	from, err := worktree.Commit("seed", sign)
	require.NoError(t, err)
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)

	w := pairWorker()
	w.repo = RepoIdentity{URL: "https://example.org/monorepo.git"}
	held := map[ApplierClaimRef]*depgraph.Applier{}
	for a := range apps {
		app := fmt.Sprintf("app-%03d", a)
		applier := depgraph.Applier{Kind: "Kustomization", Namespace: "flux-system", Name: app,
			Path: "./apps/" + app + "/staging", Held: true}
		w.appliers = append(w.appliers, applier)
		held[ApplierClaimRef{Kind: "FluxClaim", Namespace: app, Name: app}] = &applier
	}
	view, err := w.checkoutView(repo)
	require.NoError(t, err)

	edited := "apps/app-000/base/cm-0.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(root, edited),
		[]byte(configMapDoc("app-000", "cm-0", map[string]string{"color": "red"})), 0o600))
	_, err = worktree.Add(edited)
	require.NoError(t, err)
	to, err := worktree.Commit("the push", sign)
	require.NoError(t, err)

	start := time.Now()
	delta, err := incomingChangesIn(repo, from.String(), to.String())
	require.NoError(t, err)
	read := time.Since(start)
	start = time.Now()
	in := inspectDeltas(view, []incomingDelta{delta}, held, nil)
	inspect := time.Since(start)
	require.Empty(t, in.coarse)
	t1 := in.touches[0]
	start = time.Now()
	depgraph.Incoming(sortedKeys(t1.reaches), t1.before, t1.after)
	incoming := time.Since(start)

	window := w.planTouch(view, ResolvedTargetMetadata{Name: "app-001", Namespace: "apps", Path: "apps/app-001/base"},
		[]Event{configMapWrite("app-001", "cm-0", map[string]string{"color": "green"})}, viewRevision{})
	window.objects = []string{depgraph.ObjectIdentity("v1", "ConfigMap", "app-001", "cm-0")}
	start = time.Now()
	_, closes := in.closes(window)
	check := time.Since(start)
	require.False(t, closes, "a push to app-000 leaves app-001's window open")
	return fmt.Sprintf("| %d | %s | %s | %s | %d | %s |", apps, read.Round(time.Microsecond),
		inspect.Round(time.Millisecond), incoming.Round(time.Microsecond), len(in.held),
		check.Round(time.Microsecond))
}

// measureSelfURL is the URL of the measured worker's repository.
const measureSelfURL = "https://example.org/monorepo.git"

func measureCheckoutView(t *testing.T, apps int) string {
	t.Helper()
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	tree := measureTree(apps)
	require.NoError(t, materializeTree(root, tree))
	stageWorktree(t, worktree)
	_, err := worktree.Commit(
		"seed",
		&gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com"}},
	)
	require.NoError(t, err)
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)

	w := &BranchWorker{repo: RepoIdentity{URL: measureSelfURL}}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	view, err := w.checkoutView(repo)
	require.NoError(t, err)
	first := time.Since(start)
	runtime.GC()
	var held runtime.MemStats
	runtime.ReadMemStats(&held)
	require.Empty(t, view.graph.Gaps(), "every Kustomization of the measured tree is bound and builds")

	edited := "apps/app-000/base/cm-0.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(root, edited),
		[]byte(configMapDoc("app-000", "cm-0", map[string]string{"color": "red"})), 0o600))
	_, err = worktree.Add(edited)
	require.NoError(t, err)
	start = time.Now()
	view, err = w.checkoutView(repo)
	require.NoError(t, err)
	edit := time.Since(start)

	start = time.Now()
	_, err = w.checkoutView(repo)
	require.NoError(t, err)
	unchanged := time.Since(start)

	start = time.Now()
	_, err = scanRenderScope(view, "apps/app-000/production", nil)
	require.NoError(t, err)
	scan := time.Since(start)

	return fmt.Sprintf("| %d | %d | %s | %.0f MB | %s | %s | %s |", apps, len(tree),
		first.Round(time.Millisecond), float64(int64(held.HeapAlloc)-int64(before.HeapAlloc))/(1<<20),
		edit.Round(time.Millisecond), unchanged.Round(time.Millisecond), scan.Round(time.Microsecond))
}

// measureTree is the measured repository: apps apps, nine files each, and four files per cluster.
// Each cluster declares the GitRepository its Kustomizations name, at measureSelfURL, as Flux's
// bootstrap does, so every Kustomization is bound and its build is part of what is measured.
func measureTree(apps int) plannedTree {
	const kust = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	tree := plannedTree{}
	for _, env := range []string{"staging", "production"} {
		tree["clusters/"+env+"/flux-system/kustomization.yaml"] = []byte(kust + "resources: [sync.yaml]\n")
		tree["clusters/"+env+"/flux-system/sync.yaml"] = []byte("apiVersion: source.toolkit.fluxcd.io/v1\n" +
			"kind: GitRepository\nmetadata:\n  name: flux-system\n  namespace: flux-system\nspec:\n  url: " +
			measureSelfURL + "\n---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n" +
			"metadata:\n  name: flux-system\n  namespace: flux-system\nspec:\n  path: ./clusters/" + env +
			"\n  sourceRef:\n    kind: GitRepository\n    name: flux-system\n")
		var deployers []string
		for a := range apps {
			app := fmt.Sprintf("app-%03d", a)
			deployers = append(deployers, "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n"+
				"metadata:\n  name: "+app+"\n  namespace: flux-system\nspec:\n  path: ./apps/"+app+"/"+env+
				"\n  sourceRef:\n    kind: GitRepository\n    name: flux-system\n  targetNamespace: "+app+"-"+env+"\n")
		}
		tree["clusters/"+env+"/apps.yaml"] = []byte(strings.Join(deployers, "---\n"))
		tree["clusters/"+env+"/kustomization.yaml"] = []byte(kust + "resources: [flux-system, apps.yaml]\n")
	}
	for a := range apps {
		app := fmt.Sprintf("app-%03d", a)
		base := "apps/" + app + "/base/"
		resources := []string{"deployment.yaml"}
		tree[base+"deployment.yaml"] = []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + app +
			"\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: app:1\n")
		for i := range 5 {
			name := fmt.Sprintf("cm-%d", i)
			tree[base+name+".yaml"] = []byte(configMapDoc(app, name, map[string]string{"color": "blue"}))
			resources = append(resources, name+".yaml")
		}
		tree[base+"kustomization.yaml"] = []byte(kust + "resources: [" + strings.Join(resources, ", ") + "]\n")
		tree["apps/"+app+"/staging/kustomization.yaml"] = []byte(kust + "resources: [../base]\n")
		tree["apps/"+app+"/production/kustomization.yaml"] = []byte(kust + "resources: [../base]\n" +
			"images:\n- name: app\n  newTag: \"2\"\n")
	}
	return tree
}
