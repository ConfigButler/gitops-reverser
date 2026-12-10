// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// A request that attached names its CommitWindow whatever happened afterwards: committed, already
// present, failed. One that never attached names none.
func TestApplyFinalizeResultToStatus_NamesTheWindowItAttachedTo(t *testing.T) {
	window := &git.WindowName{Name: "shop-apps-7k2xq", Namespace: "shop"}
	tests := map[string]struct {
		result git.FinalizeResult
		err    error
		want   *configv1alpha3.CommitWindowReference
	}{
		"committed": {
			result: git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("abc"), Window: window},
			want:   &configv1alpha3.CommitWindowReference{Name: "shop-apps-7k2xq", Namespace: "shop"},
		},
		"already present": {
			result: git.FinalizeResult{Outcome: git.FinalizeAlreadyPresent, Window: window},
			want:   &configv1alpha3.CommitWindowReference{Name: "shop-apps-7k2xq", Namespace: "shop"},
		},
		"failed after it attached": {
			result: git.FinalizeResult{Window: window},
			err:    errors.New("commit failed"),
			want:   &configv1alpha3.CommitWindowReference{Name: "shop-apps-7k2xq", Namespace: "shop"},
		},
		"no window reached it": {
			result: git.FinalizeResult{Outcome: git.FinalizeNoOpenWindow},
		},
		"refused before it attached": {
			result: git.FinalizeResult{Outcome: git.FinalizeSaveInProgress},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cr := &configv1alpha3.CommitRequest{}
			applyFinalizeResultToStatus(cr, tc.result, tc.err)
			if tc.want == nil {
				assert.Nil(t, cr.Status.CommitWindow)
				return
			}
			require.NotNil(t, cr.Status.CommitWindow)
			assert.Equal(t, *tc.want, *cr.Status.CommitWindow)
		})
	}
}

// A keyed request whose change split lists the earlier windows of its change, beside the one it
// attached to, and one that never attached lists them too; a keyless one lists none.
func TestApplyFinalizeResultToStatus_ListsTheEarlierWindowsOfItsChange(t *testing.T) {
	earlier := []git.WindowName{
		{Name: "shop-apps-1aaaa", Namespace: "shop"},
		{Name: "shop-apps-2bbbb", Namespace: "shop"},
	}
	want := []configv1alpha3.CommitWindowReference{
		{Name: "shop-apps-1aaaa", Namespace: "shop"}, {Name: "shop-apps-2bbbb", Namespace: "shop"},
	}

	cr := &configv1alpha3.CommitRequest{}
	applyFinalizeResultToStatus(cr, git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("abc"),
		Window: &git.WindowName{Name: "shop-apps-3cccc", Namespace: "shop"}, EarlierWindows: earlier}, nil)
	assert.Equal(t, want, cr.Status.EarlierCommitWindows)
	require.NotNil(t, cr.Status.CommitWindow)
	assert.Equal(t, "shop-apps-3cccc", cr.Status.CommitWindow.Name)

	cr = &configv1alpha3.CommitRequest{}
	applyFinalizeResultToStatus(cr, git.FinalizeResult{Outcome: git.FinalizeNoOpenWindow, EarlierWindows: earlier}, nil)
	assert.Equal(t, want, cr.Status.EarlierCommitWindows)
	assert.Nil(t, cr.Status.CommitWindow)

	cr = &configv1alpha3.CommitRequest{}
	applyFinalizeResultToStatus(
		cr,
		git.FinalizeResult{Outcome: git.FinalizeCommitted, LastCommit: madeCommit("abc")},
		nil,
	)
	assert.Empty(t, cr.Status.EarlierCommitWindows)
}

// The attach carries the request's change key to the worker.
func TestAttachFor_CarriesTheChangeKey(t *testing.T) {
	cr := &configv1alpha3.CommitRequest{}
	cr.Namespace, cr.Name = "shop", "save"
	cr.Spec.GitTargetRef.Name = "apps"
	cr.Spec.ChangeKey = "edit-1"
	assert.Equal(t, "edit-1", (&commitRequestCore{}).attachFor(cr, requestClaim{}).ChangeKey)
	cr.Spec.ChangeKey = ""
	assert.Empty(t, (&commitRequestCore{}).attachFor(cr, requestClaim{}).ChangeKey)
}
