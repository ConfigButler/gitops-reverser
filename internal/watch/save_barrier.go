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
// The mark of a stream is the save's own resourceVersion, or the newest write its collection holds
// when that is older: a quiet collection whose last write came before the save has nothing more to
// deliver, and must not hold the save until a bookmark. A stream blocked in an audit wait has not
// handled its event yet, so it holds the save, which is the point.
//
// The barrier rests on two things Kubernetes does not promise: that resourceVersions of one API
// server are comparable as numbers across types, and that a deletion, which no list shows, came
// after the save. Where the first fails the barrier fails, and the save attaches without it; the
// second is the apply barrier's limit too. Either way the save's own timers bound it.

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
		newest, err := m.collectionMark(ctx, clusterID, progress.key)
		if err != nil {
			return 0, fmt.Errorf("mark %s for %s: %w", progress.key.Collection().String(), gitDest.String(), err)
		}
		progress.await(min(newest, save), deliver)
	}
	return len(streams), nil
}
