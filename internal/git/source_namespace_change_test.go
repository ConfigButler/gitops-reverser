// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// namespaceFreeFixture is a GitTarget that writes no namespace, with the ConfigMap x=x1 of the one
// namespace its WatchRule watches, "default", in Git.
type namespaceFreeFixture struct {
	*echoFixture

	rule  *configv1alpha3.WatchRule
	asked []itypes.ResourceReference
}

func newNamespaceFreeFixture(t *testing.T, slug string) *namespaceFreeFixture {
	t.Helper()
	f := &namespaceFreeFixture{echoFixture: newEchoFixtureWith(t, slug, configv1alpha3.PruneOnEvent, nil,
		map[string]string{echoFile("x"): namespaceFree(echoDocument("x", "x1"))})}
	var target configv1alpha3.GitTarget
	require.NoError(t, f.worker.Client.Get(t.Context(), keyOf(echoTarget), &target))
	serialize := false
	target.Spec.SerializeNamespace = &serialize
	require.NoError(t, f.worker.Client.Update(t.Context(), &target))
	f.rule = sourceNamespaceRule("content", echoTarget, "default")
	f.rule.Namespace = "default"
	require.NoError(t, f.worker.Client.Create(t.Context(), f.rule))
	f.loop.defaultWindow = commitWindowDefaults{idleTimeout: time.Hour, maxDuration: time.Hour}
	f.worker.resyncRecheck = func(target itypes.ResourceReference) { f.asked = append(f.asked, target) }
	return f
}

func namespaceFree(document string) string {
	return strings.ReplaceAll(document, "  namespace: default\n", "")
}

// watch points the GitTarget's only WatchRule at another namespace.
func (f *namespaceFreeFixture) watch(namespace string) {
	f.t.Helper()
	f.rule.Spec.Rules[0].SourceNamespace = namespace
	require.NoError(f.t, f.worker.Client.Update(f.t.Context(), f.rule))
}

// writeIn is a live update by alice of the ConfigMap name of namespace.
func (f *namespaceFreeFixture) writeIn(namespace, name, value string) {
	event := echoEvent(name, value)
	event.UserInfo.Username = "alice"
	event.Identifier.Namespace = namespace
	event.Object.SetNamespace(namespace)
	f.loop.handleQueueItem(WorkItem{Request: &WriteRequest{Events: []Event{event}}})
}

// publish closes the open windows and pushes what they commit.
func (f *namespaceFreeFixture) publish() {
	f.loop.closeWindowsBeforeResync(echoTarget, "default")
	f.loop.endWake(0)
	f.loop.pushPending()
}

// An edit waits in a commit window while the WatchRule is pointed at another namespace, and the window's
// timer fires before the watch plane moves its streams, so the render-fidelity gate is still open for the
// namespace the rule left. The document names no namespace, so written now it would be a second document of
// one identity. It is left out, counted, and the GitTarget's snapshots are asked for again.
func TestNamespaceFreeFolder_AnEditOfTheNamespaceItLeftIsNotWritten(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)
	f := newNamespaceFreeFixture(t, "namespace-left-edit")
	gate, target, scope := NewRenderFidelityGate(), itypes.NewResourceReference(echoTarget, "default"),
		echoScope().Collection
	f.worker.renderFidelityGate = gate
	_, revisions := gate.Reconcile(target, []itypes.CollectionKey{scope}, []itypes.CollectionKey{scope})
	gate.RecordScopeClean(target, revisions[scope], scope)
	edit := echoEvent("x", "x2")
	edit.SourceCollection = scope
	f.writeWindow(edit)
	require.Len(t, f.loop.windows.all(), 1)

	f.watch("billing")
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	f.loop.pushPending()

	assert.Equal(t, namespaceFree(echoDocument("x", "x1")), f.onMain(echoFile("x")))
	assert.Empty(t, f.loop.windows.all())
	assert.Equal(t, int64(1), writesDropped(t, reader, writeDropNamespaceNotWatched))
	assert.Equal(t, []itypes.ResourceReference{target}, f.asked)
}

// A window can hold edits from before and after the change. Those of the namespace watched now commit; the
// save attached to it fails, because the commit does not hold everything its author wrote.
func TestNamespaceFreeFolder_ASaveAcrossTheChangeCommitsTheRestAndFails(t *testing.T) {
	f := newNamespaceFreeFixture(t, "namespace-left-save")
	f.writeIn("default", "x", "x2")
	f.watch("billing")
	f.writeIn("billing", "z", "z1")
	save := attachReq("alice", time.Hour)
	save.GitTargetName = echoTarget
	f.loop.handleQueueItem(WorkItem{Attach: save})

	f.publish()

	assert.Equal(t, namespaceFree(echoDocument("x", "x1")), f.onMain(echoFile("x")), "the edit of default")
	assert.Equal(t, namespaceFree(echoDocument("z", "z1")),
		f.onMain(strings.ReplaceAll(echoFile("z"), "/default/", "/billing/")), "the edit of billing")
	outcome, ok := f.worker.LookupCommitRequestOutcome(save.Namespace, save.Name, save.UID)
	require.True(t, ok)
	require.ErrorIs(t, outcome.Err, errNamespaceNotWatched)
}

// A snapshot of the namespace the rule left waits on the queue: it is discarded, not written as the
// namespace watched now, and a fresh one is asked for.
func TestNamespaceFreeFolder_ASnapshotOfTheNamespaceItLeftIsDiscarded(t *testing.T) {
	f := newNamespaceFreeFixture(t, "namespace-left-snapshot")
	f.watch("billing")
	scope := echoScope()
	result := make(chan ResyncResult, 1)
	f.loop.handleResyncRequest(&ResyncRequest{
		GitTargetName: echoTarget, GitTargetNamespace: "default", Scope: &scope, Initial: true,
		Desired: []manifestanalyzer.DesiredResource{echoDesired("x", "x2")}, Result: result,
	})
	f.publish()

	require.ErrorIs(t, (<-result).Err, ErrResyncDiscarded)
	assert.Equal(t, namespaceFree(echoDocument("x", "x1")), f.onMain(echoFile("x")))
	assert.Equal(t, []itypes.ResourceReference{itypes.NewResourceReference(echoTarget, "default")}, f.asked)
}
