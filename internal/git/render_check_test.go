// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// The render check compares the roots whose render the write can change, as Settle walks the
// graphs of the tree before and after it, and every root that renders an object the write governs.
// The folder below has two roots: app, whose patch sets the Deployment's replicas, and app/extra.

const renderCheckDeployment = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: app\n" +
	"spec:\n  replicas: 1\n"

func renderCheckTree() []manifestedit.FileContent {
	return []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [deployment.yaml, config.yaml]\n" +
			"patches:\n- path: replicas.yaml\n")},
		{Path: "app/deployment.yaml", Content: []byte(renderCheckDeployment)},
		{Path: "app/replicas.yaml", Content: []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n" +
			"  name: web\n  namespace: app\nspec:\n  replicas: 2\n")},
		{Path: "app/config.yaml", Content: []byte(configMapDoc("app", "settings", map[string]string{"color": "blue"}))},
		{Path: "app/extra/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "app/extra/cm.yaml", Content: []byte(configMapDoc("app", "extra", nil))},
	}
}

// renderCheckBatch is a batch for the folder app with one file staged, and the write intent the
// planner would record for it: governed, desiring the object the new content holds.
func renderCheckBatch(t *testing.T, rel, content string) *writeBatch {
	t.Helper()
	scoped, err := scanRenderScope(viewOfFiles(renderCheckTree()), "app")
	require.NoError(t, err)
	wb := newWriteBatch(context.Background(), newContentWriter(types.SensitiveResourcePolicy{}), nil,
		scoped, nil, namespacePolicy{})
	require.NoError(t, wb.refusal())
	wb.buffer(rel).current = []byte(content)
	live := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(content), &live.Object))
	wb.intend(intentFor(live, rel, true))
	wb.putToKustomize = true
	return wb
}

// An edit the overlay's own patch shadows renders exactly what it rendered before: Settle stops at
// the unchanged Deployment and reaches no root. The root that renders the governed object is
// compared all the same, and the write is refused for what it is, a value the cluster never sees,
// not for an object no root renders.
func TestRenderPrecondition_RefusesAnEditTheOverlayShadows(t *testing.T) {
	wb := renderCheckBatch(
		t,
		"deployment.yaml",
		strings.Replace(renderCheckDeployment, "replicas: 1", "replicas: 5", 1),
	)

	sources := wb.renderSources()
	require.NotNil(t, sources.Reached, "the edit reaches no gap")
	assert.False(t, sources.Reached("."), "Settle reaches nothing past the unchanged render")
	assert.False(t, sources.Reached("extra"))

	err := wb.renderPrecondition()
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	require.Len(t, refused.Issues, 1)
	assert.Equal(t, manifestanalyzer.IssueRenderRefused, refused.Issues[0].Kind)
	assert.Contains(t, refused.Issues[0].Message,
		"in render root ., Deployment/web (from deployment.yaml) does not render to the live object")
}

// An edit that changes the render is compared in the root that renders it, and only there: the
// second root of the folder renders nothing the edit reaches, and is not built again.
func TestRenderPrecondition_ComparesTheRootsTheEditReaches(t *testing.T) {
	wb := renderCheckBatch(t, "config.yaml", configMapDoc("app", "settings", map[string]string{"color": "red"}))

	sources := wb.renderSources()
	require.NotNil(t, sources.Reached)
	assert.True(t, sources.Reached("."))
	assert.False(t, sources.Reached("extra"))
	require.NoError(t, wb.renderPrecondition())
}

// An edit that breaks a build reaches a gap: the graph cannot say what it leaves alone, so every
// root of the folder is compared, and the broken one refuses the write.
func TestRenderPrecondition_AGapComparesEveryRoot(t *testing.T) {
	wb := renderCheckBatch(t, "config.yaml", configMapDoc("app", "settings", map[string]string{"color": "red"}))
	wb.buffer("extra/kustomization.yaml").current = []byte("resources: [cm.yaml, missing.yaml]\n")

	sources := wb.renderSources()
	assert.Nil(t, sources.Reached, "a gap compares every root")
	err := wb.renderPrecondition()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "render root extra no longer builds with the write applied")
}
