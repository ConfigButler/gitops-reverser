// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Building a graph builds every kustomization of the tree, the ones no GitTarget reads included, and
// a repository anyone with push access writes decides what they name. No build of it connects to a
// server a kustomization names; the build that would is a gap that names the field.
func TestNew_NoBuildFetchesAURL(t *testing.T) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	files := []manifestedit.FileContent{
		{Path: "apps/web/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "apps/web/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\n")},
		{Path: "tools/kustomization.yaml", Content: []byte("resources: [cm.yaml]\npatches:\n- path: " +
			srv.URL + "/patch.yaml\n")},
		{Path: "tools/cm.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n")},
	}

	g := New(files, Options{Targets: []Target{{Name: "web", Path: "apps/web"}}})

	assert.Zero(t, conns.Load(), "connections to the server")
	var reasons []string
	for _, gap := range g.Gaps() {
		reasons = append(reasons, gap.Reason)
	}
	require.NotEmpty(t, reasons)
	assert.Contains(t, strings.Join(reasons, "\n"), "tools/kustomization.yaml: patches[0].path")
}
