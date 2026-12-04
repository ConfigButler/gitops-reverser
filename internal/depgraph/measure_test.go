// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Measurements: docs/future/spike-2-0-dependency-graph.md, Next item 5 (step 4).
//
// A synthetic repository shaped like the corpus's Flux monorepo, scaled up: every app has a base
// read by a staging and a production overlay (the production one pins the image tag), and each
// cluster folder holds a Flux Kustomization per app, with a targetNamespace and an inline
// variable. multiDoc puts an app's ConfigMaps in one file, so each overlay build traces origins
// with a second, dyed render.

const measureSelfURL = "https://example.org/monorepo.git"

// measureRepo builds the synthetic tree: apps apps of perApp ConfigMaps each.
func measureRepo(apps, perApp int, multiDoc bool) []manifestedit.FileContent {
	tree := map[string]string{}
	for _, env := range []string{"staging", "production"} {
		tree["clusters/"+env+"/kustomization.yaml"] = coverageKustomization + "resources: [flux-system, apps.yaml]\n"
		tree["clusters/"+env+"/flux-system/kustomization.yaml"] = coverageKustomization + "resources: [sync.yaml]\n"
		tree["clusters/"+env+"/flux-system/sync.yaml"] = "apiVersion: source.toolkit.fluxcd.io/v1\n" +
			"kind: GitRepository\nmetadata:\n  name: flux-system\n  namespace: flux-system\nspec:\n  url: " +
			measureSelfURL + "\n---\n" + fluxKustomizationYAML("flux-system", "./clusters/"+env, "")
		var deployers []string
		for a := range apps {
			app := fmt.Sprintf("app-%03d", a)
			deployers = append(deployers, fluxKustomizationYAML(app, "./apps/"+app+"/"+env, app+"-"+env))
		}
		tree["clusters/"+env+"/apps.yaml"] = strings.Join(deployers, "---\n")
	}
	for a := range apps {
		addMeasureApp(tree, fmt.Sprintf("app-%03d", a), perApp, multiDoc)
	}
	return coverageFiles(tree)
}

func addMeasureApp(tree map[string]string, app string, perApp int, multiDoc bool) {
	base := "apps/" + app + "/base"
	resources := []string{"deployment.yaml"}
	tree[base+"/deployment.yaml"] = coverageDeployment(app, app+"-cm-000")
	var all []string
	for i := range perApp {
		name := fmt.Sprintf("%s-cm-%03d", app, i)
		doc := coverageConfigMap(name, "", "${color}")
		if multiDoc {
			all = append(all, doc)
			continue
		}
		tree[base+"/"+name+".yaml"] = doc
		resources = append(resources, name+".yaml")
	}
	if multiDoc {
		tree[base+"/configmaps.yaml"] = strings.Join(all, "---\n")
		resources = append(resources, "configmaps.yaml")
	}
	tree[base+"/kustomization.yaml"] = coverageKustomization + "resources: [" + strings.Join(resources, ", ") + "]\n"
	tree["apps/"+app+"/staging/kustomization.yaml"] = coverageKustomization + "resources: [../base]\n"
	tree["apps/"+app+"/production/kustomization.yaml"] = coverageKustomization + "resources: [../base]\n" +
		"images:\n- name: app\n  newTag: \"2\"\n"
}

func fluxKustomizationYAML(name, path, targetNamespace string) string {
	out := "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " + name +
		"\n  namespace: flux-system\nspec:\n  path: " + path + "\n  sourceRef:\n    kind: GitRepository\n" +
		"    name: flux-system\n"
	if targetNamespace != "" {
		out += "  targetNamespace: " + targetNamespace + "\n  postBuild:\n    substitute:\n      color: blue\n"
	}
	return out
}

// oneValueChange changes one ConfigMap of the first app's base: the commit an update replays.
func oneValueChange(files []manifestedit.FileContent) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, len(files))
	copy(out, files)
	for i, f := range out {
		if strings.HasPrefix(f.Path, "apps/app-000/base/") && strings.Contains(string(f.Content), "app-000-cm-000") &&
			!strings.HasSuffix(f.Path, "deployment.yaml") && !strings.HasSuffix(f.Path, "kustomization.yaml") {
			out[i].Content = []byte(strings.Replace(string(f.Content), "${color}", "${tone}", 1))
			return out
		}
	}
	return out
}

func measureOptions(structureOnly bool) Options {
	return Options{SelfURLs: []string{measureSelfURL}, StructureOnly: structureOnly}
}

