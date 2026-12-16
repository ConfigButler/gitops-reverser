// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// folderApplyTarget is the GitTarget name naming the FolderApplyClaim "checkout" in targetNS, and that
// FolderApplyClaim, for the FolderApplier "web".
func folderApplyTarget(name string) []client.Object {
	target := gitTarget(name, nil, "")
	target.Spec.ApplierClaimRef = &v1alpha3.ApplierClaimReference{
		Kind: v1alpha3.ApplierClaimKindFolderApply,
		Name: "checkout",
	}
	return []client.Object{
		target,
		&v1alpha3.FolderApplyClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "checkout"},
			Spec: v1alpha3.FolderApplyClaimSpec{
				KubeProviderRef:  kubeProviderRef(localCluster),
				FolderApplierRef: meta.LocalObjectReference{Name: "web"},
			},
			Status: v1alpha3.FolderApplyClaimStatus{Source: &v1alpha3.FolderApplyClaimSource{
				Repository: testRepoURL, Branch: testBranch, Path: name,
			}},
		},
	}
}

// folderApplierRef is the applier the FolderApplyClaim "checkout" names.
var folderApplierRef = git.ApplierRef{
	ApplierClaim: git.ApplierClaimRef{
		Kind: v1alpha3.ApplierClaimKindFolderApply, Namespace: targetNS, Name: "checkout",
	},
	Cluster: clusterID(localCluster), Kind: v1alpha3.ApplierKindFolderApplier, Namespace: targetNS, Name: "web",
}

// A FolderApplier is asked over HTTP, with no client of any cluster: the dispatcher asks the one its claim names,
// where folder-apply is served. The answer completes the attempt at once, however far off the next look at its
// progress is, with what was written and why it failed.
func TestDispatcher_AFolderAppliersAnswerCompletesTheAttemptAtOnce(t *testing.T) {
	wrote := []protocol.Write{{UID: "u1", Version: "11"}}
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: testRepoURL, Branch: testBranch, Path: "apps",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	for _, phase := range []protocol.Phase{protocol.PhaseSucceeded, protocol.PhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			f := newDispatcherFixture(t, folderApplyTarget("apps"))
			f.dispatcher.PollInterval = time.Hour
			f.dispatcher.FolderApplyAccess = FolderApplyAccess{URL: srv.URL, TokenFile: mountToken(t, applierToken)}
			req := request(folderApplierRef, v1alpha3.ApplyReasonForeignCommit, "apps")
			req.Token = "tok-1"
			req.Files = &git.RequestFiles{Path: "apps", Files: map[string][]byte{}}
			answer := &protocol.Run{Written: wrote,
				Operation: protocol.Operation{ID: "tok-1", Commit: testCommit, Phase: phase}}
			want := git.ApplySucceeded
			if phase == protocol.PhaseFailed {
				want, answer.Cause, answer.Reason = git.ApplyFailed, protocol.CauseOwnedByAnother, "team-a/other applies it"
			}
			stub.set(func(s *stubApplier) { s.answer, s.applied = answer, nil })
			reports := f.carryOut(context.Background(), req)

			assert.Equal(t, git.ApplyRequested, next(t, reports).Outcome)
			done := next(t, reports)
			if done.Outcome == git.ApplyRunning {
				done = next(t, reports)
			}
			require.Equal(t, want, done.Outcome, done.Message)
			assert.Equal(t, wrote, done.Wrote.Written)
			assert.Equal(t, string(answer.Cause), done.Cause)
			if phase == protocol.PhaseFailed {
				require.ErrorContains(t, done.Err, "team-a/other applies it", "the owner is named")
			}
			var applied []protocol.Request
			stub.set(func(s *stubApplier) { applied = append(applied, s.applied...) })
			require.Len(t, applied, 1)
			assert.Equal(t, testCommit, applied[0].Commit)
			assert.Equal(t, string(v1alpha3.ApplyReasonForeignCommit), applied[0].Reason)
			assert.Empty(t, f.source.clusters, "no cluster client is asked for")
			assert.Equal(t, int64(1), f.countKind(applierKindDirect, v1alpha3.ApplyReasonForeignCommit, outcomeSent))
		})
	}
}

// A folder that is missing from the commit fails the apply, so the claim and an Event say which folder and which
// commit. No Event says that the FolderApplier was asked.
func TestDispatcher_AFolderMissingFromTheCommitIsAnApplyThatFailed(t *testing.T) {
	stub := &stubApplier{t: t, describe: protocol.Describe{
		Protocol: protocol.Version, Repository: testRepoURL, Branch: testBranch, Path: "apps",
	}}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	f := newDispatcherFixture(t, folderApplyTarget("apps"))
	f.dispatcher.PollInterval = time.Hour
	f.dispatcher.FolderApplyAccess = FolderApplyAccess{URL: srv.URL, TokenFile: mountToken(t, applierToken)}
	req := request(folderApplierRef, v1alpha3.ApplyReasonForeignCommit, "apps")
	req.Token = "tok-1"
	req.Files = &git.RequestFiles{Path: "apps", Err: &git.FolderMissingError{Folder: "apps", Commit: testCommit}}
	reports := f.carryOut(context.Background(), req)

	assert.Equal(t, git.ApplyRequested, next(t, reports).Outcome)
	done := next(t, reports)
	assert.Equal(t, git.ApplyFailed, done.Outcome)
	assert.Equal(t, causeFolderMissing, done.Cause)
	require.ErrorContains(t, done.Err, "the folder apps is not in commit")
	assert.Equal(t, int64(1), f.countKind(applierKindDirect, v1alpha3.ApplyReasonForeignCommit, outcomeFailed))
	assert.Zero(t, f.countKind(applierKindDirect, v1alpha3.ApplyReasonForeignCommit, outcomeSent))
	events := f.events()
	require.Len(t, events, 1)
	assert.Contains(t, events[0], EventReasonApplyFailed)
	assert.Contains(t, events[0], "the folder apps is not in commit")
	assert.Empty(t, stub.applied)
}
