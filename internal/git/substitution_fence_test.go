// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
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

// regionEvent is a live update of the ConfigMap with value and note, for GitTarget region.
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
		Operation:          "UPDATE",
		GitTargetName:      "region",
		GitTargetNamespace: "default",
	}
}

// regionWorker is a worker for the repository whose GitTarget region writes apps/region. With
// claimed, the GitTarget names a FluxClaim that observed Kustomization flux-system/region applying
// apps/region of this repository's main: the deployer that runs in the GitTarget's cluster.
func regionWorker(t *testing.T, claimed bool) *BranchWorker {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha3.AddToScheme(scheme))
	worker := &BranchWorker{
		contentWriter: newContentWriter(types.SensitiveResourcePolicy{}),
		mapper:        configMapMapper(),
		repo:          RepoIdentity{URL: substitutionRepo},
		Branch:        "main", GitProviderRef: "platform", GitProviderNamespace: "default",
		Log: logr.Discard(), ctx: context.Background(),
	}
	worker.GitBranch = testGitBranch(worker.GitProviderRef, "default", worker.Branch)
	target := &v1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "region", Namespace: "default"},
		Spec: v1alpha3.GitTargetSpec{
			GitBranchRef: meta.NamespacedObjectReference{Name: worker.GitBranch.Name}, Path: "apps/region",
		},
	}
	objects := []client.Object{target}
	if claimed {
		target.Spec.ApplierClaimRef = testApplier("region")
		claim := fluxClaim("region", func(c *v1alpha3.FluxClaim) {
			c.Namespace = "default"
			c.Spec.KustomizationRef = meta.NamespacedObjectReference{Namespace: "flux-system", Name: "region"}
		})
		claim.Status.Source = &v1alpha3.FluxClaimSource{
			GitRepository: meta.NamespacedObjectReference{Namespace: "flux-system", Name: "platform"},
			URL:           substitutionRepo, Branch: "main", Path: "./apps/region",
		}
		objects = append(objects, claim)
	}
	worker.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return worker
}

// writeRegion flushes one live event into apps/region on a worker whose GitTarget's claim observed the
// Kustomization that applies it.
func writeRegion(t *testing.T, postBuild string, extra map[string]string, event Event) (string, error) {
	t.Helper()
	return writeRegionBy(t, regionWorker(t, true), postBuild, extra, event)
}

// writeRegionBy flushes one live event into apps/region on worker.
func writeRegionBy(t *testing.T, worker *BranchWorker, postBuild string, extra map[string]string, event Event) (
	string, error,
) {
	t.Helper()
	worktree := newWorktreeForTest(t)
	path := substitutionTree(t, worktree.Filesystem().Root(), postBuild, extra)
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

// TestSubstitutionFence_ALiveValueTheInlineVariablePredictsKeepsTheToken: in a plain folder and in
// one with a kustomization of its own, whose render the write is verified against: the render keeps
// the token, which the Kustomization substitutes downstream.
func TestSubstitutionFence_ALiveValueTheInlineVariablePredictsKeepsTheToken(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"a plain folder": nil,
		"a folder with a kustomization": {"apps/region/kustomization.yaml": "apiVersion: " +
			"kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - configmap.yaml\n"},
	} {
		t.Run(name, func(t *testing.T) {
			path, err := writeRegion(t, inlineRegion, extra, regionEvent("eu-west", "second"))
			require.NoError(t, err, "the live value is what the Kustomization substitutes")
			got, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, strings.Replace(substitutedRegion, "note: first", "note: second", 1), string(got),
				"the other edit lands, and the token stays")
		})
	}
}

