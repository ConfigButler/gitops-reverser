// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The graph is drawn by pieces and kept in persistent maps (drawing.go, pmap.go): an update shares
// what it leaves alone with the graph before. These tests hold what that sharing must not break.

// A map an update started from keeps every key and value it had, however many updates follow.
func TestPmap_EveryVersionKeepsWhatItHeld(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	type version struct {
		m    pmap[int]
		want map[string]int
	}
	var m pmap[int]
	want := map[string]int{}
	var versions []version
	for i := range 20000 {
		k := fmt.Sprintf("k%d", r.Intn(3000))
		if r.Intn(3) == 0 {
			m = m.del(k)
			delete(want, k)
		} else {
			m = m.set(k, i)
			want[k] = i
		}
		if i%500 == 0 {
			kept := make(map[string]int, len(want))
			for k, v := range want {
				kept[k] = v
			}
			versions = append(versions, version{m, kept})
		}
	}
	for i, v := range versions {
		require.Equal(t, len(v.want), v.m.len(), "version %d", i)
		got := map[string]int{}
		v.m.each(func(k string, val int) { got[k] = val })
		require.Equal(t, v.want, got, "version %d", i)
		for k, val := range v.want {
			at, ok := v.m.get(k)
			require.True(t, ok, "version %d: %s", i, k)
			require.Equal(t, val, at, "version %d: %s", i, k)
		}
	}
}

// Other options draw again only what the options decide, and give the graph New builds under them:
// a GitTarget added or moved, and the URLs that address the tree.
func TestWithOptions_IsTheGraphNewBuildsUnderThem(t *testing.T) {
	files := coverageFiles(queryTree())
	before := queryOptions()
	g := New(files, before)
	snapshot := graphDiff(g, New(files, before))
	require.Empty(t, snapshot)

	moved := queryOptions()
	moved.Targets = append(moved.Targets[:0:0], Target{Name: "web", Path: "apps/web/production"},
		Target{Name: "everything", Path: "."})
	unbound := queryOptions()
	unbound.SelfURLs = nil
	for name, opts := range map[string]Options{"targets": moved, "self URLs": unbound} {
		t.Run(name, func(t *testing.T) {
			after := g.WithOptions(opts)
			assert.Empty(t, graphDiff(after, New(files, opts)))
			assert.Zero(t, after.Work().FilesParsed, "no file is parsed again")
			assert.Empty(t, graphDiff(g, New(files, before)), "the graph before is as it was")
		})
	}
	assert.Same(t, g, g.WithOptions(queryOptions()), "the same options change nothing")
}

// A graph is read on other goroutines (the GUI queries) while the worker builds the next one from
// it. The reads see the graph as it was, and so does every later read.
func TestApply_ReadingWhileTheNextGraphIsBuilt(t *testing.T) {
	tree := queryTree()
	files := coverageFiles(tree)
	g := New(files, queryOptions())
	want := New(files, queryOptions())

	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				Reach([]string{"doc:apps/web/base/config.yaml#ConfigMap/web-config"}, g)
				g.ReadScope("staging")
				g.RenderRootsReading("apps/web/base/config.yaml")
				_ = g.Edges()
			}
		}()
	}
	for i := range 20 {
		next := g.Apply([]Change{{
			Path:    "apps/web/base/config.yaml",
			Content: []byte(coverageConfigMap("web-config", "", fmt.Sprintf("color-%d", i))),
		}})
		require.NotSame(t, g, next)
	}
	close(stop)
	readers.Wait()
	assert.Empty(t, graphDiff(g, want), "the graph the updates started from changed")
}
