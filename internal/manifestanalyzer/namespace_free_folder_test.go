// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// namespaceFreeMapper serves a namespaced ConfigMap and a cluster-scoped ClusterRole, the two
// shapes a namespace-free folder's documents come in.
func namespaceFreeMapper() typeset.Lookup {
	return typeset.NewSnapshotRegistry(typeset.Snapshot{Generation: 1, Entries: []typeset.Entry{
		{
			GVK:        schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			GVR:        schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			Namespaced: true,
			Allowed:    true,
		},
		{
			GVK: schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
			GVR: schema.GroupVersionResource{
				Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles",
			},
			Namespaced: false,
			Allowed:    true,
		},
	}})
}

func namespaceFreeConfigMap(name, namespace string) string {
	doc := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n"
	if namespace != "" {
		doc += "  namespace: " + namespace + "\n"
	}
	return doc + "data:\n  color: green\n"
}

// otherNamespaceIssues builds the folder as the writer does for a target declared namespace-free
// with one source namespace, and returns the documents it refuses.
func otherNamespaceIssues(t *testing.T, files fstest.MapFS, lookup typeset.Lookup, source string) []AcceptanceIssue {
	t.Helper()
	store := buildStore(context.Background(), collectFiles(files), lookup, WriterAllowlist(),
		WithDeclaredNamespace(source))
	return DocumentInOtherNamespaceRefusal(store, source)
}

// TestDocumentInOtherNamespaceRefusal_RefusesADocumentNamingAnotherNamespace is the folder that broke:
// a file names a namespace the folder does not hold, so the live object of the folder's namespace
// never matches it, and the next edit would write a second file for it.
func TestDocumentInOtherNamespaceRefusal_RefusesADocumentNamingAnotherNamespace(t *testing.T) {
	issues := otherNamespaceIssues(t, fstest.MapFS{
		"configmap-none.yaml": {Data: []byte(namespaceFreeConfigMap("none", ""))},
		"configmap-shop.yaml": {Data: []byte(namespaceFreeConfigMap("shop-config", "shop"))},
	}, namespaceFreeMapper(), "repo-a")

	require.Len(t, issues, 1)
	issue := issues[0]
	assert.Equal(t, IssueDocumentInOtherNamespace, issue.Kind)
	assert.Equal(t, "configmap-shop.yaml", issue.Path, "the message names the file to fix")
	assert.Contains(t, issue.Message, `ConfigMap "shop-config" is in namespace "shop"`)
	assert.Contains(t, issue.Message, `belongs to namespace "repo-a"`)
	assert.True(t, issue.Solvable)
	assert.Equal(t, ActorRepositoryAuthor, issue.Actor, "an edit of a file fixes it, not of the GitTarget")
}

// TestDocumentInOtherNamespaceRefusal_RefusesANestedKustomizationNamespace: the effective namespace
// counts, not only a namespace line. A nested kustomization that puts its documents in shop breaks
// the folder the same way, and the message names the kustomization that does it.
func TestDocumentInOtherNamespaceRefusal_RefusesANestedKustomizationNamespace(t *testing.T) {
	files := fstest.MapFS{
		"shop/kustomization.yaml": {Data: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nnamespace: shop\nresources:\n  - config.yaml\n")},
		"shop/config.yaml": {Data: []byte(namespaceFreeConfigMap("config", ""))},
	}
	for name, lookup := range map[string]typeset.Lookup{
		"with the cluster's types": namespaceFreeMapper(),
		"structure only":           nil,
	} {
		t.Run(name, func(t *testing.T) {
			issues := otherNamespaceIssues(t, files, lookup, "repo-a")
			require.Len(t, issues, 1)
			assert.Equal(t, "shop/config.yaml", issues[0].Path)
			assert.Contains(t, issues[0].Message, "the namespace field of shop/kustomization.yaml")
		})
	}
}

// TestDocumentInOtherNamespaceRefusal_AcceptsTheFoldersOwnNamespace: a document that names the
// folder's own source namespace is how an older folder moves over. It stays accepted; the writer
// takes the line out at its first edit. A kustomization naming that namespace is accepted too.
func TestDocumentInOtherNamespaceRefusal_AcceptsTheFoldersOwnNamespace(t *testing.T) {
	issues := otherNamespaceIssues(t, fstest.MapFS{
		"own.yaml": {Data: []byte(namespaceFreeConfigMap("own", "repo-a"))},
		"sub/kustomization.yaml": {Data: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nnamespace: repo-a\nresources:\n  - config.yaml\n")},
		"sub/config.yaml": {Data: []byte(namespaceFreeConfigMap("config", ""))},
	}, namespaceFreeMapper(), "repo-a")

	assert.Empty(t, issues)
}

// TestDocumentInOtherNamespaceRefusal_SkipsAClusterScopedDocument: no applier puts a cluster-scoped
// object in a namespace, so a namespace line in one cannot split an identity. Only the cluster's
// types can say a type is cluster-scoped.
func TestDocumentInOtherNamespaceRefusal_SkipsAClusterScopedDocument(t *testing.T) {
	role := "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n" +
		"  name: reader\n  namespace: shop\nrules: []\n"
	issues := otherNamespaceIssues(t, fstest.MapFS{"role.yaml": {Data: []byte(role)}},
		namespaceFreeMapper(), "repo-a")

	assert.Empty(t, issues)
}

// TestDocumentInOtherNamespaceRefusal_CountsAnyNamespaceWithoutASourceNamespace is the scan of a folder
// nobody has connected: there is no source namespace yet, so any namespace a document names counts.
func TestDocumentInOtherNamespaceRefusal_CountsAnyNamespaceWithoutASourceNamespace(t *testing.T) {
	issues := otherNamespaceIssues(t, fstest.MapFS{
		"a.yaml":    {Data: []byte(namespaceFreeConfigMap("a", "repo-a"))},
		"none.yaml": {Data: []byte(namespaceFreeConfigMap("none", ""))},
	}, nil, "")

	require.Len(t, issues, 1)
	assert.Equal(t, "a.yaml", issues[0].Path)
	assert.Contains(t, issues[0].Message, "no document names a namespace")
}

// TestGitPathRefusalReason_DocumentInOtherNamespace pins the reason the refusal reaches the
// GitTarget's status under, which is what a consumer alerts on.
func TestGitPathRefusalReason_DocumentInOtherNamespace(t *testing.T) {
	refused := &AcceptanceRefusedError{Issues: []AcceptanceIssue{{Kind: IssueDocumentInOtherNamespace}}}
	assert.Equal(t, "DocumentInOtherNamespace", GitPathRefusalReason(refused))
}
