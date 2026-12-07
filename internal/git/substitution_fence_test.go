// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// substitutionRepo is the repository the substituted folder's GitRepository fetches.
const substitutionRepo = "https://example.org/platform.git"

// substitutedRegion is the folder apps/region: a ConfigMap whose value is the token ${REGION},
// with a kind and a note that hold none.
const substitutedRegion = `apiVersion: v1
kind: ConfigMap
metadata:
  name: region
  namespace: default
data:
  note: first
  value: ${REGION}
`

// substitutionTree writes a cluster root declaring the Kustomization that applies apps/region
// from this repository, with postBuild as given ("" for none), and the folder itself, with
// mutate applied to the ConfigMap's text.
func substitutionTree(t *testing.T, root, postBuild string, extra map[string]string) string {
	t.Helper()
	files := map[string]string{
		"clusters/prod/sync.yaml": "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n" +
			"  name: platform\n  namespace: flux-system\nspec:\n  url: " + substitutionRepo + "\n---\n" +
			"apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: region\n" +
			"  namespace: flux-system\nspec:\n  path: ./apps/region\n  sourceRef:\n    kind: GitRepository\n" +
			"    name: platform\n" + postBuild,
		"apps/region/configmap.yaml": substitutedRegion,
	}
	for p, content := range extra {
		files[p] = content
	}
	for p, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, p), []byte(content), 0o600))
	}
	return filepath.Join(root, "apps/region/configmap.yaml")
}

// regionEvent is a live update of the ConfigMap with value and note.
func regionEvent(value, note string) Event {
	return Event{
		Object: &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]interface{}{"name": "region", "namespace": "default"},
			"data":       map[string]interface{}{"value": value, "note": note},
		}},
		Identifier: types.ResourceIdentifier{
			Version: "v1", Resource: "configmaps", Namespace: "default", Name: "region",
		},
		Operation: "UPDATE",
	}
}

// writeRegion flushes one live event into apps/region on a worker that addresses the repository.
func writeRegion(t *testing.T, postBuild string, extra map[string]string, event Event) (string, error) {
	t.Helper()
	worktree := newWorktreeForTest(t)
	path := substitutionTree(t, worktree.Filesystem().Root(), postBuild, extra)
	worker := &BranchWorker{
		contentWriter: newContentWriter(types.SensitiveResourcePolicy{}),
		mapper:        configMapMapper(),
		repo:          RepoIdentity{URL: substitutionRepo},
	}
	_, err := worker.flushEventsToWorktree(context.Background(), worktree, "apps/region", []Event{event}, nil,
		namespacePolicy{}, v1alpha3.PruneOnEvent)
	return path, err
}

// requireTokenRefusal asserts a render-fidelity refusal whose message holds want, and that Git
// kept the token.
func requireTokenRefusal(t *testing.T, path string, err error, want string) {
	t.Helper()
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.True(t, refused.AllIssuesOfKinds(manifestanalyzer.IssueRenderDoesNotMatchLive))
	assert.Contains(t, refused.Error(), want)
	assertFileBytes(t, path, substitutedRegion, "a refusal changes nothing in Git")
}

const inlineRegion = "  postBuild:\n    substitute:\n      REGION: eu-west\n"

func TestSubstitutionFence_ALiveValueTheInlineVariablePredictsKeepsTheToken(t *testing.T) {
	path, err := writeRegion(t, inlineRegion, nil, regionEvent("eu-west", "second"))
	require.NoError(t, err, "the live value is what the Kustomization substitutes")
	got, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, strings.Replace(substitutedRegion, "note: first", "note: second", 1), string(got),
		"the other edit lands, and the token stays")
}

func TestSubstitutionFence_AnEditOverAnInlineVariableIsRefusedByName(t *testing.T) {
	path, err := writeRegion(t, inlineRegion, nil, regionEvent("us-east", "first"))
	requireTokenRefusal(t, path, err,
		`Kustomization flux-system/region (declared at clusters/prod/sync.yaml) substitutes the token "${REGION}" `+
			`at data.value as "eu-west"`)
}

func TestSubstitutionFence_AVariableFromASubstituteFromSourceKeepsTheFence(t *testing.T) {
	fromSource := "  postBuild:\n    substituteFrom:\n    - kind: ConfigMap\n      name: cluster-vars\n"
	vars := map[string]string{"clusters/prod/vars.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
		"  name: cluster-vars\n  namespace: flux-system\ndata:\n  REGION: eu-west\n"}
	path, err := writeRegion(t, fromSource, vars, regionEvent("eu-west", "first"))
	requireTokenRefusal(t, path, err, `rendered token "${REGION}" at data.value does not match live`)
}

func TestSubstitutionFence_ADisabledSubstitutionAppliesTheTokenAsWritten(t *testing.T) {
	disabled := map[string]string{"apps/region/configmap.yaml": strings.Replace(substitutedRegion,
		"  namespace: default\n", "  namespace: default\n  annotations:\n"+
			"    kustomize.toolkit.fluxcd.io/substitute: disabled\n", 1)}
	worktree := newWorktreeForTest(t)
	path := substitutionTree(t, worktree.Filesystem().Root(), inlineRegion, disabled)
	worker := &BranchWorker{
		contentWriter: newContentWriter(types.SensitiveResourcePolicy{}),
		mapper:        configMapMapper(),
		repo:          RepoIdentity{URL: substitutionRepo},
	}
	event := regionEvent("eu-west", "first")
	event.Object.SetAnnotations(map[string]string{"kustomize.toolkit.fluxcd.io/substitute": "disabled"})
	_, err := worker.flushEventsToWorktree(context.Background(), worktree, "apps/region", []Event{event}, nil,
		namespacePolicy{}, v1alpha3.PruneOnEvent)
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Contains(t, refused.Error(), `applies the token "${REGION}" at data.value as it is`)
	assertFileBytes(t, path, disabled["apps/region/configmap.yaml"], "a refusal changes nothing in Git")
}

func TestSubstitutionFence_AFolderNoDeployerSubstitutesKeepsTheFence(t *testing.T) {
	path, err := writeRegion(t, "", nil, regionEvent("eu-west", "first"))
	requireTokenRefusal(t, path, err, `applies the token "${REGION}" at data.value as it is`)
}
