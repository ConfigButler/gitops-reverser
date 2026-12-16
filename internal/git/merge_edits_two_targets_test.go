// SPDX-License-Identifier: Apache-2.0

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two GitTargets can hold one object, each in a folder of its own. What happens to it in one folder says nothing about
// the other.

// inTeamB is event, as the watch of team-b delivers it.
func inTeamB(event Event) Event {
	event.GitTargetName, event.Path = secondFolder, secondFolder
	return event
}

// secondFolderToo adds team-b to the loop, applied by the same applier.
func (f *mergeFixture) secondFolderToo() {
	f.t.Helper()
	state := f.echoApplier()
	target := state.targets[0]
	target.ref.Name, target.folder = secondFolder, secondFolder
	state.targets = append(state.targets, target)
}

func TestMergeEdits_AFailureInOneFolderLeavesTheOther(t *testing.T) {
	f := newSettingsFixture(t, "merge-two-targets")
	f.secondFolderToo()
	f.loop.noteVersion(ptrTo(inTeamB(f.live(fluxUser, settings("a1", "b1")))))

	edit := f.live(alice, settings("a2", "b1"))
	f.loop.didNotReachGit(objectsOf([]Event{edit}), f.loop.decisions)

	other := inTeamB(f.live(alice, settings("a2", "b1")))
	f.loop.noteVersion(&other)
	assert.NotEmpty(t, other.edits, "team-b missed nothing, so its edit is written by field")
	same := f.live(alice, settings("a2", "b1"))
	f.loop.noteVersion(&same)
	assert.Empty(t, same.edits, "team-a's is the whole object")
}

func TestMergedObject_InOneFolderIsNotForgottenForTheOther(t *testing.T) {
	f, req := mergedLimits(t, "merged-two-targets")
	f.secondFolderToo()
	mirrored := inTeamB(f.live(alice, limits("1", "3")))
	f.loop.notePublishedMerge(mirrored, nil, "c0ffee")
	require.Len(t, f.loop.mergedObjects, 1, "team-b wrote the cluster's version, and team-a still holds a merge")

	f.refuses(req, refusedLimits())
	assert.Equal(t, limits("1", "3"), f.file(limitsFile))
}

// Two kinds of one name can be served by two API groups.
func TestMergedObject_ARefusalNamesOneOfTwoAPIGroups(t *testing.T) {
	unfit := refusedLimits()
	unfit.Group = "shop.example.com"
	other := unfit
	other.Group = "other.example.com"
	unknown := refusedLimits()
	unknown.GroupUnknown = true

	for name, tc := range map[string]struct {
		refused  RefusedObject
		alone    bool
		putsBack bool
	}{
		"the group of the merged object":                          {refused: unfit, putsBack: true},
		"another group":                                           {refused: other},
		"no group, and one object it can be":                      {refused: unknown, alone: true, putsBack: true},
		"no group, and two merged objects that differ in nothing": {refused: unknown},
	} {
		t.Run(name, func(t *testing.T) {
			f, req := mergedLimits(t, "merged-groups")
			if !tc.alone {
				for key, merged := range f.loop.mergedObjects {
					key.object.object = "other.example.com/orders/default/limits"
					merged.identifier.Group, merged.seq = "other.example.com", merged.seq+100
					f.loop.mergedObjects[key] = merged
					f.echoApplier().inflight.merged[key] = merged.seq
					break
				}
			}
			f.refuses(req, tc.refused)
			want := limits("5", "3")
			if tc.putsBack {
				want = limits("1", "3")
			}
			assert.Equal(t, want, f.file(limitsFile))
		})
	}
}

func ptrTo(event Event) *Event { return &event }
