// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	kustypes "sigs.k8s.io/kustomize/api/types"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// What a build reads, two ways. The graph lists a kustomization's file-bearing fields by hand
// (kustomizationReads), and it also draws what kustomize recorded reading while it built
// (addRecordedReads). The recorded edges make a forgotten field harmless where the graph renders;
// these tests make it visible, so the list does not silently rot behind the safety net.

// TestKustomizationFieldsClassified fails on a field of kustomize's Kustomization type that is
// neither listed as naming files nor as naming none: a field kustomize adds must be classified.
func TestKustomizationFieldsClassified(t *testing.T) {
	reads, none := kustomizationFields()
	known := setOf(append(append([]string(nil), reads...), none...))
	var fields func(reflect.Type)
	fields = func(typ reflect.Type) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if tag == "" && f.Anonymous {
				fields(f.Type)
				continue
			}
			_, ok := known[tag]
			assert.True(t, ok, "kustomization field %q is not classified in kustomizationFields", tag)
		}
	}
	fields(reflect.TypeOf(kustypes.Kustomization{}))
}

// TestRecordedReadsAreListed builds every render target of every corpus fixture and every
// scenario tree, and requires each file kustomize read to be an input the graph's own list draws.
func TestRecordedReadsAreListed(t *testing.T) {
	for _, p := range recordedReadProblems(t) {
		t.Error(p)
	}
}

// recordedReadProblems lists every file a build read that the graph's hand-written inputs miss.
func recordedReadProblems(t testing.TB) []string {
	t.Helper()
	var problems []string
	check := func(name string, files []manifestedit.FileContent) {
		g := New(files, Options{})
		r := manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{
			NotABuild: func(_ string, content []byte) bool { return isFluxKustomizationCR(content) },
		})
		for _, dir := range r.RenderTargets() {
			reads, err := r.Reads(dir)
			if err != nil {
				continue
			}
			listed := listedInputs(g, string(KindBuild)+":"+dir)
			for _, f := range reads.Files {
				if _, ok := listed[string(KindFile)+":"+f]; !ok {
					problems = append(
						problems,
						fmt.Sprintf("%s: build %s read %s, which no listed field names", name, dir, f),
					)
				}
			}
		}
	}
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	for _, dir := range dirsAtDepth(t, root, 2) {
		files, err := ReadTreeFiles(os.DirFS(dir))
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, dir)
		check(filepath.ToSlash(rel), files)
	}
	for _, sc := range loadScenarios(t) {
		tree := sc.tree
		check(sc.name, scenarioFiles(tree))
		for i, c := range sc.commits {
			tree = applyCommit(tree, c)
			check(fmt.Sprintf("%s commit %d", sc.name, i+1), scenarioFiles(tree))
		}
	}
	return problems
}

// listedInputs walks back from a build over every edge but the recorded ones: what the graph's own
// list of fields says the build reads.
func listedInputs(g *Graph, build string) map[string]struct{} {
	seen := map[string]struct{}{build: {}}
	queue := []string{build}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, i := range g.in[cur] {
			e := g.Edges[i]
			if strings.Contains(e.Evidence, "(recorded)") || g.Nodes[e.From] == KindDeployer {
				continue
			}
			if _, ok := seen[e.From]; !ok {
				seen[e.From] = struct{}{}
				queue = append(queue, e.From)
			}
		}
	}
	return seen
}
