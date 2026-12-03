// SPDX-License-Identifier: Apache-2.0

package git

// A GitTarget may collect one commit window at a time (spec.commit.window.concurrency "Serial",
// docs/design/commit-window-grouping.md). Its commits then keep the order the worker saw the writes
// in: unrelated work by Alice, then Bob, then Alice again commits as three windows in that order, where
// concurrent windows would commit Bob's first and both of Alice's together. Writes within one window are
// still combined, and other GitTargets on the branch keep their own setting.
//
// A write that needs another window closes the GitTarget's open window first (serial). A write that
// joins the open window, its author's own or one it is related to, closes nothing for it.

// closeForSerial closes the open windows of the write's GitTarget before the write opens another, when
// that GitTarget collects one window at a time. The setting is the one its open windows were opened
// under: they all share its current generation, since a change of the setting closes them.
func (l *branchWorkerEventLoop) closeForSerial(event Event) {
	for _, window := range l.windows.ofTarget(event.GitTargetName, event.GitTargetNamespace) {
		if window.serial {
			l.closeBeforeWrite(window, event, windowFinalizeReasonSerial,
				"the GitTarget collects one commit window at a time")
		}
	}
}
