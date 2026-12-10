// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// claimedBefore gives cr the status of a claim this process did not make: by the process before it, or
// filled in by somebody with write access to commitrequests/status. The two cannot be told apart.
func claimedBefore(cr *configv1alpha3.CommitRequest) *configv1alpha3.CommitRequest {
	cr = withInProgress(cr)
	cr.Status.Author = &configv1alpha3.AttributedAuthor{
		Username: "victim@example.com", Attribution: configv1alpha3.AuthorAttributionResolved,
	}
	return cr
}

// onSource names the GitTarget's namespace, as a request on a source cluster must.
func onSource(cr *configv1alpha3.CommitRequest) *configv1alpha3.CommitRequest {
	cr.Spec.GitTargetRef.Namespace = "default"
	return cr
}

// requireInterrupted asserts the stored request name ended Interrupted, and reports no author or commit:
// nothing this process knows.
func requireInterrupted(t *testing.T, c client.Client, name string) {
	t.Helper()
	got := fetchCommitRequest(t, c, name)
	requireCondition(t, got, ConditionTypeReady, metav1.ConditionFalse, crReasonInterrupted)
	requireCondition(t, got, ConditionTypeStalled, metav1.ConditionTrue, crReasonInterrupted)
	assert.Nil(t, got.Status.LastCommit)
}

// A save does not continue in another process, and no status makes it: a request that says it is claimed
// ends Interrupted when this process did not claim it. Nothing is attached, for the person its status
// names or any other, and no creator is looked up.
func TestCommitRequestClaim_AClaimOfAnotherProcessEndsInterrupted(t *testing.T) {
	c := newCommitRequestClient(t, nil, claimedBefore(newCommitRequest("save")))
	f := committed()
	authors := jane()
	serveStep(t, &commitRequestCore{reader: c, finalizer: f, authors: authors,
		inFlight: &CommitRequestsInFlight{}}, controlPath(c), "save")

	assert.Empty(t, f.calls)
	assert.Zero(t, authors.lookups())
	requireInterrupted(t, c, "save")
	assert.Nil(t, fetchCommitRequest(t, c, "save").Status.Author)
}

// The same on the control cluster when the request is not that path's to serve, or its GitTarget is gone:
// a save GitOps Reverser filed for a GitTarget that mirrors another cluster is one, and nothing else would
// ever end it.
func TestCommitRequestClaim_TheControlClusterEndsAnyClaimNobodyHolds(t *testing.T) {
	elsewhere := &configv1alpha3.GitTarget{ObjectMeta: metav1.ObjectMeta{Name: "another", Namespace: "default"}}
	for name, objects := range map[string][]client.Object{
		"its GitTarget mirrors another cluster": {mirroringTarget("remote"), kubeconfigProvider("remote", true)},
		"its GitTarget is gone":                 {elsewhere},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitRequestClient(t, nil, append(objects, claimedBefore(newCommitRequest("window-1")))...)
			f := committed()
			serveStep(t, &commitRequestCore{reader: c, finalizer: f, inFlight: &CommitRequestsInFlight{}},
				controlPath(c), "window-1")
			assert.Empty(t, f.calls)
			requireInterrupted(t, c, "window-1")
		})
	}
}

// Two paths of one process can see one request. The one that did not claim it leaves it to the other.
func TestCommitRequestClaim_AClaimOfAnotherPathIsLeftAlone(t *testing.T) {
	c := newCommitRequestClient(t, nil, onSource(newCommitRequest("save")),
		mirroringTarget("remote"), kubeconfigProvider("remote", true))
	inFlight := &CommitRequestsInFlight{}
	f := &fakeFinalizer{}
	owner := &commitRequestCore{reader: c, finalizer: f, inFlight: inFlight}
	serveStep(t, owner, watcherPath(c, "remote", true), "save")
	require.Len(t, f.calls, 1)

	serveStep(t, &commitRequestCore{reader: c, finalizer: f, inFlight: inFlight}, controlPath(c), "save")
	assert.Equal(t, metav1.ConditionUnknown, commitRequestReady(t, c, "save").Status, "still running")
	assert.Len(t, f.calls, 1)
}

// On a source cluster only the owner ends a claim it does not know: another GitOps Reverser may serve
// requests there.
func TestCommitRequestClaim_OnASourceClusterOnlyTheOwnerEndsAClaim(t *testing.T) {
	c := newCommitRequestClient(t, nil, claimedBefore(onSource(newCommitRequest("save"))),
		mirroringTarget("remote"), kubeconfigProvider("remote", true), kubeconfigProvider("other", true))
	core := &commitRequestCore{reader: c, finalizer: &fakeFinalizer{}, inFlight: &CommitRequestsInFlight{}}

	serveStep(t, core, watcherPath(c, "other", true), "save")
	assert.Equal(t, metav1.ConditionUnknown, commitRequestReady(t, c, "save").Status)
	serveStep(t, core, watcherPath(c, "remote", true), "save")
	requireInterrupted(t, c, "save")
}

