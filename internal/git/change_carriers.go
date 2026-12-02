// SPDX-License-Identifier: Apache-2.0

package git

import (
	"crypto/sha256"
	"encoding/hex"
)

// A write names its change and says why it made it in its object's annotations, copied into its
// audit event by the change.configbutler.ai ValidatingAdmissionPolicy (docs/design/change-carriers.md).
// This file holds what the worker and the watch agree on about them.

const (
	// ChangeKeyAnnotation names the change a write belongs to, as a change key.
	ChangeKeyAnnotation = "configbutler.ai/change-key"
	// CommitMessageAnnotation is the commit message the write's change is saved with.
	CommitMessageAnnotation = "configbutler.ai/commit-message"
	// ChangeCauseAnnotation is kubectl's own: what `kubectl rollout history` shows. It is read as the
	// text it holds, whoever wrote it: a person through `kubectl annotate` or a manifest, or kubectl
	// itself, which puts the command line in it under the deprecated --record flag.
	ChangeCauseAnnotation = "kubernetes.io/change-cause"
)

// MessageSource is where a save's message came from: the configbutler.ai/message-from annotation of
// the CommitRequest the operator files for it. It is a record for a reader; no message is framed by it.
type MessageSource string

const (
	// MessageFromCommitMessage is the configbutler.ai/commit-message annotation.
	MessageFromCommitMessage MessageSource = "commit-message"
	// MessageFromChangeCause is kubernetes.io/change-cause.
	MessageFromChangeCause MessageSource = "change-cause"
)

// changeKeyFromMessagePrefix starts the change key derived from a message (ChangeKeyFromMessage).
const changeKeyFromMessagePrefix = "msg-"

// MessageCarried is the message a write carried, and where it came from: configbutler.ai/commit-message
// when the write set it, else kubernetes.io/change-cause. A message that breaks the rules of
// CommitRequest.spec.message is not carried: the policy checks them, but a policy edited by hand can
// let one through, and a save whose message is refused would be worse than none.
func MessageCarried(commitMessage, changeCause string) (string, MessageSource) {
	if commitMessage != "" && ValidateLiteralCommitMessage(commitMessage) == nil {
		return commitMessage, MessageFromCommitMessage
	}
	if changeCause != "" && ValidateLiteralCommitMessage(changeCause) == nil {
		return changeCause, MessageFromChangeCause
	}
	return "", ""
}

// ChangeKeyFromMessage is the change key of a message that names no key of its own: "msg-" and the
// first 16 hex digits of the message's SHA-256. Writes with the same sentence are one change, and a
// stray write of the same person, carrying no message, is not swept in.
func ChangeKeyFromMessage(message string) string {
	sum := sha256.Sum256([]byte(message))
	return changeKeyFromMessagePrefix + hex.EncodeToString(sum[:])[:16]
}
