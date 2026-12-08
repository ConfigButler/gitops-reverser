// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Measurements: docs/future/spike/dependency-graph-performance.md.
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

func measureOptions() Options {
	return Options{SelfURLs: []string{measureSelfURL}}
}

// The synthetic repository is a sound fixture: one value change reaches what it changes, both
// overlays and both deployers, and leaves the other apps alone.
func TestMeasureRepo(t *testing.T) {
	files := measureRepo(3, 2, false)
	g := New(files, measureOptions())
	require.Empty(t, g.Gaps())
	after := oneValueChange(files)
	reached, gaps := Reach(changedNodes(files, after), g, New(after, measureOptions()))
	require.Empty(t, gaps)
	assert.Contains(t, reached, "rendered:apps/app-000/staging|ConfigMap||app-000-cm-000")
	assert.Contains(t, reached, "rendered:apps/app-000/production|ConfigMap||app-000-cm-000")
	assert.Contains(t, strings.Join(reached, "\n"), "Kustomization.kustomize.toolkit.fluxcd.io/flux-system/app-000"+
		"|ConfigMap|app-000-staging|app-000-cm-000", "what the staging deployer applies")
	assert.NotContains(t, reached, "rendered:apps/app-000/staging|ConfigMap||app-000-cm-001")
	for _, n := range reached {
		assert.NotContains(t, n, "app-001", "another app is reached")
	}

	multi := measureRepo(1, 3, true)
	traced := 0
	for _, e := range New(multi, measureOptions()).Edges() {
		if e.Evidence == "origin (traced)" {
			traced++
		}
	}
	assert.Equal(t, 6, traced, "three ConfigMaps in one file, traced in each overlay")
}

// Apply re-parses only the file that changed and re-runs the deployers' transforms only for the
// object that changed: one ConfigMap, applied by a staging and a production deployer. The rest is
// taken over as it was, and the result is still the graph New builds.
func TestApply_CarriesWhatTheChangeLeavesAlone(t *testing.T) {
	files := measureRepo(3, 2, false)
	after := oneValueChange(files)
	g := New(files, measureOptions())
	u := g.Apply(Diff(files, after))
	assert.Empty(t, graphDiff(u, New(after, measureOptions())))

	changedFile := "apps/app-000/base/app-000-cm-000.yaml"
	var redrawn []string
	u.st.frags.each(func(ref string, f *frag) {
		if g.st.frags.at(ref) != f && strings.HasPrefix(ref, fragFile) {
			redrawn = append(redrawn, ref)
		}
	})
	assert.Equal(t, []string{fragFile + changedFile}, redrawn, "only the changed file is parsed again")
	assert.Equal(t, 2, u.Work().ObjectsTransformed,
		"the changed ConfigMap, as the staging and the production deployer apply it")
}

// holdsDollar decides whether an object is written out for substitution at all: it must see a "$"
// wherever YAML would show one.
func TestHoldsDollar(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  bool
	}{
		{map[string]any{"data": map[string]any{"a": "plain"}, "n": int64(3), "b": true}, false},
		{map[string]any{"data": map[string]any{"a": "${color}"}}, true},
		{map[string]any{"data": map[string]any{"$key": "x"}}, true},
		{map[string]any{"items": []any{"a", map[string]any{"b": "cost: $5"}}}, true},
		{[]any{nil, 1.5}, false},
	} {
		assert.Equal(t, tc.want, holdsDollar(tc.value), "%v", tc.value)
	}
}

// BenchmarkNew builds the graph of growing repositories.
func BenchmarkNew(b *testing.B) {
	for _, apps := range []int{10, 50, 200} {
		files := measureRepo(apps, 5, false)
		b.Run(fmt.Sprintf("apps=%d", apps), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				New(files, measureOptions())
			}
		})
	}
}

// BenchmarkApply measures what one commit costs once the graph of the tree before it is held:
// naming what changed, building the graph of the tree after it fresh or incrementally, and the
// traversal over both.
func BenchmarkApply(b *testing.B) {
	files := measureRepo(50, 5, false)
	after := oneValueChange(files)
	g := New(files, measureOptions())
	gAfter := New(after, measureOptions())
	b.Run("changed-nodes", func(b *testing.B) {
		for b.Loop() {
			changedNodes(files, after)
		}
	})
	b.Run("graph-after/fresh", func(b *testing.B) {
		for b.Loop() {
			New(after, measureOptions())
		}
	})
	b.Run("graph-after/incremental", func(b *testing.B) {
		forward, back := Diff(files, after), Diff(after, files)
		cur := g
		for b.Loop() {
			cur = cur.Apply(forward).Apply(back)
		}
	})
	b.Run("settle", func(b *testing.B) {
		changed := changedNodes(files, after)
		for b.Loop() {
			Settle(changed, g, gAfter)
		}
	})
}

