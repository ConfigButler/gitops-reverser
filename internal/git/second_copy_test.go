// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	gogit "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// The second-copy check: a write that creates an object a document in an ignored file already
// declares is refused, naming both files, before a byte is written. See
// docs/future/dependency-graph-plan-and-backlog.md, "No second copy of an ignored object".

var (
	configMapsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	servicesGVR   = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
)

// configMapAndServiceMapper resolves ConfigMaps and Services, two watched types of one GitTarget
// that resync on their own.
func configMapAndServiceMapper() typeset.Lookup {
	return typeset.NewSnapshotRegistry(typeset.Snapshot{Entries: []typeset.Entry{
		{
			GVK:        schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			GVR:        configMapsGVR,
			Namespaced: true, Allowed: true,
		},
		{
			GVK:        schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"},
			GVR:        servicesGVR,
			Namespaced: true, Allowed: true,
		},
	}})
}

// desiredService builds a desired Service snapshot entry for the default namespace.
func desiredService(name string) manifestanalyzer.DesiredResource {
	return manifestanalyzer.DesiredResource{
		Resource: types.ResourceIdentifier{
			Group: "", Version: "v1", Resource: "services", Namespace: "default", Name: name,
		},
		Object: &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
			"spec":       map[string]interface{}{"ports": []interface{}{map[string]interface{}{"port": int64(80)}}},
		}},
	}
}

// resyncOfType resyncs one watched type of a GitTarget at the worktree root that ignores ignored.
func resyncOfType(
	t *testing.T,
	worktree *gogit.Worktree,
	gvr schema.GroupVersionResource,
	ignored []string,
	desired ...manifestanalyzer.DesiredResource,
) (bool, error) {
	t.Helper()
	w := &BranchWorker{
		contentWriter: newContentWriter(types.SensitiveResourcePolicy{}),
		mapper:        configMapAndServiceMapper(),
	}
	_, changed, err := w.applyResyncToWorktree(
		context.Background(),
		worktree,
		"",
		ResolvedTargetMetadata{
			PruneMode: v1alpha3.PruneAlways, Namespace: "apps", Name: "shop", IgnoredFiles: ignored,
		},
		desired,
		resyncScopePtr(gvr, ""),
	)
	return changed, err
}

// secondCopyIssues is the second-copy issues of a refusal, failing the test when err is no refusal.
func secondCopyIssues(t *testing.T, err error) []manifestanalyzer.AcceptanceIssue {
	t.Helper()
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused, "the write must be refused: %v", err)
	var out []manifestanalyzer.AcceptanceIssue
	for _, iss := range refused.Issues {
		if iss.Kind == manifestanalyzer.IssueSecondCopy {
			out = append(out, iss)
		}
	}
	require.NotEmpty(t, out, "the refusal must be a second copy: %v", err)
	return out
}

// assertNotWritten fails when the worktree holds rel.
func assertNotWritten(t *testing.T, worktree *gogit.Worktree, rel string) {
	t.Helper()
	_, err := os.Stat(filepath.Join(worktree.Filesystem().Root(), rel))
	assert.ErrorIs(t, err, fs.ErrNotExist, "%s must not be written", rel)
}

const legacyAPIConfigMap = "apiVersion: v1\nkind: ConfigMap\n" +
	"metadata:\n  name: api\n  namespace: default\ndata:\n  color: blue\n"

// A live write of a Pod that an ignored manifest declares is refused, naming the ignored file and the
// path the operator would have written.
func TestSecondCopy_ALiveWriteOfAnObjectAnIgnoredFileDeclaresIsRefused(t *testing.T) {
	remotePath := t.TempDir() + "/remote.git"
	createBareRepo(t, remotePath)
	remoteURL := "file://" + remotePath
	simulateClientCommitOnDisk(t, remoteURL, "main", "legacy-old.yaml",
		"apiVersion: v1\nkind: Pod\nmetadata:\n  name: pod-x\n  namespace: default\n")

	worker, err := newTestBranchWorker(remoteURL, "test-repo", "main")
	require.NoError(t, err)
	event := createTestEvent(t, "pod-x")
	event.IgnoredFiles = []string{"legacy-*.yaml"}
	pendingWrite, err := worker.buildGroupedPendingWrite(worker.ctx, []Event{event})
	require.NoError(t, err)

	err = worker.commitPendingWrites([]PendingWrite{*pendingWrite})
	issues := secondCopyIssues(t, err)
	require.Len(t, issues, 1)
	assert.Contains(t, issues[0].Message, "Pod default/pod-x is declared in legacy-old.yaml")
	assert.Contains(t, issues[0].Message, `spec.ignoredFiles entry "legacy-*.yaml"`)
	assert.Contains(t, issues[0].Message, "default/pods/pod-x.yaml")
	assert.Contains(t, issues[0].Message, "remove the pattern so the operator owns the file")
	assert.Equal(t, manifestanalyzer.ActorPlatformOperator, issues[0].Actor)
}