// TestSubstitutionFence_WithoutAClaimTheTreeDoesNotSayWhichDeployerRuns: the GitTarget names no
// claim, so the tree cannot say the Kustomization it declares is the one that runs in the
// GitTarget's cluster: one that only the cluster holds may substitute another value. The live value
// equal to the tree's prediction is refused, as before step 6.
func TestSubstitutionFence_WithoutAClaimTheTreeDoesNotSayWhichDeployerRuns(t *testing.T) {
	path, err := writeRegionBy(t, regionWorker(t, false), inlineRegion, nil, regionEvent("eu-west", "first"))
	requireTokenRefusal(t, path, err, `rendered token "${REGION}" at data.value does not match live`)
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
	worker := regionWorker(t, true)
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

// resyncRegion runs a resync of apps/region on a worker whose GitTarget's claim observed the
// Kustomization that applies it, with the ConfigMap the cluster holds as the whole snapshot.
func resyncRegion(t *testing.T, live Event) (string, error) {
	t.Helper()
	worktree := newWorktreeForTest(t)
	path := substitutionTree(t, worktree.Filesystem().Root(), inlineRegion, nil)
	target := ResolvedTargetMetadata{Name: "region", Namespace: "default", Path: "apps/region"}
	desired := []manifestanalyzer.DesiredResource{{Resource: live.Identifier, Object: live.Object}}
	_, _, err := regionWorker(t, true).applyResyncToWorktree(
		context.Background(), worktree, "apps/region", target, desired, nil)
	return path, err
}

// TestSubstitutionFence_AResyncOfASubstitutedFolderKeepsTheToken: a resync plans as a live write
// does, with the GitTarget's applier, so the value the Kustomization substitutes is not an edit and
// the folder can be materialized.
func TestSubstitutionFence_AResyncOfASubstitutedFolderKeepsTheToken(t *testing.T) {
	path, err := resyncRegion(t, regionEvent("eu-west", "second"))
	require.NoError(t, err, "the live value is what the Kustomization substitutes")
	assertFileBytes(t, path, strings.Replace(substitutedRegion, "note: first", "note: second", 1),
		"the other edit lands, and the token stays")
}

// TestSubstitutionFence_AResyncOverAnInlineVariableIsRefusedByName: a resync whose live value is
// not the prediction is refused as the live path refuses it.
func TestSubstitutionFence_AResyncOverAnInlineVariableIsRefusedByName(t *testing.T) {
	path, err := resyncRegion(t, regionEvent("us-east", "first"))
	requireTokenRefusal(t, path, err,
		`Kustomization flux-system/region (declared at clusters/prod/sync.yaml) substitutes the token "${REGION}" `+
			`at data.value as "eu-west"`)
}

// regionFieldPatch is a field patch of the ConfigMap, setting value at path, for GitTarget region: what a
// subresource write carries in place of the whole object.
func regionFieldPatch(path []string, value any) Event {
	event := regionEvent("", "")
	event.Object = nil
	event.FieldPatch = &FieldPatch{
		Assignments: []manifestedit.FieldAssignment{{Path: path, Value: value}},
		Source:      "configmaps/test",
	}
	return event
}

// A field patch carries a few assignments rather than the object, and is checked against the tokens the
// document renders like any other write: an assignment over ${REGION} is refused, and the token stays.
func TestSubstitutionFence_AFieldPatchOverATokenIsRefused(t *testing.T) {
	path, err := writeRegionBy(t, regionWorker(t, false), "", nil,
		regionFieldPatch([]string{"data", "value"}, "us-east"))
	requireTokenRefusal(t, path, err, `rendered token "${REGION}" at data.value does not match live`)
}

// A field patch of a field that holds no token is written, whatever the document's other fields hold.
func TestSubstitutionFence_AFieldPatchBesideATokenIsWritten(t *testing.T) {
	path, err := writeRegionBy(t, regionWorker(t, false), "", nil,
		regionFieldPatch([]string{"data", "note"}, "second"))
	require.NoError(t, err)
	got, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, strings.Replace(substitutedRegion, "note: first", "note: second", 1), string(got))
}

// A field patch that sets the value the claimed Kustomization substitutes for the token is the
// substitution, not an edit: nothing is written, and the token stays.
func TestSubstitutionFence_AFieldPatchThePredictionExplainsKeepsTheToken(t *testing.T) {
	path, err := writeRegion(t, inlineRegion, nil, regionFieldPatch([]string{"data", "value"}, "eu-west"))
	require.NoError(t, err)
	assertFileBytes(t, path, substitutedRegion, "the token stays in Git")
}