// Once claimed, the author is looked up no more, and a status written over while the save runs changes
// neither who it is for nor, after the next step, what it reports.
func TestCommitRequestClaim_AStatusWrittenOverDuringTheSaveIsPutRight(t *testing.T) {
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	f := &fakeFinalizer{}
	authors := jane()
	core := &commitRequestCore{reader: c, finalizer: f, authors: authors, inFlight: &CommitRequestsInFlight{}}
	serveStep(t, core, controlPath(c), "save")

	stored := fetchCommitRequest(t, c, "save")
	claimedBefore(&stored)
	stored.Status.LastCommit = madeCommit("f0f0")
	require.NoError(t, c.Status().Update(context.Background(), &stored))
	serveStep(t, core, controlPath(c), "save")

	require.Len(t, f.calls, 2)
	assert.Equal(t, janeUser, f.calls[1].Author)
	assert.Equal(t, 1, authors.lookups())
	assert.Equal(t, janeStatus(), fetchCommitRequest(t, c, "save").Status.Author)

	f.resolved, f.result = true, git.FinalizeResult{Outcome: git.FinalizeNoOpenWindow, Branch: "main"}
	serveStep(t, core, controlPath(c), "save")
	ended := fetchCommitRequest(t, c, "save")
	assert.Nil(t, ended.Status.LastCommit, "the request made no commit")
	assert.Equal(t, janeStatus(), ended.Status.Author)
	assert.Empty(t, core.inFlight.remembered(), "a finished request is forgotten")
}

// The commit and the two authors a finished request reports: who asked for the save, and whom Git names,
// which in a shared window is the window's first writer.
func TestCommitRequestClaim_AFinishedRequestReportsBothAuthors(t *testing.T) {
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	alice := madeCommit("c0ffee")
	alice.Author = configv1alpha3.LastCommitAuthor{Name: "Alice Jansen", Email: "alice@example.com"}
	f := &fakeFinalizer{resolved: true, result: git.FinalizeResult{
		Outcome: git.FinalizeCommitted, LastCommit: alice, Branch: "main",
	}}
	serveStep(t, &commitRequestCore{reader: c, finalizer: f, authors: jane()}, controlPath(c), "save")

	status := fetchCommitRequest(t, c, "save").Status
	assert.Equal(t, janeStatus(), status.Author)
	require.NotNil(t, status.LastCommit)
	assert.Equal(t, alice.Author, status.LastCommit.Author)
	assert.Equal(t, "Raise the log level", status.LastCommit.Message.Subject)
	assert.True(t, alice.CommittedAt.Equal(&status.LastCommit.CommittedAt))
}

// A claim is remembered before its status is written, so no other path ever reads a claim of this process
// that the process does not know.
func TestCommitRequestClaim_IsRememberedBeforeItIsWritten(t *testing.T) {
	inFlight := &CommitRequestsInFlight{}
	remembered := false
	fns := interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string,
		obj client.Object, opts ...client.SubResourceUpdateOption) error {
		remembered = len(inFlight.remembered()) == 1
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}}
	c := newCommitRequestClient(t, &fns, newCommitRequest("save"))
	serveStep(t, &commitRequestCore{reader: c, finalizer: &fakeFinalizer{}, inFlight: inFlight}, controlPath(c), "save")
	assert.True(t, remembered)
}

// A claim belongs to one request: a newer one of the same name, or one of that name on another cluster,
// has none, and forgetting the old one leaves the newer one's alone.
func TestCommitRequestsInFlight_AClaimIsOneRequests(t *testing.T) {
	inFlight := &CommitRequestsInFlight{}
	here, there := commitRequestPath{}, commitRequestPath{provider: client.ObjectKey{Namespace: "a", Name: "b"}}
	first := newCommitRequest("save")
	first.UID = "first"
	second := first.DeepCopy()
	second.UID = "second"
	key := client.ObjectKeyFromObject(first)
	inFlight.remember(nil, here, first, requestClaim{author: janeUser})

	_, known := inFlight.claimOf(here, second)
	assert.False(t, known, "a newer request of its name")
	_, known = inFlight.claimOf(there, first)
	assert.False(t, known, "the same name on another cluster")
	assert.False(t, inFlight.claimedElsewhere(here, first))
	assert.True(t, inFlight.claimedElsewhere(there, first))

	inFlight.remember(nil, here, second, requestClaim{})
	inFlight.forget(here, key, first.UID)
	_, known = inFlight.claimOf(here, second)
	assert.True(t, known, "the old one's cleanup leaves the newer one")
	inFlight.forget(here, key, second.UID)
	assert.Empty(t, inFlight.remembered())
}

// Right after a start the old pod of a rollout may still be finishing its saves, so a claim this process
// does not know is left alone until it cannot be.
func TestCommitRequestClaim_TheProcessBeforeMayStillBeDraining(t *testing.T) {
	c := newCommitRequestClient(t, nil, claimedBefore(newCommitRequest("save")))
	inFlight := &CommitRequestsInFlight{Started: time.Now()}
	core := &commitRequestCore{reader: c, finalizer: &fakeFinalizer{}, inFlight: inFlight}

	after := serveStep(t, core, controlPath(c), "save")
	assert.InDelta(t, predecessorDrain, after, float64(time.Second), "looked at again once it cannot be")
	assert.Equal(t, metav1.ConditionUnknown, commitRequestReady(t, c, "save").Status)

	inFlight.Started = time.Now().Add(-predecessorDrain)
	serveStep(t, core, controlPath(c), "save")
	requireInterrupted(t, c, "save")
}
