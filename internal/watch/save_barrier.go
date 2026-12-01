// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// A save's barrier (docs/design/commit-trailers-and-watched-saves.md, step 1). A CommitRequest and
// the writes it saves come from one API server, but on separate watches, and each watch waits for
// its own events' audit facts. A save whose fact arrives first could reach the branch worker before
// a write the person made before saving, and its commit would miss it. So before a save attaches, it
// waits for every running stream of its GitTarget to have handled every write accepted before the
// save: then each of those writes is on the worker's queue, ahead of the save's attach.
//
// The barrier lists each stream's collection as it stood at the save's own resourceVersion: the API
// server's revision when it accepted the save. That list shows each object at its newest write NOT
// PAST the save, and the newest of those is the stream's mark. A write after the save is not in it,
// so it never holds the save: the person who files a save and then makes the edits it is for must not
// have those edits committed before the save attaches. An object written before the save and again
// after it shows its earlier write, which the save waits for. A stream blocked in an audit wait has
// not handled its event yet, so it holds the save, which is the point.
//
// A deletion just before the save is in no list, so the mark does not cover it; the removals the
// stream still holds do (streamProgress.await). A deletion after the save is still in the list, and
// is not waited for.
//
// A stream that has already handled a version at or past the save's, with no snapshot's removals
// still unsettled, has handed on everything before the save, and answers without a list.
//
// The barrier rests on something Kubernetes does not promise: that resourceVersions of one API server
// are comparable as numbers across types, so the save's, a CommitRequest's, places it among a
// Deployment's writes (docs/design/save-barrier.md#assumptions). A collection that refuses the list
// at the save's resourceVersion, such as one served by another API server, is listed as it is now,
// with every object past the save left out of the mark: the earlier write of an object written again
// since can then reach the worker after the attach. Where the barrier cannot be placed at all, the
// save attaches without it. The save's own timers bound every case.

// SaveBarrier marks every running stream of gitDest at the write a save, whose resourceVersion is
// saveResourceVersion, must not overtake, has each call deliver once it has handled that write, and
// returns how many streams will. It lists the source cluster, so it runs off the branch worker's loop.
func (m *Manager) SaveBarrier(
	ctx context.Context, gitDest types.ResourceReference, saveResourceVersion string, deliver func(),
) (int, error) {
	save, err := strconv.ParseUint(saveResourceVersion, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("the save's resourceVersion %q is not a number", saveResourceVersion)
	}
	streams := m.runningStreams(gitDest)
	clusterID := m.clusterIDForGitTarget(gitDest)
	for _, progress := range streams {
		if progress.answerPast(save, deliver) {
			recordBarrierList(ctx, barrierSave, listNone, 0)
			continue
		}
		view, err := m.listCollection(ctx, clusterID, progress, barrierSave, saveResourceVersion, save)
		if err != nil {
			return 0, fmt.Errorf("mark %s for %s: %w", progress.key.Collection().String(), gitDest.String(), err)
		}
		progress.await(view, deliver)
	}
	return len(streams), nil
}
