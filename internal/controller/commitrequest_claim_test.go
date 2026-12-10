// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// forgedClaim gives cr a status somebody with write access to commitrequests/status filled in: it says the
// request was claimed already, for another person.
func forgedClaim(cr *configv1alpha3.CommitRequest) *configv1alpha3.CommitRequest {
	cr = withInProgress(cr)
	cr.Status.Author = &configv1alpha3.AttributedAuthor{
		Username: "victim@example.com", Attribution: configv1alpha3.AuthorAttributionResolved,
	}
	return cr
}

// receivingProvider is the in-cluster KubeProvider that has received audit facts, so a request no fact
// names is refused.
func receivingProvider() *configv1alpha3.KubeProvider {
	return &configv1alpha3.KubeProvider{
		ObjectMeta: metav1.ObjectMeta{Name: localProvider, Namespace: "default"},
		Spec:       configv1alpha3.KubeProviderSpec{InCluster: &configv1alpha3.KubeProviderInCluster{}},
		Status: configv1alpha3.KubeProviderStatus{Conditions: []metav1.Condition{{
			Type: KubeProviderConditionAuditFactsReceived, Status: metav1.ConditionTrue, Reason: "Received",
		}}},
	}
}

// A status that names another person does not make the request theirs: the save is for the person the
// audit facts name as its creator, and the status is written over with the truth.
func TestCommitRequestClaim_AStatusNamingSomebodyElseIsIgnored(t *testing.T) {
	c := newCommitRequestClient(t, nil, forgedClaim(newCommitRequest("save")))
	f := &fakeFinalizer{}
	core := &commitRequestCore{reader: c, finalizer: f, authors: jane(), claims: &requestClaims{}}
	serveStep(t, core, controlPath(c), "save")

	require.Len(t, f.calls, 1)
	assert.Equal(t, janeUser, f.calls[0].Author)
	assert.Equal(t, janeStatus(), fetchCommitRequest(t, c, "save").Status.Author)
}

// With author attribution off nobody is named, whatever the status says.
func TestCommitRequestClaim_AStatusNamesNobodyWithAttributionOff(t *testing.T) {
	c := newCommitRequestClient(t, nil, forgedClaim(newCommitRequest("save")))
	f := &fakeFinalizer{}
	serveStep(t, &commitRequestCore{reader: c, finalizer: f, claims: &requestClaims{}}, controlPath(c), "save")

	require.Len(t, f.calls, 1)
	assert.Empty(t, f.calls[0].Author.Username)
	assert.Equal(t, git.AttributionNotAttempted, f.calls[0].Attribution)
	assert.Equal(t, &configv1alpha3.AttributedAuthor{Attribution: configv1alpha3.AuthorAttributionNotAttempted},
		fetchCommitRequest(t, c, "save").Status.Author)
}

// A status that says the request was claimed does not skip the GitTarget's grant.
func TestCommitRequestClaim_AClaimedStatusDoesNotSkipTheGrant(t *testing.T) {
	target := &configv1alpha3.GitTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-config", Namespace: "default"},
		Spec: configv1alpha3.GitTargetSpec{
			KubeProviderRef:       meta.NamespacedObjectReference{Name: localProvider},
			AllowedCommitRequests: []configv1alpha3.GitTargetCommitRequestGrant{},
		},
	}
	c := newCommitRequestClient(t, nil, forgedClaim(newCommitRequest("save")), target)
	f := committed()
	serveStep(t, &commitRequestCore{reader: c, finalizer: f, authors: jane(), claims: &requestClaims{}},
		controlPath(c), "save")

	assert.Empty(t, f.calls, "nothing is attached")
	assert.Equal(t, crReasonNotAllowed, commitRequestReady(t, c, "save").Reason)
	assert.Nil(t, fetchCommitRequest(t, c, "save").Status.Author, "its author was never looked up")
}

// After a restart that outlasted the audit facts, the request ends AuthorUnresolved and saves nothing,
// rather than trust the name it finds in the status.
func TestCommitRequestClaim_WithoutItsFactAClaimedRequestSavesNothing(t *testing.T) {
	c := newCommitRequestClient(t, nil, forgedClaim(newCommitRequest("save")),
		mirroringTarget(localProvider), receivingProvider())
	f := committed()
	serveStep(t, &commitRequestCore{reader: c, finalizer: f,
		authors: &fakeAuthors{outcome: git.AttributionUnresolved}, claims: &requestClaims{}}, controlPath(c), "save")

	assert.Empty(t, f.calls)
	assert.Equal(t, crReasonAuthorUnresolved, commitRequestReady(t, c, "save").Reason)
	assert.Equal(t, &configv1alpha3.AttributedAuthor{Attribution: configv1alpha3.AuthorAttributionUnresolved},
		fetchCommitRequest(t, c, "save").Status.Author)
}

