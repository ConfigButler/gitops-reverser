// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/filesystem"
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
			foreign: []manifestanalyzer.ForeignEntry{
				{Path: "guide.md", Kind: manifestanalyzer.ForeignInputTooLarge}}},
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
			require.NotEmpty(t, refused.Issues)
			assert.Equal(t, manifestanalyzer.IssueFileTooLarge, refused.Issues[0].Kind,
				"a code of its own: the file may hold manifests, or be what the build needs")
		})
	}
}

// An input over the limit that a base outside the folder reads is not the folder's content. The build
// fails, which refuses the folder, and the failure names the file.
func TestScanRenderScope_AnInputTooLargeOutsideTheFolderIsTheBuildsFailure(t *testing.T) {
	tree := guideTree()
	tree["app/guide.md"] = bytes.Repeat([]byte("g"), manifestanalyzer.MaxInputBytes+1)
	tree["overlay/kustomization.yaml"] = []byte("resources: [../app]\n")
	view, err := (&BranchWorker{}).checkoutView(committedTree(t, tree))
	require.NoError(t, err)
	scoped, err := scanRenderScope(view, "overlay", nil)
	require.NoError(t, err)
	assert.Empty(t, scoped.scan.Foreign)
	refusal := newWriteBatch(t.Context(), newContentWriter(types.SensitiveResourcePolicy{}), nil, scoped,
		batchTarget{}).refusal()
	require.Error(t, refusal)
	assert.ErrorContains(t, view.graph.Render("overlay").Err, "read app/guide.md: the file is 1.1 MiB")
}

// A clone holds files that resemble each other as deltas. The size of one is read from the start of its
// delta: a file over the limit is refused without building it, and without loading a delta that is
// itself large, and one within the limit reads as it is. A pack names a delta's base by its offset or
// by its hash.
func TestBlobSource_AFileAPackHoldsAsADelta(t *testing.T) {
	const size, changed = 32 << 20, 4 << 20
	big := make([]byte, size)
	_, err := rand.Read(big)
	require.NoError(t, err)
	edited := bytes.Clone(big)
	_, err = rand.Read(edited[size-changed:])
	require.NoError(t, err)
	small := bytes.Repeat([]byte("# a line of the guide\n"), 1000)
	tree := plannedTree{
		"a.mp4": big, "b.mp4": append(edited, '!'),
		"a.md": small, "b.md": append(bytes.Clone(small), '!'),
	}

	for name, tc := range map[string]struct {
		byOffset string
		delta    plumbing.ObjectType
	}{
		"a base named by its offset": {byOffset: "true", delta: plumbing.OFSDeltaObject},
		"a base named by its hash":   {byOffset: "false", delta: plumbing.REFDeltaObject},
	} {
		t.Run(name, func(t *testing.T) {
			worktree, err := committedTree(t, tree).Worktree()
			require.NoError(t, err)
			root := worktree.Filesystem().Root()
			out, err := exec.Command("git", "-C", root, "-c", "repack.useDeltaBaseOffset="+tc.byOffset,
				"repack", "-adfq").CombinedOutput()
			require.NoError(t, err, string(out))
			repo, err := gogit.PlainOpen(root)
			require.NoError(t, err)
			defer func() { _ = repo.Close() }()
			idx, err := repo.Storer.Index()
			require.NoError(t, err)

			source := &blobSource{}
			defer source.during(repo)()
			deltas, largest := 0, int64(0)
			for _, e := range idx.Entries {
				obj, err := repo.Storer.(*filesystem.Storage).DeltaObject(plumbing.AnyObject, e.Hash)
				require.NoError(t, err)
				if _, ok := obj.(plumbing.DeltaObject); ok {
					assert.Equal(t, tc.delta, obj.Type(), e.Name)
					deltas, largest = deltas+1, max(largest, obj.Size())
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				content, err := source.read(e.Hash.String(), manifestanalyzer.MaxFileBytes(e.Name))
				runtime.ReadMemStats(&after)
				if filepath.Ext(e.Name) == ".md" {
					require.NoError(t, err)
					assert.Equal(t, string(tree[e.Name]), string(content), e.Name)
					continue
				}
				var tooLarge *manifestanalyzer.FileTooLargeError
				require.ErrorAs(t, err, &tooLarge, e.Name)
				assert.Equal(t, int64(len(tree[e.Name])), tooLarge.Size, e.Name)
				assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20),
					"%s: its size is read without its content, or its delta", e.Name)
			}
			assert.Equal(t, 2, deltas, "each pair is stored as one file and its delta")
			assert.Greater(t, largest, int64(changed), "the delta of the large pair is itself large")
		})
	}
}

// The size the pack declares is the size of the content, for every kind of object and however long the
// chain of deltas behind it, and an object no pack holds is asked of the repository.
func TestPackedSizes_IsTheSizeOfEveryObject(t *testing.T) {
	tree := plannedTree{}
	guide := bytes.Repeat([]byte("# a line of the guide\n"), 500)
	for i := range 20 {
		guide = append(bytes.Clone(guide), fmt.Sprintf("edit %d\n", i)...)
		tree[fmt.Sprintf("guide-%02d.md", i)] = guide
	}
	repo := committedTree(t, tree)
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	root := worktree.Filesystem().Root()
	check := func(repo *gogit.Repository) {
		sizes := newPackedSizes(repo)
		objects, err := repo.Storer.IterEncodedObjects(plumbing.AnyObject)
		require.NoError(t, err)
		seen := 0
		require.NoError(t, objects.ForEach(func(o plumbing.EncodedObject) error {
			got, err := sizes.size(o.Hash())
			require.NoError(t, err)
			assert.Equal(t, o.Size(), got, "%s %s", o.Type(), o.Hash())
			seen++
			return nil
		}))
		assert.GreaterOrEqual(t, seen, len(tree))
		_, err = sizes.size(plumbing.NewHash(strings.Repeat("ab", 20)))
		require.ErrorIs(t, err, plumbing.ErrObjectNotFound)
		require.NoError(t, sizes.close())
	}
	check(repo)
	out, err := exec.Command("git", "-C", root, "repack", "-adfq").CombinedOutput()
	require.NoError(t, err, string(out))
	packed, err := gogit.PlainOpen(root)
	require.NoError(t, err)
	defer func() { _ = packed.Close() }()
	check(packed)
}
