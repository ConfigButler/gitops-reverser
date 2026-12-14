// SPDX-License-Identifier: Apache-2.0

package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	itypes "github.com/ConfigButler/gitops-reverser/internal/types"
)

// These tests are the cases managedFields could not decide, decided by the audit fact of each write
// instead (docs/future/direction-every-change-has-an-author.md, "Why audit should decide as well as
// name"), and the rule's own edges: which join makes a write the applier's, how long an edit stays
// open, and what is given up.

// authorFixture is team-a's folder holding the ConfigMaps x and y, applied by a Kustomization its
// FluxClaim holds, which writes as kustomize-controller.
func authorFixture(t *testing.T, slug string) (*echoFixture, *recordingRequester) {
	t.Helper()
	f := newEchoFixture(t, slug, configv1alpha3.PruneOnEvent, map[string]string{"x": "x1", "y": "y1"})
	requester := f.withClaim()
	return f, requester
}

// startApply asks team-a's applier for an apply, and returns the request.
func startApply(t *testing.T, f *echoFixture, requester *recordingRequester) ApplyRequest {
	t.Helper()
	f.echoApplier().foreign = true
	f.loop.endWake(0)
	sent := requester.taken()
	require.Len(t, sent, 1)
	return sent[0]
}

// endApply reports an apply ended, and runs the wake that settles it.
func endApply(f *echoFixture, req ApplyRequest) {
	report(req, ApplySucceeded)
	f.loop.endWake(0)
}

// lastAuthor is the author of the last commit that changed file on main.
func (f *echoFixture) lastAuthor(file string) string {
	f.t.Helper()
	return gitIn(f.t, f.repoDir, "log", "-1", "--format=%an", "main", "--", file)
}

// annotated is a live update of ConfigMap y, by author, carrying annotations.
func annotated(author string, annotations map[string]any) Event {
	event := writtenBy(echoEvent("y", "y1"), author)
	if annotations != nil {
		metadata := event.Object.Object["metadata"].(map[string]any)
		metadata["annotations"] = annotations
	}
	return event
}

// TestDecideByAuthor_APersonRemovingAnAnnotationRightAfterAnApplyIsMirrored: a write that only removes
// a field leaves no managedFields entry of its author, so the applier's entry from the apply looked
// like the newest write, and the removal was kept out of Git. Its audit fact names the person: the
// removal is mirrored, and credited to them.
func TestDecideByAuthor_APersonRemovingAnAnnotationRightAfterAnApplyIsMirrored(t *testing.T) {
	f, requester := authorFixture(t, "author-removal-after-apply")
	team := map[string]any{"team": "blue"}
	f.writeWindow(annotated(alice, team))
	f.publishAny()
	require.Contains(t, f.onMain(echoFile("y")), "team: blue")

	req := startApply(t, f, requester)
	assert.True(t, f.loop.judgeAuthor(annotated(fluxUser, team)), "the apply landing is not mirrored")
	endApply(f, req)

	const bob = "bob@example.com"
	f.writeWindow(annotated(bob, nil))
	f.publishAny()
	assert.NotContains(t, f.onMain(echoFile("y")), "team: blue", "the removal reaches Git")
	assert.Contains(t, f.lastAuthor(echoFile("y")), "bob", "credited to the person who removed it")
	assert.False(t, f.echoApplier().repair, "an edit after the apply asks for nothing")
}