// A live write of another object of the same type is committed while the ignored file declares one:
// the check refuses the conflicting object only.
func TestSecondCopy_ALiveWriteOfAnotherObjectIsCommitted(t *testing.T) {
	remotePath := t.TempDir() + "/remote.git"
	createBareRepo(t, remotePath)
	remoteURL := "file://" + remotePath
	simulateClientCommitOnDisk(t, remoteURL, "main", "legacy-old.yaml",
		"apiVersion: v1\nkind: Pod\nmetadata:\n  name: pod-x\n  namespace: default\n")

	worker, err := newTestBranchWorker(remoteURL, "test-repo", "main")
	require.NoError(t, err)
	event := createTestEvent(t, "pod-y")
	event.IgnoredFiles = []string{"legacy-*.yaml"}
	pendingWrite, err := worker.buildGroupedPendingWrite(worker.ctx, []Event{event})
	require.NoError(t, err)

	require.NoError(t, worker.commitPendingWrites([]PendingWrite{*pendingWrite}))
}

// The first resync of a type plans every watched object of it from the cluster, so the conflict shows
// at adoption: the resync is refused and writes nothing.
func TestSecondCopy_TheFirstResyncOfItsTypeIsRefused(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/api.yaml", legacyAPIConfigMap)

	_, err := resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"},
		desiredCM("api", "blue"), desiredCM("web", "green"))
	issues := secondCopyIssues(t, err)
	require.Len(t, issues, 1, "only the object the ignored file declares conflicts")
	assert.Contains(t, issues[0].Message, "ConfigMap default/api is declared in legacy/api.yaml")
	assert.Contains(t, issues[0].Message, `spec.ignoredFiles entry "legacy/"`)
	assert.Contains(t, issues[0].Message, "default/configmaps/api.yaml")
	assertNotWritten(t, worktree, "default/configmaps/api.yaml")
	assertNotWritten(t, worktree, "default/configmaps/web.yaml")
}

// A document without a namespace matches the object in any namespace: Flux's targetNamespace, Argo
// CD's destination namespace or a Helm release may set it.
func TestSecondCopy_ADocumentWithoutANamespaceMatchesAnyNamespace(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/api.yaml",
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: api\ndata:\n  color: blue\n")

	_, err := resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"}, desiredCM("api", "blue"))
	issues := secondCopyIssues(t, err)
	assert.Contains(t, issues[0].Message, "legacy/api.yaml")
}

// A document in another namespace is another object, and refuses nothing.
func TestSecondCopy_ADocumentInAnotherNamespaceRefusesNothing(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/api.yaml",
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: api\n  namespace: other\n")

	_, err := resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"}, desiredCM("api", "blue"))
	require.NoError(t, err)
}

// An ignored file declaring an object the WatchRule leaves out (its objectSelector does not select
// it, so no resync or event plans it) refuses nothing: that is how a team keeps a manifest by hand.
func TestSecondCopy_AnObjectTheWatchRuleLeavesOutRefusesNothing(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/api.yaml", legacyAPIConfigMap)

	changed, err := resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"}, desiredCM("web", "green"))
	require.NoError(t, err)
	assert.True(t, changed, "the selected object is mirrored")
	got, readErr := os.ReadFile(filepath.Join(worktree.Filesystem().Root(), "legacy/api.yaml"))
	require.NoError(t, readErr)
	assert.Equal(t, legacyAPIConfigMap, string(got), "the team's file is left alone")
}

