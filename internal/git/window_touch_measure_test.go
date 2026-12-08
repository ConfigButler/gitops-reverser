// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"maps"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
)

// TestMeasureWindowPlan prints what window admission pays per open window: one window's plan, made in
// memory over the view, with its candidate and what it reaches (planTouch), for a GitTarget of 100
// resources, in plain files and under one kustomization, inside repositories of growing size
// (measureTree). Every admission after a commit plans each open window once more, so this is the cost
// per open window per commit. It runs only when DEPGRAPH_MEASURE is set; DEPGRAPH_MEASURE_APPS picks
// the sizes of the repository around the GitTarget.
func TestMeasureWindowPlan(t *testing.T) {
	if os.Getenv("DEPGRAPH_MEASURE") == "" {
		t.Skip("set DEPGRAPH_MEASURE=1 to measure")
	}
	sizes := []int{0, 222}
	if raw := os.Getenv("DEPGRAPH_MEASURE_APPS"); raw != "" {
		sizes = []int{0}
		for _, field := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(field))
			require.NoError(t, err)
			sizes = append(sizes, n)
		}
	}
	t.Logf("GOMAXPROCS=%d", runtime.GOMAXPROCS(0))
	t.Log(
		"| Apps around | Layout of the 100 resources | One window's plan | Of which the candidate and reach | Pairs checked, 20 windows |",
	)
	t.Log("| --- | --- | --- | --- | --- |")
	for _, apps := range sizes {
		for _, kustomized := range []bool{false, true} {
			t.Log(measureWindowPlan(t, apps, kustomized))
		}
	}
}

func measureWindowPlan(t *testing.T, apps int, kustomized bool) string {
	t.Helper()
	const resources = 100
	tree := plannedTree{}
	if apps > 0 {
		tree = measureTree(apps)
	}
	var entries []string
	for i := range resources {
		name := fmt.Sprintf("cm-%03d", i)
		tree["team/"+name+".yaml"] = []byte(configMapDoc("team", name, map[string]string{"color": "blue"}))
		entries = append(entries, name+".yaml")
	}
	layout := "plain files"
	if kustomized {
		layout = "one kustomization"
		tree["team/kustomization.yaml"] = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nresources: [" + strings.Join(entries, ", ") + "]\n")
	}
	target := pairTarget{path: "team"}
	opts := graphOptions([]pairTarget{target})
	view := &treeView{graph: depgraph.New(treeFiles(maps.Clone(tree)), opts)}
	w := pairWorker()
	w.mapper = deploymentAndConfigMapMapper()
	md := target.metadata()

	const windows = 20
	touches := make([]*touch, 0, windows)
	var planned, whole time.Duration
	for i := range windows {
		events := []Event{configMapWrite("team", fmt.Sprintf("cm-%03d", i*5), map[string]string{"color": "red"})}
		start := time.Now()
		changes, err := w.plannedChanges(view, md, events)
		require.NoError(t, err)
		require.NotEmpty(t, changes)
		planned += time.Since(start)
		start = time.Now()
		touches = append(touches, w.planTouch(view, md, events, viewRevision{}))
		whole += time.Since(start)
	}
	start := time.Now()
	for i := range touches {
		for j := i + 1; j < len(touches); j++ {
			_, dependent := dependenceOf(touches[i], touches[j])
			require.False(t, dependent, "windows %d and %d edit two documents apart", i, j)
		}
	}
	pairs := time.Since(start)
	// planTouch makes the plan again, then the candidate and its reach: what is left is theirs.
	return fmt.Sprintf("| %d | %s | %s | %s | %s |", apps, layout,
		(whole / windows).Round(10*time.Microsecond),
		((whole - planned) / windows).Round(10*time.Microsecond),
		pairs.Round(10*time.Microsecond))
}
