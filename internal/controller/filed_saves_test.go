// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// alice is the author of the write that carried the message.
var alice = git.UserInfo{Username: "alice", DisplayName: "Alice Jansen", Email: "alice@example.com"}

// filedFor marks cr as a request the operator filed for alice's write.
func filedFor(saves *FiledSaves, cr *configv1alpha3.CommitRequest, from git.MessageSource) {
	key := client.ObjectKeyFromObject(cr)
	saves.begin(key, &filedSave{author: alice, messageFrom: from})
	saves.created(key, cr.UID)
}

// A request the operator filed for a write is that write's save: the author is the write's, not the
// creator's, nobody is looked up, and no grant is asked, even of a GitTarget that mirrors another
// cluster, where a person's request on this cluster is refused.
func TestCommitRequestCore_AFiledRequestIsTheWritesSave(t *testing.T) {
	cr := newCommitRequest("shop-main-20261202-101500-a")
	cr.Spec.Message = "kubectl scale deploy/checkout --replicas=6 --record=true"
	cr.Spec.ChangeKey = ""
	c := newCommitRequestClient(t, nil, cr, mirroringTarget("edge"), kubeconfigProvider("edge", false))
	saves := &FiledSaves{}
	filedFor(saves, cr, git.MessageFromChangeCause)
	authors := jane()
	f := committed()
	core := &commitRequestCore{reader: c, finalizer: f, authors: authors, filed: saves}

	serveStep(t, core, controlPath(c), cr.Name)

	assert.Zero(t, authors.lookups(), "the operator created it; its creator is not the author")
	require.Len(t, f.calls, 1)
	attach := f.calls[0]
	assert.Equal(t, alice, attach.Author)
	assert.Equal(t, git.AttributionResolved, attach.Attribution)
	assert.Equal(t, cr.Name, attach.Window, "bound to the window it was filed for, which it is named after")
	stored := fetchCommitRequest(t, c, cr.Name)
	require.NotNil(t, stored.Status.Author)
	assert.Equal(t, "alice", stored.Status.Author.Username)
	ready := commitRequestReady(t, c, cr.Name)
	require.NotNil(t, ready)
	assert.Equal(t, crReasonCommitted, ready.Reason)
}

// A request with the operator's annotations that the operator did not file is a person's: its author
// is its creator.
func TestCommitRequestCore_AForgedFiledRequestIsAnOrdinaryOne(t *testing.T) {
	cr := newCommitRequest("forged")
	cr.Annotations = map[string]string{
		FiledForWriteAnnotation: "0b7c4e1a", MessageFromAnnotation: string(git.MessageFromChangeCause),
	}
	c := newCommitRequestClient(t, nil, cr)
	saves := &FiledSaves{}
	other := newCommitRequest("forged")
	other.UID = "uid-the-operators"
	filedFor(saves, other, git.MessageFromChangeCause) // the name, under another UID
	f := committed()
	core := &commitRequestCore{reader: c, finalizer: f, authors: jane(), filed: saves}

	serveStep(t, core, controlPath(c), cr.Name)

	require.Len(t, f.calls, 1)
	assert.Equal(t, janeUser, f.calls[0].Author, "the creator, as for any request")
	assert.Empty(t, f.calls[0].Window, "an ordinary request takes any window of its author and key")
}

// While the operator's create of a name is in flight, a request of that name waits: it may be the
// operator's, whose UID is not known yet. Nothing is written and nobody is looked up.
func TestCommitRequestCore_ARequestWhoseFilingIsInFlightWaits(t *testing.T) {
	cr := newCommitRequest("shop-main-20261202-101500-a")
	c := newCommitRequestClient(t, nil, cr)
	saves := &FiledSaves{}
	saves.begin(client.ObjectKeyFromObject(cr), &filedSave{author: alice})
	authors := jane()
	f := committed()
	core := &commitRequestCore{reader: c, finalizer: f, authors: authors, filed: saves}

	assert.Equal(t, filedSavePendingRecheck, serveStep(t, core, controlPath(c), cr.Name))
	assert.Empty(t, f.calls)
	assert.Zero(t, authors.lookups())
	assert.Empty(t, fetchCommitRequest(t, c, cr.Name).Status.Conditions)
}