// Two watched types resync on their own, in either order, and one of them is in conflict: the other
// commits, and the conflicting one is refused naming its object. A resync of the conflicting type
// after the fix commits: either fix the message names clears it.
func TestSecondCopy_TwoTypesResyncInEitherOrderAndOnlyTheConflictingOneIsRefused(t *testing.T) {
	ignored := []string{"legacy/"}
	resyncServices := func(t *testing.T, worktree *gogit.Worktree) {
		t.Helper()
		changed, err := resyncOfType(t, worktree, servicesGVR, ignored, desiredService("api"))
		require.NoError(t, err, "the clean type commits")
		assert.True(t, changed)
	}
	resyncConfigMaps := func(t *testing.T, worktree *gogit.Worktree) {
		t.Helper()
		_, err := resyncOfType(t, worktree, configMapsGVR, ignored, desiredCM("api", "blue"))
		issues := secondCopyIssues(t, err)
		assert.Contains(t, issues[0].Message, "ConfigMap default/api")
		assertNotWritten(t, worktree, "default/configmaps/api.yaml")
	}
	for _, order := range []struct {
		name  string
		steps []func(*testing.T, *gogit.Worktree)
	}{
		{"services first", []func(*testing.T, *gogit.Worktree){resyncServices, resyncConfigMaps}},
		{"configmaps first", []func(*testing.T, *gogit.Worktree){resyncConfigMaps, resyncServices}},
	} {
		t.Run(order.name, func(t *testing.T) {
			worktree := newWorktreeForTest(t)
			seedPlacedManifest(t, worktree, "legacy/api.yaml", legacyAPIConfigMap)
			for _, step := range order.steps {
				step(t, worktree)
			}
			_, err := os.Stat(filepath.Join(worktree.Filesystem().Root(), "default/services/api.yaml"))
			require.NoError(t, err, "the clean type's object is in Git")

			// Leaving the object out of the WatchRule clears the conflict.
			_, err = resyncOfType(t, worktree, configMapsGVR, ignored)
			require.NoError(t, err)

			// So does removing the pattern: the operator then owns legacy/api.yaml and edits it there.
			_, err = resyncOfType(t, worktree, configMapsGVR, nil, desiredCM("api", "green"))
			require.NoError(t, err)
			assertNotWritten(t, worktree, "default/configmaps/api.yaml")
			got, readErr := os.ReadFile(filepath.Join(worktree.Filesystem().Root(), "legacy/api.yaml"))
			require.NoError(t, readErr)
			assert.Contains(t, string(got), "color: green")
		})
	}
}

// An ignored JSON manifest is a file the operator cannot manage yet: removing the pattern would only
// turn it into a foreign file, so the message says to rewrite it as YAML or leave the object out.
func TestSecondCopy_AnIgnoredJSONManifestGetsTheRewriteAsYAMLFix(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/settings.json",
		`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"settings","namespace":"default"}}`)

	_, err := resyncOfType(t, worktree, configMapsGVR, []string{"*.json"}, desiredCM("settings", "blue"))
	issues := secondCopyIssues(t, err)
	msg := issues[0].Message
	assert.Contains(t, msg, "legacy/settings.json")
	assert.Contains(t, msg, "rewrite the file as YAML")
	assert.Contains(t, msg, "leave the object out with the WatchRule's objectSelector")
	assert.NotContains(t, msg, "remove the pattern")
}

// An ignored List declares its items: Flux, Argo CD and kustomize apply each item, so a watched item
// is refused like a document of its own. The operator does not manage a List's items, so the fix is
// to rewrite the file, never to remove the pattern.
func TestSecondCopy_AnItemOfAnIgnoredListIsRefused(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/list.yaml", "apiVersion: v1\nkind: List\nitems:\n"+
		"- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: api\n    namespace: default\n"+
		"  data:\n    color: blue\n")

	_, err := resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"}, desiredCM("api", "blue"))
	issues := secondCopyIssues(t, err)
	msg := issues[0].Message
	assert.Contains(t, msg, "ConfigMap default/api is declared in legacy/list.yaml")
	assert.Contains(t, msg, "rewrite the file as one document per object")
	assert.NotContains(t, msg, "remove the pattern")
	assertNotWritten(t, worktree, "default/configmaps/api.yaml")
}