// TestMeasureGraph prints the table the plan's measurements record. It runs only when
// DEPGRAPH_MEASURE is set: its numbers depend on the machine, and it takes a while. Run it with
// GOMAXPROCS=1 as well: a controller under a CPU limit pays for the garbage collector in latency.
//
// The repository grows while the change stays the same size, so a column that grows with the
// repository is work an update does that its change does not call for.
func TestMeasureGraph(t *testing.T) {
	if os.Getenv("DEPGRAPH_MEASURE") == "" {
		t.Skip("set DEPGRAPH_MEASURE=1 to measure")
	}
	t.Logf("GOMAXPROCS=%d", runtime.GOMAXPROCS(0))
	t.Log("| Apps | Files | Nodes | Edges | Build | Retained heap | Update, value edit | " +
		"Update, deployer edit | Allocated per update | Settle | Today's check, whole tree | Today's check, one app |")
	t.Log("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, apps := range measureSizes(t) {
		t.Log(measureRow(apps, measureRepo(apps, 5, false)))
	}
	for _, multiDoc := range []bool{false, true} {
		files := measureRepo(50, 5, multiDoc)
		start := time.Now()
		New(files, measureOptions())
		t.Logf("traced origins: multiDoc=%t, 50 apps of 5 ConfigMaps: build %s", multiDoc,
			time.Since(start).Round(time.Millisecond))
	}
	t.Log("An incoming value edit, with every staging Kustomization observed as an applier:")
	t.Log("| Apps | Appliers | Candidate | Settle | Incoming | Affected | Scope of the affected |")
	t.Log("| --- | --- | --- | --- | --- | --- | --- |")
	for _, apps := range measureSizes(t) {
		t.Log(measureIncomingRow(apps, measureRepo(apps, 5, false)))
	}
}

// measureIncomingRow times what inspecting one incoming value edit costs the graph: the candidate of
// the tree after it, Settle over both, and Incoming over every observed applier.
func measureIncomingRow(apps int, files []manifestedit.FileContent) string {
	opts := measureOptions()
	for a := range apps {
		app := fmt.Sprintf("app-%03d", a)
		opts.Appliers = append(opts.Appliers, Applier{Kind: "Kustomization", Namespace: "flux-system", Name: app,
			Path: "./apps/" + app + "/staging", Held: true})
	}
	g := New(files, opts)
	after := oneValueChange(files)
	changes := Diff(files, after)
	start := time.Now()
	cand := g.Candidate(changes)
	candidate := time.Since(start)
	changed := g.ChangedNodes(changes)
	start = time.Now()
	reached, _, _ := Settle(changed, g, cand)
	settleTook := time.Since(start)
	start = time.Now()
	answers := Incoming(reached, g, cand)
	incoming := time.Since(start)
	affected, scope := 0, 0
	for _, a := range answers {
		if a.Affected {
			affected++
			scope += len(a.Scope.Nodes)
		}
	}
	return fmt.Sprintf("| %d | %d | %s | %s | %s | %d | %d nodes |", apps, len(opts.Appliers),
		candidate.Round(time.Microsecond), settleTook.Round(time.Microsecond), incoming.Round(time.Microsecond),
		affected, scope)
}

// deployerEdit changes one deployer in the file that declares every app's deployer of a cluster.
func deployerEdit(files []manifestedit.FileContent) []manifestedit.FileContent {
	out := make([]manifestedit.FileContent, len(files))
	copy(out, files)
	for i, f := range out {
		if f.Path == "clusters/staging/apps.yaml" {
			out[i].Content = []byte(strings.Replace(string(f.Content), "app-000-staging", "app-000-stage", 1))
		}
	}
	return out
}

func measureRow(apps int, files []manifestedit.FileContent) string {
	opts := measureOptions()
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
	valueEdit, allocated := medianUpdate(g, files, after)
	deployer, _ := medianUpdate(g, files, deployerEdit(files))
	gAfter := New(after, opts)
	changed := changedNodes(files, after)
	start = time.Now()
	Settle(changed, g, gAfter)
	settleTook := time.Since(start)
	// Today's check grows with the square of the folder: past 200 apps it takes minutes, and is left out.
	today := "-"
	if apps <= wholeTreeCheckApps {
		today = timeRenderCheck(files, after, "").Round(time.Millisecond).String()
	}
	oneApp := timeRenderCheck(files, after, "apps/app-000/")
	runtime.KeepAlive(g)
	return fmt.Sprintf("| %d | %d | %d | %d | %s | %.1f MB | %s | %s | %.0f MB | %s | %s | %s |", apps, len(files),
		len(g.Nodes()), len(g.Edges()), build.Round(time.Millisecond), float64(retained)/(1<<20),
		valueEdit.Round(time.Millisecond), deployer.Round(time.Millisecond), float64(allocated)/(1<<20),
		settleTook.Round(time.Microsecond), today, oneApp.Round(time.Millisecond))
}

