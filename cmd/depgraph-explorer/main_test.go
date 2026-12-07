// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	gitpkg "github.com/ConfigButler/gitops-reverser/internal/git"
)

const kustomization = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [cm.yaml]\n"

// tree writes a kustomization and its ConfigMap under dir/app, and commits them when commit is set.
func tree(t *testing.T, commit bool) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app", "kustomization.yaml"), []byte(kustomization), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app", "cm.yaml"),
		[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n"), 0o600))
	if !commit {
		return dir
	}
	repo, err := gogit.PlainInit(dir, false)
	require.NoError(t, err)
	require.NoError(t, gitpkg.PinExplicitSigningPolicy(repo))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("app")
	require.NoError(t, err)
	_, err = wt.Commit("app", &gogit.CommitOptions{Author: &object.Signature{Name: "Test", Email: "t@example.org"}})
	require.NoError(t, err)
	return dir
}

func TestParse(t *testing.T) {
	c, err := parse(nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, config{dir: ".", listen: "127.0.0.1:8484", commits: 20}, c)

	c, err = parse([]string{"--commits", "3", "--self-url", "a", "--self-url", "b",
		"--target", "web=/apps/web/", "repo"}, io.Discard)
	require.NoError(t, err)
	opts, err := c.graphOptions()
	require.NoError(t, err)
	assert.Equal(t, "repo", c.dir)
	assert.Equal(t, []string{"a", "b"}, opts.SelfURLs)
	assert.Equal(t, []depgraph.Target{{Name: "web", Path: "apps/web"}}, opts.Targets)

	for _, args := range [][]string{{"a", "b"}, {"--commits", "-1"}, {"--nope"}} {
		_, err := parse(args, io.Discard)
		require.Error(t, err, "%v", args)
	}
	c, err = parse([]string{"--target", "web"}, io.Discard)
	require.NoError(t, err)
	_, err = c.graphOptions()
	assert.Error(t, err)
}

// --out writes the page: the history of a repository, or the files on disk of a directory that is
// in none.
func TestRun_WritesThePage(t *testing.T) {
	for name, repo := range map[string]bool{"repository": true, "directory": false} {
		t.Run(name, func(t *testing.T) {
			dir := tree(t, repo)
			out := filepath.Join(t.TempDir(), "page.html")
			var log bytes.Buffer
			require.NoError(t, run(context.Background(), []string{"--out", out, dir}, &log))
			page, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Contains(t, string(page), "rendered:app|ConfigMap||web")
			assert.Contains(t, log.String(), "wrote "+out)
			assert.Equal(t, !repo, bytes.Contains(log.Bytes(), []byte("in no Git repository")))
		})
	}
	assert.Error(t, run(context.Background(), []string{"--target", "x", t.TempDir()}, io.Discard))
}

func TestHandler_ServesThePage(t *testing.T) {
	srv := httptest.NewServer(handler([]byte("<!DOCTYPE html>page")))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	assert.Equal(t, "<!DOCTYPE html>page", string(body))
	assert.Equal(t, "text/html; charset=utf-8", res.Header.Get("Content-Type"))

	res, err = http.Get(srv.URL + "/other")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
}

// The server stops when its context ends.
func TestServe_StopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, serve(ctx, "127.0.0.1:0", nil, io.Discard))
}