// The synthetic repository is a sound fixture: one value change reaches what it changes, both
// overlays and both deployers, and leaves the other apps alone.
func TestMeasureRepo(t *testing.T) {
	files := measureRepo(3, 2, false)
	g := New(files, measureOptions(false))
	require.Empty(t, g.Gaps)
	after := oneValueChange(files)
	reached, gaps := Reach(ChangedNodes(files, after), g, New(after, measureOptions(false)))
	require.Empty(t, gaps)
	assert.Contains(t, reached, "rendered:apps/app-000/staging|ConfigMap||app-000-cm-000")
	assert.Contains(t, reached, "rendered:apps/app-000/production|ConfigMap||app-000-cm-000")
	assert.Contains(t, reached,
		"deployer:clusters/staging/apps.yaml#Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app-000")
	assert.NotContains(t, reached, "rendered:apps/app-000/staging|ConfigMap||app-000-cm-001")
	for _, n := range reached {
		assert.NotContains(t, n, "app-001", "another app is reached")
	}

	multi := measureRepo(1, 3, true)
	traced := 0
	for _, e := range New(multi, measureOptions(false)).Edges {
		if e.Evidence == "origin (traced)" {
			traced++
		}
	}
	assert.Equal(t, 6, traced, "three ConfigMaps in one file, traced in each overlay")
}

// BenchmarkNew builds the graph of growing repositories, with and without renders.
func BenchmarkNew(b *testing.B) {
	for _, apps := range []int{10, 50, 200} {
		files := measureRepo(apps, 5, false)
		for _, structureOnly := range []bool{true, false} {
			b.Run(fmt.Sprintf("apps=%d/structure-only=%t", apps, structureOnly), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					New(files, measureOptions(structureOnly))
				}
			})
		}
	}
}

// BenchmarkUpdate measures what one commit costs once the graph of the tree before it is held:
// naming what changed, building the graph of the tree after it, and the traversal over both.
func BenchmarkUpdate(b *testing.B) {
	files := measureRepo(50, 5, false)
	after := oneValueChange(files)
	for _, structureOnly := range []bool{true, false} {
		g := New(files, measureOptions(structureOnly))
		gAfter := New(after, measureOptions(structureOnly))
		b.Run(fmt.Sprintf("changed-nodes/structure-only=%t", structureOnly), func(b *testing.B) {
			for b.Loop() {
				ChangedNodes(files, after)
			}
		})
		b.Run(fmt.Sprintf("reach/structure-only=%t", structureOnly), func(b *testing.B) {
			changed := ChangedNodes(files, after)
			for b.Loop() {
				Reach(changed, g, gAfter)
			}
		})
	}
}

// TestMeasureGraph prints the table the plan's measurements record. It runs only when
// DEPGRAPH_MEASURE is set: its numbers depend on the machine, and it takes a while.
func TestMeasureGraph(t *testing.T) {
	if os.Getenv("DEPGRAPH_MEASURE") == "" {
		t.Skip("set DEPGRAPH_MEASURE=1 to measure")
	}
	t.Log("| Apps | Files | Mode | Nodes | Edges | Build | Retained heap | Update: changed nodes | " +
		"Update: graph after | Update: reach |")
	t.Log("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, apps := range []int{10, 50, 200} {
		files := measureRepo(apps, 5, false)
		for _, structureOnly := range []bool{true, false} {
			t.Log(measureRow(apps, files, structureOnly))
		}
	}
	for _, multiDoc := range []bool{false, true} {
		files := measureRepo(50, 5, multiDoc)
		start := time.Now()
		New(files, measureOptions(false))
		t.Logf("traced origins: multiDoc=%t, 50 apps of 5 ConfigMaps: build %s", multiDoc,
			time.Since(start).Round(time.Millisecond))
	}
}

func measureRow(apps int, files []manifestedit.FileContent, structureOnly bool) string {
	opts := measureOptions(structureOnly)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	g := New(files, opts)
	build := time.Since(start)
	runtime.GC()
	var held runtime.MemStats
	runtime.ReadMemStats(&held)
	retained := int64(held.HeapAlloc) - int64(before.HeapAlloc)

	after := oneValueChange(files)
	start = time.Now()
	changed := ChangedNodes(files, after)
	changedTook := time.Since(start)
	start = time.Now()
	gAfter := New(after, opts)
	afterTook := time.Since(start)
	start = time.Now()
	Reach(changed, g, gAfter)
	reachTook := time.Since(start)
	runtime.KeepAlive(g)

	mode := "rendered"
	if structureOnly {
		mode = "structure only"
	}
	return fmt.Sprintf("| %d | %d | %s | %d | %d | %s | %.1f MB | %s | %s | %s |", apps, len(files), mode,
		len(g.Nodes), len(g.Edges), build.Round(time.Millisecond), float64(retained)/(1<<20),
		changedTook.Round(time.Microsecond), afterTook.Round(time.Millisecond), reachTook.Round(time.Microsecond))
}