// timeRenderCheck times the render verification of a flush (VerifyBatchRenders) over the files
// under prefix, a GitTarget's folder, when every render root of the folder is compared: the answer
// to a gap, which renders every root before and after the write through one renderer per tree.
func timeRenderCheck(before, after []manifestedit.FileContent, prefix string) time.Duration {
	under := func(files []manifestedit.FileContent) []manifestedit.FileContent {
		var out []manifestedit.FileContent
		for _, f := range files {
			if strings.HasPrefix(f.Path, prefix) {
				rel := strings.TrimPrefix(f.Path, prefix)
				out = append(out, manifestedit.FileContent{Path: rel, Content: f.Content})
			}
		}
		return out
	}
	start := time.Now()
	_ = manifestanalyzer.VerifyBatchRenders(under(before), under(after), nil,
		manifestanalyzer.RenderSources{}, manifestanalyzer.VerifyOptions{})
	return time.Since(start)
}

// medianUpdate is the median time of five updates from the tree to the tree after, and what one
// update allocates: the garbage a controller collects for every commit. Each update starts from
// the graph the one before left, as a worker's do: the edit is applied, timed, and undone.
func medianUpdate(prev *Graph, files, after []manifestedit.FileContent) (time.Duration, uint64) {
	const runs = 5
	took := make([]time.Duration, 0, runs)
	var allocated uint64
	forward, back := Diff(files, after), Diff(after, files)
	cur := prev
	for range runs {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		from := ms.TotalAlloc
		start := time.Now()
		next := cur.Apply(forward)
		took = append(took, time.Since(start))
		runtime.ReadMemStats(&ms)
		allocated = ms.TotalAlloc - from
		cur = next.Apply(back)
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	return took[runs/2], allocated
}

// wholeTreeCheckApps is the largest repository TestMeasureGraph times today's whole-tree check on.
const wholeTreeCheckApps = 200

// measureSizes are the repository sizes the measurements run, in apps of nine files each:
// DEPGRAPH_MEASURE_APPS, such as "222,2222" for about 2,000 and 20,000 files, or 10, 50 and 200.
func measureSizes(t *testing.T) []int {
	t.Helper()
	raw := os.Getenv("DEPGRAPH_MEASURE_APPS")
	if raw == "" {
		return []int{10, 50, 200}
	}
	var out []int
	for _, field := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		require.NoError(t, err, "DEPGRAPH_MEASURE_APPS")
		out = append(out, n)
	}
	return out
}

// TestMeasureBuildMemory prints what a fresh build costs in memory: what the graph keeps, what the
// build allocates on the way, the heap's peak, and the collector's work; once for one build, and
// once for three at a time, as three branch workers starting together build theirs
// (DEPGRAPH_MEASURE_ONE_BUILD=1 leaves the three out). It runs only when DEPGRAPH_MEASURE is set.
// Run it with GOMAXPROCS=1 as well, and with GOMEMLIMIT to see a soft limit hold the peak.
func TestMeasureBuildMemory(t *testing.T) {
	if os.Getenv("DEPGRAPH_MEASURE") == "" {
		t.Skip("set DEPGRAPH_MEASURE=1 to measure")
	}
	t.Logf("GOMAXPROCS=%d GOMEMLIMIT=%q", runtime.GOMAXPROCS(0), os.Getenv("GOMEMLIMIT"))
	t.Log("| Apps | Files | Builds at a time | Build | Retained heap | Allocated | Peak heap | GC cycles | GC pause |")
	t.Log("| --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, apps := range measureSizes(t) {
		files := measureRepo(apps, 5, false)
		parallels := []int{1, 3}
		if os.Getenv("DEPGRAPH_MEASURE_ONE_BUILD") != "" {
			parallels = parallels[:1]
		}
		for _, parallel := range parallels {
			t.Log(measureBuilds(apps, files, parallel))
		}
	}
}

// measureBuilds builds the graph of files parallel times at once, and keeps every one.
func measureBuilds(apps int, files []manifestedit.FileContent, parallel int) string {
	graphs := make([]*Graph, parallel)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	peak := peakHeapDuring(func() {
		var wg sync.WaitGroup
		for i := range graphs {
			wg.Go(func() { graphs[i] = New(files, measureOptions()) })
		}
		wg.Wait()
	})
	took := time.Since(start)
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	runtime.GC()
	var held runtime.MemStats
	runtime.ReadMemStats(&held)
	runtime.KeepAlive(graphs)
	mb := func(b float64) float64 { return b / (1 << 20) }
	return fmt.Sprintf("| %d | %d | %d | %s | %.0f MB | %.0f MB | %.0f MB | %d | %s |", apps, len(files), parallel,
		took.Round(time.Millisecond), mb(float64(held.HeapAlloc)-float64(before.HeapAlloc)),
		mb(float64(after.TotalAlloc-before.TotalAlloc)), mb(float64(peak)), after.NumGC-before.NumGC,
		time.Duration(after.PauseTotalNs-before.PauseTotalNs).Round(time.Microsecond))
}

// peakHeapDuring runs fn and returns the largest heap it saw, in bytes: the heap's objects, live
// and not yet collected, sampled every millisecond.
func peakHeapDuring(fn func()) uint64 {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	var peak uint64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			metrics.Read(sample)
			peak = max(peak, sample[0].Value.Uint64())
			select {
			case <-done:
				return
			case <-tick.C:
			}
		}
	})
	fn()
	close(done)
	wg.Wait()
	return peak
}
