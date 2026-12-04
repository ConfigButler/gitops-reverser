// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// Spike 2.0 tests: docs/future/spike-2-0-dependency-graph.md. Throwaway with depgraph_spike.go.

var updateDepGraph = flag.Bool("update-depgraph", false, "rewrite testdata/depgraph-spike from the observed graphs")

// corpusSelfURLs are the URLs the layout corpus uses for "this repository". Naming them is the
// caller's job: a tree cannot prove which URL it is served at.
var corpusSelfURLs = []string{
	"https://github.com/example-org/gitops.git",
	"https://github.com/example-org/gitops-multicluster.git",
}

func depGraphOf(t *testing.T, fixture string) *DepGraph {
	t.Helper()
	dir := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts", fixture)
	files, err := ReadTreeFiles(os.DirFS(dir))
	require.NoError(t, err)
	return BuildDepGraph(files, DepGraphOptions{SelfURLs: corpusSelfURLs})
}

// TestDepGraphSpike_Corpus builds the graph of every layout fixture and compares its export with
// the committed one. The export is the review surface: read its diff, never -update blindly.
func TestDepGraphSpike_Corpus(t *testing.T) {
	root := filepath.Join("..", "..", "test", "fixtures", "gitops-layouts")
	for _, dir := range dirsAtDepth(t, root, 2) {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		t.Run(filepath.ToSlash(rel), func(t *testing.T) {
			start := time.Now()
			g := depGraphOf(t, rel)
			t.Logf("%d nodes, %d edges in %s", len(g.Nodes), len(g.Edges), time.Since(start).Round(time.Millisecond))
			got := WriteDepGraphReport(g)
			golden := filepath.Join("testdata", "depgraph-spike", rel+".txt")
			if *updateDepGraph {
				require.NoError(t, os.MkdirAll(filepath.Dir(golden), 0o755))
				require.NoError(t, os.WriteFile(golden, got, 0o600))
				return
			}
			want, err := os.ReadFile(golden)
			require.NoError(t, err, "run go test -run TestDepGraphSpike_Corpus -update-depgraph")
			assert.Equal(t, string(want), string(got))
		})
	}
}

// A base change reaches every overlay built on it, and a reverse query from an overlay's object
// names the base file and the overlay's kustomization. Containment is not influence: the two
// documents of one file each reach only their own rendered objects.
func TestDepGraphSpike_OverlaysAndContainment(t *testing.T) {
	g := depGraphOf(t, "2-rendered/kustomize-overlays")

	base := "doc:apps/frontend/base/deployment.yaml#Deployment/frontend"
	require.Contains(t, g.Nodes, base)
	var overlays []string
	for _, d := range g.Dependents(base) {
		if g.Nodes[d] == DepRendered && strings.Contains(d, "|Deployment|") {
			overlays = append(overlays, d)
		}
	}
	assert.Len(t, overlays, 2, "staging and production each render the base Deployment: %v", overlays)

	for _, o := range overlays {
		if !strings.HasPrefix(o, "rendered:apps/frontend/overlays/production|") {
			continue
		}
		sources := g.Sources(o)
		assert.Contains(t, sources, base)
		assert.Contains(t, sources, "build:apps/frontend/overlays/production")
		assert.NotEmpty(t, g.Explain(base, o))
	}
}

// suppliedBy lists the nodes one node supplies, with the evidence.
func suppliedBy(g *DepGraph, from string) map[string]string {
	out := map[string]string{}
	for _, e := range g.Edges {
		if e.From == from && e.Kind == EdgeSupplies {
			out[e.To] = e.Evidence
		}
	}
	return out
}

// Out-of-band inputs in flux-helmrelease: two substitution sources and a values Secret no commit
// holds. The only token, ${cluster_domain}, is also set inline, and an inline variable overrides
// substituteFrom, so neither substitution source can change any object.
func TestDepGraphSpike_ClusterInputs_InlineWins(t *testing.T) {
	g := depGraphOf(t, "3-expanded/flux-helmrelease")

	for _, id := range []string{
		"cluster:ConfigMap/flux-system/cluster-vars",
		"cluster:Secret/flux-system/cluster-secret-vars",
	} {
		require.Contains(t, g.Nodes, id)
		assert.Empty(t, suppliedBy(g, id), "%s cannot supply an inline variable", id)
	}
	assert.Contains(t, g.Nodes, "cluster:Secret/flux-system/ingress-nginx-secret-values",
		"the valuesFrom Secret is created out of band")
}