// TestDecideByAuthor_AnEditInTheSecondOfTheAppliersWriteIsKept: managedFields entries are stamped to
// the second, so an edit and the applier's write in one second looked like one write. The order of the
// watch and the facts tell them apart: the edit is mirrored, the applier's write over it is not, and a
// Repair applies the commit that holds the edit once it is pushed.
func TestDecideByAuthor_AnEditInTheSecondOfTheAppliersWriteIsKept(t *testing.T) {
	f, requester := authorFixture(t, "author-same-second")
	req := startApply(t, f, requester)

	f.writeWindow(writtenBy(echoEvent("x", "x2"), alice))
	assert.True(t, f.loop.judgeAuthor(writtenBy(echoEvent("x", "x1"), fluxUser)), "the revert is not mirrored")
	assert.True(t, f.echoApplier().repair, "the applier wrote over an edit its apply does not hold")

	f.publishAny()
	assert.Equal(t, echoDocument("x", "x1"), f.onMain(echoFile("x")), "nothing is pushed while the apply runs")
	endApply(f, req)
	f.publishAny()
	assert.Equal(t, echoDocument("x", "x2"), f.onMain(echoFile("x")), "the edit is in Git")
	f.loop.endWake(0)
	repair := requester.taken()
	require.Len(t, repair, 1)
	assert.Equal(t, configv1alpha3.ApplyReasonRepair, repair[0].Reason)
	assert.Equal(t, gitIn(t, f.repoDir, "rev-parse", "main"), repair[0].Commit, "for the commit that holds the edit")
}

// TestDecideByAuthor_ALateWriteCostsAtMostOneApply: the API server's clock and the operator's differ,
// and an apply can report its end before the watch delivered its writes. No clock decides: an edit stays
// open until an apply of a commit that holds it ended. The applier's write over it arriving after its
// apply ended asks for a Repair; its writes during that Repair, which holds the edit, ask for nothing;
// once the Repair ended, the edit is closed.
func TestDecideByAuthor_ALateWriteCostsAtMostOneApply(t *testing.T) {
	f, requester := authorFixture(t, "author-late-write")
	first := startApply(t, f, requester)
	f.writeWindow(writtenBy(echoEvent("x", "x2"), alice))
	endApply(f, first)
	f.publishAny()
	require.False(t, f.echoApplier().repair)

	assert.True(t, f.loop.judgeAuthor(writtenBy(echoEvent("x", "x1"), fluxUser)), "the first apply's write, late")
	require.True(t, f.echoApplier().repair, "one apply too many, never an edit")
	f.loop.endWake(0)
	repair := requester.taken()
	require.Len(t, repair, 1)
	require.Equal(t, configv1alpha3.ApplyReasonRepair, repair[0].Reason)

	assert.True(t, f.loop.judgeAuthor(writtenBy(echoEvent("x", "x2"), fluxUser)))
	assert.False(t, f.echoApplier().repair, "the Repair holds the edit: its own write asks for nothing")

	endApply(f, repair[0])
	assert.Empty(t, f.loop.openEdits, "an apply of a commit that holds the edit ended")
	assert.True(t, f.loop.judgeAuthor(writtenBy(echoEvent("x", "x2"), fluxUser)))
	assert.False(t, f.echoApplier().repair)
	f.loop.endWake(0)
	assert.Empty(t, requester.taken())
}

// TestDecideByAuthor_AnUndoOfAnEditIsMirrored: undoing an edit removes its author's managedFields
// entry, which left an earlier apply's entry as the newest, and the undo looked like that apply. Its
// fact names the person: the undo is mirrored, and credited to them.
func TestDecideByAuthor_AnUndoOfAnEditIsMirrored(t *testing.T) {
	f, requester := authorFixture(t, "author-undo")
	f.writeWindow(annotated(alice, map[string]any{"tmp": "1"}))
	f.publishAny()
	req := startApply(t, f, requester)
	endApply(f, req)

	f.writeWindow(annotated(alice, nil))
	f.publishAny()
	assert.Equal(t, echoDocument("y", "y1"), f.onMain(echoFile("y")), "the undo reaches Git")
	assert.Contains(t, f.lastAuthor(echoFile("y")), "alice")
}

// TestDecideByAuthor_AFirstEventNeedsNoVersionBefore: an object's first event, or one the watch
// delivers again, has no version before it to compare managedFields with. Its fact is enough: the
// applier's create, and the same write delivered again, are not mirrored; a person's create is.
func TestDecideByAuthor_AFirstEventNeedsNoVersionBefore(t *testing.T) {
	f, _ := authorFixture(t, "author-first-event")
	created := writtenBy(echoEvent("n", "n1"), fluxUser)
	created.Operation = string(itypes.OperationCreate)
	assert.True(t, f.loop.judgeAuthor(created), "the applier's create")
	assert.True(t, f.loop.judgeAuthor(created), "delivered again")

	mine := writtenBy(echoEvent("m", "m1"), alice)
	mine.Operation = string(itypes.OperationCreate)
	f.writeWindow(mine)
	f.publishAny()
	assert.Equal(t, echoDocument("m", "m1"), f.onMain(echoFile("m")))
	assert.Empty(t, f.onMain(echoFile("n")), "what the applier created is Git's already, from the commit it applied")
}