// A chart's file is chart material whatever the patterns say: a chart's static template declaring the
// object refuses nothing, with the chart named in spec.ignoredFiles or not.
func TestSecondCopy_AChartsTemplateRefusesNothing(t *testing.T) {
	for _, ignored := range [][]string{nil, {"chart/"}} {
		worktree := newWorktreeForTest(t)
		seedPlacedManifest(t, worktree, "chart/Chart.yaml", "apiVersion: v2\nname: shop\nversion: 0.1.0\n")
		seedPlacedManifest(t, worktree, "chart/templates/api.yaml", legacyAPIConfigMap)

		_, err := resyncOfType(t, worktree, configMapsGVR, ignored, desiredCM("api", "blue"))
		require.NoError(t, err, "ignored = %v", ignored)
	}
}

// folderRuleKinds are the refusals of the folder rule: what a GitTarget's folder may hold, and where
// the operator may write in it.
func folderRuleKinds() []manifestanalyzer.IssueKind {
	return []manifestanalyzer.IssueKind{
		manifestanalyzer.IssueNonKRM,
		manifestanalyzer.IssueInvalidYAML,
		manifestanalyzer.IssueForeignFile,
		manifestanalyzer.IssueForeignSymlink,
		manifestanalyzer.IssueChartAtRoot,
		manifestanalyzer.IssueWriteIntoChart,
		manifestanalyzer.IssueIgnoreShadowsManaged,
		manifestanalyzer.IssueSecondCopy,
	}
}

// fixPhrases are what a refusal says to do: one of them names the fix.
func fixPhrases() []string {
	return []string{
		"remove it", "remove the pattern", "name it in spec.ignoredFiles", "name the file in spec.ignoredFiles",
		"leave the object out", "point spec.path", "rewrite the file as", "Remove the pattern",
		"remove it and name only specific files", "fix the YAML",
	}
}

// Every refusal of the folder rule carries its fix in the message a GitTarget's condition shows. Each
// kind is raised from a folder or a write that earns it, so a new message without a fix fails here.
func TestFolderRule_EveryRefusalCarriesItsFix(t *testing.T) {
	var issues []manifestanalyzer.AcceptanceIssue
	structural := func(fsys fstest.MapFS) {
		store := manifestanalyzer.BuildStore(context.Background(), fsys, nil)
		issues = append(issues, manifestanalyzer.AcceptStructureOnly(store).Issues...)
	}
	structural(fstest.MapFS{
		"notes.yaml":  {Data: []byte("just: data\n")},
		"broken.yaml": {Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: [\n")},
		"deploy.sh":   {Data: []byte("#!/bin/sh\n")},
		"link":        {Mode: fs.ModeSymlink | 0o777, Data: []byte("notes.yaml")},
	})
	structural(fstest.MapFS{"Chart.yaml": {Data: []byte("apiVersion: v2\nname: shop\nversion: 0.1.0\n")}})
	_, shadow := manifestanalyzer.ParseIgnorePatterns([]string{"*"})
	issues = append(issues, shadow...)

	worktree := newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "default/Chart.yaml", "apiVersion: v2\nname: default\nversion: 0.1.0\n")
	_, err := resyncOfType(t, worktree, configMapsGVR, nil, desiredCM("api", "blue"))
	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	issues = append(issues, refused.Issues...)

	worktree = newWorktreeForTest(t)
	seedPlacedManifest(t, worktree, "legacy/api.yaml", legacyAPIConfigMap)
	_, err = resyncOfType(t, worktree, configMapsGVR, []string{"legacy/"}, desiredCM("api", "blue"))
	issues = append(issues, secondCopyIssues(t, err)...)

	seen := make(map[manifestanalyzer.IssueKind]bool)
	for _, iss := range issues {
		seen[iss.Kind] = true
		msg := (&manifestanalyzer.AcceptanceRefusedError{Issues: []manifestanalyzer.AcceptanceIssue{iss}}).BlockMessage()
		if !containsAny(msg, fixPhrases()) {
			t.Errorf("refusal %s carries no fix: %q", iss.Kind, msg)
		}
	}
	for _, kind := range folderRuleKinds() {
		assert.True(t, seen[kind], "no scenario raised %s", kind)
	}
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