// Once claimed, the author is looked up no more, and a status written over while the save runs changes
// neither who it is for nor, after the next step, what it reports.
func TestCommitRequestClaim_AStatusWrittenOverDuringTheSaveIsPutRight(t *testing.T) {
	c := newCommitRequestClient(t, nil, newCommitRequest("save"))
	f := &fakeFinalizer{}
	authors := jane()
	core := &commitRequestCore{reader: c, finalizer: f, authors: authors, claims: &requestClaims{}}
	serveStep(t, core, controlPath(c), "save")

	stored := fetchCommitRequest(t, c, "save")
	forgedClaim(&stored)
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
	_, known := core.claims.of(controlPath(c), &ended)
	assert.False(t, known, "a finished request's claim is forgotten")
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

// A request the operator filed for a write, found claimed after a restart, names the operator as its
// creator. It ends without saving, rather than take the operator's next window, or with attribution off
// anybody's, and points to the CommitWindow that says how its write ended.
func TestCommitRequestClaim_AFiledSaveEndsAfterARestart(t *testing.T) {
	cr := withInProgress(newCommitRequest("window-1"))
	cr.Annotations = map[string]string{MessageFromAnnotation: "commit-message"}
	c := newCommitRequestClient(t, nil, cr)
	f := committed()
	serveStep(t, &commitRequestCore{reader: c, finalizer: f, claims: &requestClaims{}, filed: &FiledSaves{}},
		controlPath(c), "window-1")

	assert.Empty(t, f.calls)
	assert.Equal(t, crReasonNoWindow, commitRequestReady(t, c, "window-1").Reason)
	assert.Equal(t, &configv1alpha3.CommitWindowReference{Name: "window-1", Namespace: "default"},
		fetchCommitRequest(t, c, "window-1").Status.CommitWindow)
}

// A request found claimed whose GitTarget is gone: its grant cannot be checked, so nothing is attached.
// Within its bound it waits, and nothing is written. Past it, a worker that holds it says how it ended,
// and otherwise it fails for want of its GitTarget.
func TestCommitRequestClaim_AClaimedRequestWhoseGitTargetIsGone(t *testing.T) {
	elsewhere := &configv1alpha3.GitTarget{ObjectMeta: metav1.ObjectMeta{Name: "another", Namespace: "default"}}
	t.Run("within its bound", func(t *testing.T) {
		cr := withInProgress(newCommitRequest("save"))
		cr.CreationTimestamp = metav1.NewTime(time.Now())
		c := newCommitRequestClient(t, nil, cr, elsewhere)
		before := fetchCommitRequest(t, c, "save")
		f := committed()
		serveStep(t, &commitRequestCore{reader: c, finalizer: f, claims: &requestClaims{}}, controlPath(c), "save")

		assert.Empty(t, f.calls)
		assert.Empty(t, f.withdrawCalls)
		assert.Equal(t, before.ResourceVersion, fetchCommitRequest(t, c, "save").ResourceVersion)
	})
	for name, tc := range map[string]struct {
		answer     git.FinalizeResult
		resolved   bool
		wantReason string
	}{
		"past it, held by a worker that committed it": {
			answer:   git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("c0ffee")},
			resolved: true, wantReason: crReasonCommitted,
		},
		"past it, held by nobody": {
			answer:   git.FinalizeResult{Err: git.ErrCommitRequestWithdrawn},
			resolved: true, wantReason: crReasonGitTargetNotFound,
		},
		"past it, still held": {
			answer: git.FinalizeResult{Phase: git.PhaseWaitingForPush}, wantReason: string(git.PhaseWaitingForWindow),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitRequestClient(t, nil, pastTheBound(withInProgress(newCommitRequest("save"))), elsewhere)
			f := &fakeFinalizer{withdrawResult: tc.answer, withdrawResolved: tc.resolved, withdrawPending: true}
			serveStep(t, &commitRequestCore{reader: c, finalizer: f, claims: &requestClaims{}},
				controlPath(c), "save")

			assert.Empty(t, f.calls, "nothing is attached")
			assert.Len(t, f.withdrawCalls, 1)
			assert.Equal(t, tc.wantReason, commitRequestReady(t, c, "save").Reason)
		})
	}
}

// A claim belongs to one request: a newer one of the same name, or one of that name on another cluster,
// has none.
func TestRequestClaims_AClaimIsOneRequests(t *testing.T) {
	claims := &requestClaims{}
	here, there := commitRequestPath{}, commitRequestPath{provider: client.ObjectKey{Namespace: "a", Name: "b"}}
	first := newCommitRequest("save")
	first.UID = "first"
	second := first.DeepCopy()
	second.UID = "second"
	claims.remember(here, first, requestClaim{author: janeUser})

	_, known := claims.of(here, second)
	assert.False(t, known, "a newer request of its name")
	_, known = claims.of(there, first)
	assert.False(t, known, "the same name on another cluster")

	claims.drop(here, second)
	claim, known := claims.of(here, first)
	assert.True(t, known, "the newer request dropped nothing")
	assert.Equal(t, janeUser, claim.author)
	claims.forget(here, client.ObjectKeyFromObject(first))
	_, known = claims.of(here, first)
	assert.False(t, known)
}