// TestDecideByAuthor_OnlyAnExactJoinMakesAWriteTheAppliers: a fact joined on the object's own identity
// (uid and version, or uid for a delete) makes the write the applier's. A fact found by version alone,
// by name or by a collection's scope still names the author, but the write is mirrored, as one of an
// unknown author is.
func TestDecideByAuthor_OnlyAnExactJoinMakesAWriteTheAppliers(t *testing.T) {
	for _, tc := range []struct {
		match    RequestMatch
		delete   bool
		applier  bool
		mirrored string
	}{
		{match: MatchUIDVersion, applier: true},
		{match: MatchDeleteUID, delete: true, applier: true},
		{match: MatchCollectionUID, delete: true, applier: true},
		{match: MatchDeleteUIDFallback, delete: true, applier: true},
		{match: MatchVersionOnly},
		{match: MatchNameOnly},
		{match: MatchCollectionScope, delete: true},
		{match: MatchAbsent},
	} {
		t.Run(string(tc.match), func(t *testing.T) {
			f, _ := authorFixture(t, "author-join-"+strings.ReplaceAll(string(tc.match), "_", "-"))
			event := joinedBy(echoEvent("x", "x9"), fluxUser, tc.match)
			if tc.delete {
				event.Operation = string(itypes.OperationDelete)
				event.Object = nil
			}
			assert.Equal(t, tc.applier, f.loop.judgeAuthor(event), "the applier's write is not mirrored")
			if tc.applier {
				return
			}
			assert.True(t, f.loop.mirrors(&event), "a weaker join is mirrored")
			assert.Contains(t, f.loop.openEdits, clusterObjectOf(event), "and counts as an edit")
		})
	}
}

// TestDecideByAuthor_AnotherUserIsNeverTheApplier: an exact fact naming somebody the applier does not
// write as is an edit, a ServiceAccount of another name included.
func TestDecideByAuthor_AnotherUserIsNeverTheApplier(t *testing.T) {
	f, _ := authorFixture(t, "author-other-user")
	for _, author := range []string{alice, "system:serviceaccount:flux-system:helm-controller", ""} {
		assert.False(t, f.loop.judgeAuthor(writtenBy(echoEvent("x", "x2"), author)), author)
	}
}

// TestDecideByAuthor_ASecondEditBeforeTheRepairLosesTheFirst pins what the rule gives up. Alice edits
// field a while an apply runs, Flux reverts a, and Bob edits field b before the Repair lands. Bob's
// event carries the whole object, the old a included, and is mirrored as it came: Git gets the old a,
// and the Repair applies it. Alice's edit is lost on both sides, and Git still matches the cluster.
func TestDecideByAuthor_ASecondEditBeforeTheRepairLosesTheFirst(t *testing.T) {
	f, requester := authorFixture(t, "author-second-edit")
	fields := func(a, b, author string) Event {
		event := writtenBy(echoEvent("x", "x1"), author)
		event.Object.Object["data"] = map[string]any{"a": a, "b": b}
		return event
	}
	f.writeWindow(fields("a1", "b1", alice))
	f.publishAny()
	req := startApply(t, f, requester)

	f.writeWindow(fields("a2", "b1", alice))
	assert.True(t, f.loop.judgeAuthor(fields("a1", "b1", fluxUser)), "Flux reverts a")
	f.writeWindow(fields("a1", "b2", "bob@example.com"))
	endApply(f, req)
	f.publishAny()

	document := f.onMain(echoFile("x"))
	assert.Contains(t, document, "a: a1", "alice's edit is lost")
	assert.Contains(t, document, "b: b2", "bob's is kept")
	f.loop.endWake(0)
	repair := requester.taken()
	require.Len(t, repair, 1, "the Repair applies what Git holds")
	assert.Equal(t, configv1alpha3.ApplyReasonRepair, repair[0].Reason)
}

