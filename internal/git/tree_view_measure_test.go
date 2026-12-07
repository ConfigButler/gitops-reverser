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
	_, err = scanRenderScope(view, "apps/app-000/production")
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
