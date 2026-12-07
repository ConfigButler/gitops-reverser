// SPDX-License-Identifier: Apache-2.0

package explorer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v6"
	gogitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	gitpkg "github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

const (
	kustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"
	selfURL       = "https://example.org/fleet.git"
)

func configMap(color string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\ndata:\n  color: " + color + "\n"
}

// history is a repository's commits, each the whole tree it leaves, oldest first.
var history = []struct {
	message string
	tree    map[string]string
}{
	{"base", map[string]string{
		"apps/web/base/kustomization.yaml": kustomization + "resources: [config.yaml]\n",
		"apps/web/base/config.yaml":        configMap("blue"),
		"README.md":                        "# fleet\n",
	}},
	{"paint it green", map[string]string{
		"apps/web/base/kustomization.yaml": kustomization + "resources: [config.yaml]\n",
		"apps/web/base/config.yaml":        configMap("green"),
		"README.md":                        "# fleet\n",
	}},
	{"add a staging overlay, drop the readme", map[string]string{
		"apps/web/base/kustomization.yaml":    kustomization + "resources: [config.yaml]\n",
		"apps/web/base/config.yaml":           configMap("green"),
		"apps/web/staging/kustomization.yaml": kustomization + "resources: [../base]\nnamePrefix: staging-\n",
	}},
}

// gitRepo commits every entry of history to a new repository with an origin remote, and returns
// its directory.
func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	repo, err := gogit.PlainInit(dir, false)
	require.NoError(t, err)
	require.NoError(t, gitpkg.PinExplicitSigningPolicy(repo))
	_, err = repo.CreateRemote(&gogitconfig.RemoteConfig{Name: "origin", URLs: []string{selfURL}})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	written := map[string]bool{}
	for i, c := range history {
		for p := range written {
			if _, kept := c.tree[p]; !kept {
				_, err := wt.Remove(p)
				require.NoError(t, err)
				delete(written, p)
			}
		}
		for p, content := range c.tree {
			full := filepath.Join(dir, filepath.FromSlash(p))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
			_, err := wt.Add(p)
			require.NoError(t, err)
			written[p] = true
		}
		when := time.Date(2026, 12, 1, 0, i, 0, 0, time.UTC)
		_, err := wt.Commit(c.message, &gogit.CommitOptions{
			Author: &object.Signature{Name: "Test", Email: "test@example.org", When: when},
		})
		require.NoError(t, err)
	}
	return dir
}

func filesOf(tree map[string]string) []manifestedit.FileContent {
	var out []manifestedit.FileContent
	for p, c := range tree {
		out = append(out, manifestedit.FileContent{Path: p, Content: []byte(c)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// The history of a repository is the tree before the commits asked for, then each commit: its graph
// equal to the graph New builds over that commit's tree, read blob by blob.
func TestFromGit_StepsThroughTheHistory(t *testing.T) {
	dir := gitRepo(t)
	data, err := FromGit(dir, GitOptions{Commits: 2})
	require.NoError(t, err)
	require.Len(t, data.Graphs, 1)
	states := data.Graphs[0].States
	require.Len(t, states, 3)
	for i, st := range states {
		assert.Len(t, st.Label, 7, "a short commit hash")
		assert.Equal(t, history[i].message, st.Message)
		fresh := TreeState(depgraph.New(filesOf(history[i].tree), depgraph.Options{SelfURLs: []string{selfURL}}), "")
		assert.Equal(t, fresh.Nodes, st.Nodes, "commit %d: the nodes New draws", i)
		assert.ElementsMatch(t, fresh.Edges, st.Edges, "commit %d: the edges New draws", i)
	}
	assert.Nil(t, states[0].Commit, "the tree the history starts from")
	assert.Equal(t, configMap("blue"), *states[0].Files["apps/web/base/config.yaml"])
	assert.NotContains(t, states[0].Files, "README.md", "the graph does not read prose")

	green := states[1].Commit
	require.NotNil(t, green)
	assert.Equal(t, map[string]*string{"apps/web/base/config.yaml": Text([]byte(configMap("green")))}, states[1].Files)
	assert.Contains(t, green.ChangedNodes, "file:apps/web/base/config.yaml")
	assert.Contains(t, green.Reached, "rendered:apps/web/base|ConfigMap||web")
	assert.Equal(t, 1, green.Work.FilesParsed, "Apply parses only the file the commit changed")
	assert.Nil(t, green.Model)

	overlay := states[2]
	assert.Nil(t, overlay.Files["README.md"], "a removed file")
	assert.Contains(t, overlay.Files, "README.md")
	assert.Contains(t, overlay.RemovedNodes, [2]string{"build:apps/web/base (as a render target)", "build"},
		"the base stops being a render target once the overlay includes it")
}

// Fewer commits than asked for start from the root commit's tree; options the caller names win
// over the remotes.
func TestFromGit_ShortHistoryAndNamedOptions(t *testing.T) {
	dir := gitRepo(t)
	data, err := FromGit(filepath.Join(dir, "apps"), GitOptions{Commits: 10, Graph: depgraph.Options{
		SelfURLs: []string{}, Targets: []depgraph.Target{{Name: "web", Path: "apps/web/base"}},
	}})
	require.NoError(t, err)
	states := data.Graphs[0].States
	require.Len(t, states, 3, "the root commit's tree, then two commits")
	assert.Contains(t, states[0].Nodes, [2]string{"target:web", "target"})

	_, err = FromGit(dir, GitOptions{Ref: "no-such-branch"})
	require.Error(t, err)
	_, err = FromGit(t.TempDir(), GitOptions{})
	require.ErrorIs(t, err, gogit.ErrRepositoryNotExists)
}

// A directory is one tree, without its .git directory.
func TestFromDir_TheFilesOnDisk(t *testing.T) {
	dir := gitRepo(t)
	data, err := FromDir(dir, depgraph.Options{})
	require.NoError(t, err)
	states := data.Graphs[0].States
	require.Len(t, states, 1)
	for p := range states[0].Files {
		assert.False(t, strings.HasPrefix(p, ".git/"), p)
	}
	assert.Contains(t, states[0].Files, "apps/web/staging/kustomization.yaml")

	_, err = FromDir(t.TempDir(), depgraph.Options{})
	require.Error(t, err, "a directory without files")
	_, err = FromDir(filepath.Join(dir, "missing"), depgraph.Options{})
	require.Error(t, err)
}

// The page holds the data as JSON in its script, where no value can close the script.
func TestPage_HoldsTheData(t *testing.T) {
	data := Data{Title: "t", Graphs: []Graph{{Name: "n", Title: "</script><b>", States: []State{}}}}
	page, err := Page(data)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(page, []byte("<!DOCTYPE html>")))
	assert.NotContains(t, string(page), dataSlot)
	assert.NotContains(t, string(page), "</script><b>")
	start := bytes.Index(page, []byte("const DATA = ")) + len("const DATA = ")
	end := bytes.Index(page[start:], []byte(";\n"))
	var back Data
	require.NoError(t, json.Unmarshal(page[start:start+end], &back))
	assert.Equal(t, data, back)
}

func TestText_ShowsTextOnly(t *testing.T) {
	assert.Equal(t, "a: b\n", *Text([]byte("a: b\n")))
	assert.Equal(t, "(binary, 3 bytes)", *Text([]byte{0, 1, 2}))
	long := *Text(bytes.Repeat([]byte("x"), FileLimit+5))
	assert.True(t, strings.HasSuffix(long, "\n... (5 more bytes)"))
}