// TestApplierWriters_Wrote: a username pattern of a ServiceAccount in any namespace matches that
// ServiceAccount in every namespace, and nothing else; usernames not known match nothing.
func TestApplierWriters_Wrote(t *testing.T) {
	flux := DefaultApplierWriters(configv1alpha3.ApplierKindKustomization)
	assert.True(t, flux.Wrote(fluxUser))
	assert.True(t, flux.Wrote("system:serviceaccount:tenant-flux:kustomize-controller"))
	assert.False(t, flux.Wrote("system:serviceaccount:flux-system:helm-controller"))
	assert.False(t, flux.Wrote("kustomize-controller"), "a user of that name is no ServiceAccount")
	assert.False(t, flux.Wrote("system:serviceaccount::kustomize-controller"))
	assert.False(t, flux.Wrote(""))

	argo := DefaultApplierWriters(configv1alpha3.ApplierKindApplication)
	assert.True(t, argo.Wrote(argoUser))
	assert.False(t, argo.Wrote(fluxUser))

	exact := ApplierWriters{Users: []string{"flux-tenant-acme"}}
	assert.True(t, exact.Wrote("flux-tenant-acme"))
	assert.False(t, exact.Wrote("flux-tenant-other"))

	unknown := ApplierWriters{Users: []string{"flux-tenant-acme"}, Unknown: "not read"}
	assert.False(t, unknown.Known())
	assert.False(t, unknown.Wrote("flux-tenant-acme"), "nothing is the applier's while it is not known")
}

// TestDecideByAuthor_AnotherFoldersApplyDoesNotCloseAnEdit: an apply holds only the edits of the
// folders its applier applies. Another applier's apply in the same cluster ending does not close an
// edit of team-b's folder, so Flux's late write over it, from team-b's applier, still asks for a Repair.
func TestDecideByAuthor_AnotherFoldersApplyDoesNotCloseAnEdit(t *testing.T) {
	f := newTeamsFixture(t, "author-other-folder", separateTeams...)
	f.write(teamEvent("team-b", "bob", "b1", "b11"))
	f.loop.finalizeOpenWindowWithReason(windowFinalizeReasonIdleTimeout)
	f.loop.endWake(0)
	f.loop.pushPending()

	startTeamARound(t, f)
	f.endApplies(ApplySucceeded)
	require.Contains(t, f.loop.openEdits, clusterObjectOf(teamEvent("team-b", "bob", "b1", "b11")),
		"apps-a's apply does not hold team-b's edit")

	f.appliersNamed("apps-b").repair = false
	assert.True(t, f.loop.judgeAuthor(writtenBy(teamEvent("team-b", "bob", "b1", "b10"), fluxUser)))
	assert.True(t, f.appliersNamed("apps-b").repair, "team-b's applier is asked to put the edit back")
}

// TestDecideByAuthor_AWriteToAGitTargetNoApplierAppliesIsMirrored: a Flux applier's default username is
// every Kustomization's, so another Kustomization's write in the same cluster names it too. bravo, on the
// same branch, names no applier claim and only mirrors the cluster: a write there is mirrored whoever
// made it, and an edit there opens nothing, since no apply would ever close it.
func TestDecideByAuthor_AWriteToAGitTargetNoApplierAppliesIsMirrored(t *testing.T) {
	loop, _ := sentAttempt(t)
	assert.False(t, loop.judgeAuthor(deploymentWrite("bravo", "2", fluxUser)), "mirrored into bravo's folder")
	assert.False(t, loop.judgeAuthor(deploymentWrite("bravo", "3", alice)), "an edit there is mirrored")
	assert.Empty(t, loop.openEdits, "and kept open for no applier")

	assert.True(t, loop.judgeAuthor(deploymentWrite("alpha", "2", fluxUser)), "alpha's applier's write is not mirrored")
	assert.False(t, onlyApplier(t, loop).repair, "an edit of bravo's folder asks alpha's applier for nothing")
}
