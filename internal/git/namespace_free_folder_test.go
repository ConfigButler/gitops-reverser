// SPDX-License-Identifier: Apache-2.0

package git

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// A folder declared namespace-free (spec.serializeNamespace: false) says that none of its documents
// names a namespace. A file that does is never matched to the live object of the folder's one source
// namespace, so the first edit of that object writes a second file, and an applier that sets the
// namespace for the whole folder then builds two objects with one identity. These pin that the
// folder is refused before anything is written to it: at the write, and when a refresh reads a push.

const billingCheckoutConfig = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: checkout-config\n" +
	"  namespace: billing\ndata:\n  color: red\n"

// TestNamespaceFreeFolder_RefusesTheWriteIntoAFolderWithADocumentOfAnotherNamespace: the edit of
// shop/checkout-config would not find the document of billing, and would write a second file.
func TestNamespaceFreeFolder_RefusesTheWriteIntoAFolderWithADocumentOfAnotherNamespace(t *testing.T) {
	worktree := newWorktreeForTest(t)
	root := worktree.Filesystem().Root()
	seedFile(t, root, "checkout-config.yaml", billingCheckoutConfig)

	err := flushWithNamespacePolicy(t, worktree, serializeNamespacePolicy(false, "shop"),
		namespaceProbeEvent("shop", "checkout-config", "green"))

	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "DocumentInOtherNamespace", manifestanalyzer.GitPathRefusalReason(refused))
	assert.Contains(t, refused.BlockMessage(), "path=checkout-config.yaml")
	assert.Contains(t, refused.BlockMessage(), "actor=repository-author")
	assert.NoFileExists(t, filepath.Join(root, "shop/configmaps/checkout-config.yaml"),
		"a refused flush writes no second file")
	assert.Equal(t, billingCheckoutConfig, readWorktreeFile(t, worktree, "checkout-config.yaml"))
}

// TestNamespaceFreeFolder_EditsADocumentOfItsOwnNamespaceAndTakesTheLineOut is how an older folder
// moves over: its documents name the namespace the folder holds. They are accepted, and the first
// edit takes the line out in place.
func TestNamespaceFreeFolder_EditsADocumentOfItsOwnNamespaceAndTakesTheLineOut(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedFile(t, worktree.Filesystem().Root(), "checkout-config.yaml",
		strings.ReplaceAll(billingCheckoutConfig, "billing", "shop"))

	require.NoError(t, flushWithNamespacePolicy(t, worktree, serializeNamespacePolicy(false, "shop"),
		namespaceProbeEvent("shop", "checkout-config", "green")))

	body := readWorktreeFile(t, worktree, "checkout-config.yaml")
	assert.Contains(t, body, "color: green", "the edit lands in the document that was there")
	assert.NotContains(t, body, "namespace:", "and takes its namespace line out")
	assert.NoFileExists(t, filepath.Join(worktree.Filesystem().Root(), "shop/configmaps/checkout-config.yaml"))
}

// TestNamespaceFreeFolder_LeavesAnIgnoredFileOut: a file spec.ignoredFiles names is not the
// operator's, so the namespace it names does not refuse the folder.
func TestNamespaceFreeFolder_LeavesAnIgnoredFileOut(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedFile(t, worktree.Filesystem().Root(), "legacy/billing.yaml",
		strings.ReplaceAll(billingCheckoutConfig, "checkout-config", "legacy-config"))

	event := namespaceProbeEvent("shop", "checkout-config", "green")
	event.IgnoredFiles = []string{"/legacy/"}
	require.NoError(t, flushWithNamespacePolicy(t, worktree, serializeNamespacePolicy(false, "shop"), event))
}

// TestNamespaceFreeFolder_JudgesNothingWithoutOneSourceNamespace: with two source namespaces the
// configuration itself is refused, under its own reason, and a document cannot be told to belong to
// the wrong one of several.
func TestNamespaceFreeFolder_JudgesNothingWithoutOneSourceNamespace(t *testing.T) {
	worktree := newWorktreeForTest(t)
	seedFile(t, worktree.Filesystem().Root(), "checkout-config.yaml", billingCheckoutConfig)

	err := flushWithNamespacePolicy(t, worktree, serializeNamespacePolicy(false, "billing", "shop"),
		namespaceProbeEvent("shop", "checkout-config", "green"))

	var refused *manifestanalyzer.AcceptanceRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "MultipleSourceNamespaces", manifestanalyzer.GitPathRefusalReason(refused))
}

// TestRefresh_RefusesAPushThatBringsADocumentOfAnotherNamespace: somebody pushes a file naming
// another namespace into a namespace-free folder. That is no Kubernetes event, so the refresher's
// read is what finds it, before the next edit is written. The document of the folder's own
// namespace beside it stays accepted, and a folder not declared namespace-free is not judged.
func TestRefresh_RefusesAPushThatBringsADocumentOfAnotherNamespace(t *testing.T) {
	h := newRefreshHarness(t, "refresh-namespace-free-folder")
	h.publish("prime")
	h.contend("team-a/billing.yaml", billingCheckoutConfig)

	namespaceFree := false
	h.scanVerdicts = nil
	h.loop.handleRefreshRequest(&RefreshRequest{
		Target: h.target, Path: h.path, MaxAge: time.Nanosecond,
		SerializeNamespace: &namespaceFree, SourceNamespaces: SourceNamespaceSet{Namespaces: []string{"default"}},
	})

	refused := h.lastScanVerdict(t)
	require.NotNil(t, refused, "the push made the folder unwritable, and the read must say so")
	assert.Equal(t, "DocumentInOtherNamespace", manifestanalyzer.GitPathRefusalReason(refused))
	require.Len(t, refused.Issues, 1, "prime names the folder's own namespace and is accepted")
	assert.Equal(t, "billing.yaml", refused.Issues[0].Path, "relative to spec.path, as every refusal is")

	h.scanVerdicts = nil
	h.refresh(time.Nanosecond)
	assert.Nil(t, h.lastScanVerdict(t), "a folder whose documents carry their namespace may hold several")
}

// TestRefresh_JudgesNoDocumentWhileNoWatchRuleNamesTheTarget: a GitTarget made before its WatchRule
// has only its own namespace to stand in for the source namespace. On a remote source cluster that is
// the wrong one: the folder's documents may name the namespace the coming rule watches there. So the
// read refuses nothing until a rule names the target.
func TestRefresh_JudgesNoDocumentWhileNoWatchRuleNamesTheTarget(t *testing.T) {
	h := newRefreshHarness(t, "refresh-namespace-free-folder-before-its-rule")
	h.publish("prime")
	h.contend("team-a/billing.yaml", billingCheckoutConfig)

	namespaceFree := false
	h.scanVerdicts = nil
	h.loop.handleRefreshRequest(&RefreshRequest{
		Target: h.target, Path: h.path, MaxAge: time.Nanosecond, SerializeNamespace: &namespaceFree,
		SourceNamespaces: SourceNamespaceSet{Namespaces: []string{"default"}, Assumed: true},
	})
	assert.Nil(t, h.lastScanVerdict(t), "the target's own namespace only stands in until a rule names one")
}