// flux-cluster-inputs: the provisioner's ConfigMap and a Secret filled from a store supply only
// the tokens the inline map does not set, and only to the object that carries them.
func TestDepGraphSpike_ClusterInputs_PerToken(t *testing.T) {
	g := depGraphOf(t, "3-expanded/flux-cluster-inputs")

	deployment := "rendered:apps/frontend|Deployment||frontend"
	assert.Equal(t, map[string]string{
		deployment: "spec.postBuild.substituteFrom[0] ${api_token},${region},${replicas}",
	}, suppliedBy(g, "cluster:ConfigMap/flux-system/cluster-info"))

	// The store-filled Secret is reached through the ExternalSecret committed for it.
	secret := "cluster:Secret/flux-system/cluster-secrets"
	assert.Contains(t, g.Sources(secret),
		"doc:infrastructure/secrets/cluster-secrets.yaml#ExternalSecret/flux-system/cluster-secrets")
	// Its VALUES reach only the Deployment: the dashboard ConfigMap opts out of substitution and
	// the Service carries no token. Its EXISTENCE reaches every object, through the Kustomization
	// that reads it: a missing, non-optional substituteFrom source fails the whole apply.
	assert.Equal(t, []string{deployment}, depKeys(suppliedBy(g, secret)))
	assert.Contains(t, g.Dependents(secret), "rendered:apps/frontend|ConfigMap||frontend-dashboard")

	for _, state := range []string{
		"cluster:live objects (Helm lookup)", "cluster:served API versions", "cluster:Kubernetes version",
	} {
		assert.Contains(t, g.Dependents(state), "expanded:apps/metrics/helmrelease.yaml#HelmRelease/monitoring/metrics")
	}
}

// A directory generator turns a new folder into a new Application: the folder controls discovery.
func TestDepGraphSpike_DirectoryGeneratorDiscovery(t *testing.T) {
	g := depGraphOf(t, "3-expanded/argocd-applicationset-directories")

	app := "deployer:bootstrap/applicationset.yaml#ApplicationSet/argocd/apps[apps/frontend]"
	require.Contains(t, g.Nodes, app)
	assert.Contains(t, g.Sources(app), "file:apps/frontend/")
	assert.NotContains(
		t,
		g.Nodes,
		"deployer:bootstrap/applicationset.yaml#ApplicationSet/argocd/apps[apps/disabled-example]",
	)
}

func TestDepGraphSpike_Explain(t *testing.T) {
	g := depGraphOf(t, "2-rendered/kustomize-overlays")
	assert.Nil(t, g.Explain("file:nothing", "file:else"))
}

func TestArgoGlob(t *testing.T) {
	assert.True(t, argoGlob("", "a.yaml", true))
	assert.False(t, argoGlob("", "a.yaml", false))
	assert.True(t, argoGlob("{*.yml,*.yaml}", "sub/a.yaml", false))
	assert.False(t, argoGlob("sub/*.json", "sub/a.yaml", false))
}

// ChangedNodes addresses a change at the document when it can, and at the file when it cannot.
func TestChangedNodes(t *testing.T) {
	cm := func(name, color string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: a\ndata:\n  color: " +
			color + "\n"
	}
	kust := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - all.yaml\n"
	before := []manifestedit.FileContent{
		{Path: "all.yaml", Content: []byte(cm("x", "blue") + "---\n" + cm("y", "blue"))},
		{Path: "kustomization.yaml", Content: []byte(kust)},
		{Path: "comment.yaml", Content: []byte(cm("z", "blue"))},
		{Path: "gone.yaml", Content: []byte(cm("g", "blue"))},
	}
	after := []manifestedit.FileContent{
		{Path: "all.yaml", Content: []byte(cm("x", "red") + "---\n" + cm("y", "blue"))},
		{Path: "kustomization.yaml", Content: []byte(kust + "  - new.yaml\n")},
		{Path: "comment.yaml", Content: []byte("# a comment\n" + cm("z", "blue"))},
		{Path: "new.yaml", Content: []byte(cm("fresh", "blue"))},
	}
	assert.Equal(t, []string{
		"doc:all.yaml#ConfigMap/a/x",
		"doc:gone.yaml#ConfigMap/a/g",
		"doc:new.yaml#ConfigMap/a/fresh",
		"file:comment.yaml",
		"file:kustomization.yaml",
	}, ChangedNodes(before, after))
}