// The filer creates the request a worker hands it, named after the window, in the GitTarget's
// namespace, owned by the GitTarget, and remembers its UID. A name taken already files nothing, and
// is forgotten, so a person's request of that name stays theirs.
func TestSaveFiler_CreatesTheRequestAndRemembersIt(t *testing.T) {
	created := 0
	c := newCommitRequestClient(t, &interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			created++
			obj.SetUID(types.UID("uid-created"))
			return cl.Create(ctx, obj, opts...)
		},
	})
	saves := &FiledSaves{}
	filer := NewSaveFiler(c, saves, logr.Discard())
	filing := git.SaveFiling{
		GitTargetName: "team-a-config", GitTargetNamespace: "default", GitTargetUID: "uid-target",
		Window: "team-a-config-20261202-101500-a", Author: alice, ChangeKey: "msg-3f2a9c41d07be815",
		Message: "scale for the peak", MessageFrom: git.MessageFromCommitMessage, AuditID: "0b7c4e1a",
	}
	filer.create(context.Background(), filing)

	stored := fetchCommitRequest(t, c, filing.Window)
	assert.Equal(t, "team-a-config", stored.Spec.GitTargetRef.Name)
	assert.Equal(t, "scale for the peak", stored.Spec.Message)
	assert.Equal(t, "msg-3f2a9c41d07be815", stored.Spec.ChangeKey)
	assert.Equal(t, "msg-3f2a9c41d07be815", stored.Labels[configv1alpha3.CommitWindowChangeKeyLabel])
	assert.Equal(t, "0b7c4e1a", stored.Annotations[FiledForWriteAnnotation])
	assert.Equal(t, "commit-message", stored.Annotations[MessageFromAnnotation])
	require.Len(t, stored.OwnerReferences, 1)
	assert.Equal(t, "GitTarget", stored.OwnerReferences[0].Kind)
	state, entry := saves.lookup(&stored)
	assert.Equal(t, filed, state)
	assert.Equal(t, alice, entry.author)

	filer.create(context.Background(), filing)
	assert.Equal(t, 1, created, "a window is filed once")
	state, _ = saves.lookup(&stored)
	assert.Equal(t, filed, state, "the first filing is still remembered")

	saves.forget(client.ObjectKeyFromObject(&stored))
	taken := filing
	taken.Window = "taken"
	person := newCommitRequest("taken")
	require.NoError(t, c.Create(context.Background(), person))
	filer.create(context.Background(), taken)
	state, _ = saves.lookup(person)
	assert.Equal(t, notFiled, state, "a person's request of the name stays theirs")
}

// A filed save whose window closed before it arrived takes that window's outcome, and says the window
// closed first.
func TestCommitRequestCore_AFiledSaveWhoseWindowClosedSaysSo(t *testing.T) {
	cases := map[string]struct {
		result     git.FinalizeResult
		wantReason string
		wantText   string
	}{
		"its window committed": {
			result: git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("abc123"), Branch: "main",
				FiledWindowClosed: true, WindowClosedEarly: git.WindowClosedEarlyPathConflict},
			wantReason: crReasonCommitted,
			wantText:   "its commit may not name this request",
		},
		"how its window ended is not known": {
			result: git.FinalizeResult{Outcome: git.FinalizeNoOpenWindow, Branch: "main",
				FiledWindowClosed: true, WindowClosedEarly: git.WindowClosedEarlyPathConflict},
			wantReason: crReasonNoWindow,
			wantText:   "how its write ended is no longer known",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cr := newCommitRequest("shop-main-20261202-101500-a")
			c := newCommitRequestClient(t, nil, cr)
			saves := &FiledSaves{}
			filedFor(saves, cr, git.MessageFromCommitMessage)
			f := &fakeFinalizer{resolved: true, result: tc.result}
			serveStep(t, &commitRequestCore{reader: c, finalizer: f, filed: saves}, controlPath(c), cr.Name)

			ready := commitRequestReady(t, c, cr.Name)
			require.NotNil(t, ready)
			assert.Equal(t, tc.wantReason, ready.Reason)
			assert.Contains(t, ready.Message, tc.wantText)
			assert.Contains(t, ready.Message, "closed before the request reached it")
			assert.Contains(t, ready.Message, "another author's write")
		})
	}
}
