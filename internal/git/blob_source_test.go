// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// committedTree commits tree to a new repository and opens it, as a worker opens its checkout.
func committedTree(t *testing.T, tree plannedTree) *gogit.Repository {
	t.Helper()
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	require.NoError(t, materializeTree(root, tree))
	stageWorktree(t, worktree)
	_, err := worktree.Commit("seed",
		&gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com"}})
	require.NoError(t, err)
	repo, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	return repo
}

const generatorOfGuide = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [cm.yaml]\n" +
	"configMapGenerator:\n- name: site\n  files: [guide.md]\ngeneratorOptions:\n  disableNameSuffixHash: true\n"

func guideTree() plannedTree {
	return plannedTree{
		"app/kustomization.yaml": []byte(generatorOfGuide),
		"app/cm.yaml":            []byte(configMapDoc("app", "settings", map[string]string{"color": "blue"})),
		"app/guide.md":           []byte("# Guide\n"),
	}
}

// A worker keeps its view of the repository, so what the view retains is what every connected branch
// costs. A video in the repository costs nothing: neither the view nor a cache of the repository it
// was read from holds it, and a folder is planned as if it were not there.
func TestCheckoutView_HoldsNoFileThatCannotBeAManifest(t *testing.T) {
	tree := guideTree()
	const videos, size = 8, 8 << 20
	for i := range videos {
		video := make([]byte, size)
		_, err := rand.Read(video)
		require.NoError(t, err)
		tree[fmt.Sprintf("media/video-%d.mp4", i)] = video
	}
	repo := committedTree(t, tree)
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}

	w := &BranchWorker{}
	before := heap()
	view, err := w.checkoutView(repo)
	require.NoError(t, err)
	retained := heap() - before
	t.Logf("the view of %d MiB of videos retains %.1f MiB", videos*size>>20, float64(retained)/(1<<20))
	assert.Less(t, retained, int64(4<<20))

	assert.Empty(t, view.graph.Gaps())
	assert.True(t, view.holds("media/video-0.mp4"), "the view knows the file is there")
	scoped, err := scanRenderScope(view, "app", nil)
	require.NoError(t, err)
	batch := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped, batchTarget{})
	require.NoError(t, batch.refusal())
	content, ok := batch.currentContent("guide.md")
	assert.True(t, ok)
	assert.Equal(t, "# Guide\n", string(content), "a generator's input is read when the folder is planned")
	runtime.KeepAlive(w)
	runtime.KeepAlive(tree) // so that the videos the test made count in both measurements
}

// A view keeps reading after the repository it was caught up through is closed and a later commit has
// moved the checkout: a blob stays what it was.
func TestCheckoutView_ReadsAFileItDoesNotHoldLater(t *testing.T) {
	repo := committedTree(t, guideTree())
	w := &BranchWorker{}
	before, err := w.checkoutView(repo)
	require.NoError(t, err)
	require.Nil(t, w.blobs.repo, "no repository is kept open")

	worktree, err := repo.Worktree()
	require.NoError(t, err)
	guide := filepath.Join(worktree.Filesystem().Root(), "app", "guide.md")
	require.NoError(t, os.WriteFile(guide, []byte("# New\n"), 0o600))
	stageWorktree(t, worktree)
	after, err := w.checkoutView(repo)
	require.NoError(t, err)
	require.NoError(t, repo.Close())

	for want, view := range map[string]*treeView{"# Guide\n": before, "# New\n": after} {
		content, held, err := view.file("app/guide.md")
		require.NoError(t, err)
		assert.True(t, held)
		assert.Equal(t, want, string(content))
	}
}

// A folder that holds a manifest, or a generator input, larger than the operator reads is refused by
// name, by the writer as by the onboarding scan. It is a refusal, which waits for a commit, and not
// an error, which would be retried. A large file the folder ignores refuses nothing.
func TestScanRenderScope_AFileTooLargeRefusesTheFolder(t *testing.T) {
	bigInput := bytes.Repeat([]byte("g"), manifestanalyzer.MaxInputBytes+1)
	bigManifest := []byte("# " + strings.Repeat("x", manifestanalyzer.MaxManifestBytes) + "\n")
	cases := map[string]struct {
		path    string
		content []byte
		ignored []string
		foreign []manifestanalyzer.ForeignEntry
	}{
		"a generator input": {path: "guide.md", content: bigInput,
			foreign: []manifestanalyzer.ForeignEntry{{Path: "guide.md", Kind: manifestanalyzer.ForeignTooLarge}}},
		"a manifest": {path: "bundle.yaml", content: bigManifest,
			foreign: []manifestanalyzer.ForeignEntry{{Path: "bundle.yaml", Kind: manifestanalyzer.ForeignTooLarge}}},
		"a manifest the folder ignores": {path: "bundle.yaml", content: bigManifest, ignored: []string{"bundle.yaml"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree := guideTree()
			tree["app/"+tc.path] = tc.content
			repo := committedTree(t, tree)
			worktree, err := repo.Worktree()
			require.NoError(t, err)
			onDisk := manifestanalyzer.CollectFolder(
				os.DirFS(filepath.Join(worktree.Filesystem().Root(), "app")), tc.ignored)
			assert.ElementsMatch(t, tc.foreign, onDisk.Foreign, "the onboarding scan")

			view, err := (&BranchWorker{}).checkoutView(repo)
			require.NoError(t, err)
			scoped, err := scanRenderScope(view, "app", tc.ignored)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.foreign, scoped.scan.Foreign, "the writer's scan")
			refusal := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
				batchTarget{}).refusal()
			if len(tc.foreign) == 0 {
				assert.NoError(t, refusal)
				return
			}
			var refused *manifestanalyzer.AcceptanceRefusedError
			require.ErrorAs(t, refusal, &refused)
			assert.Contains(t, refusal.Error(), tc.path)
		})
	}
}
