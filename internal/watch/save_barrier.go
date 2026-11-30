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
// The mark of a stream is the newest write its collection holds that is not past the save: a list
// shows each object at its newest version, and an object written before the save shows that write
// unless it was written again since. A stream blocked in an audit wait has not handled its event
// yet, so it holds the save, which is the point. A write after the save never holds it: the person
// who files a save and then makes the edits it is for must not have those edits committed before
// the save attaches, which a mark at the save itself did whenever the collection was quiet until
// then, because only the later edit could carry the stream past it.
//
// A deletion just before the save is in no list, so the mark does not cover it; the removals the
// stream still holds do (streamProgress.await). A deletion just after the save, before the list, is
// waited for too: a removal carries no version to compare with the save's.
//
// The barrier rests on things Kubernetes does not promise: that resourceVersions of one API server
// are comparable as numbers across types, and that an object written again after the save was not
// also written before it, whose earlier version the list no longer shows. Where the first fails the
// barrier fails, and the save attaches without it. The second can let an earlier write reach the
// worker after the attach, where it joins the save's window if one is open; the save's commit holds
// the object's later state only if that write too reaches the worker before the window closes. The
// save's own timers bound every case.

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
		view, err := m.listCollection(ctx, clusterID, progress.key, save)
		if err != nil {
			return 0, fmt.Errorf("mark %s for %s: %w", progress.key.Collection().String(), gitDest.String(), err)
		}
		progress.await(view, deliver)
	}
	return len(streams), nil
}
