// SPDX-License-Identifier: Apache-2.0

package git

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// A write names its change and says why it made it in its object's annotations, copied into its
// audit event by the change.configbutler.ai ValidatingAdmissionPolicy (docs/design/change-carriers.md).
// This file holds what the worker and the watch agree on about them.

const (
	// ChangeKeyAnnotation names the change a write belongs to, as a change key.
	ChangeKeyAnnotation = "configbutler.ai/change-key"
	// CommitMessageAnnotation is the commit message the write's change is saved with.
	CommitMessageAnnotation = "configbutler.ai/commit-message"
	// ChangeCauseAnnotation is kubectl's own: what `kubectl rollout history` shows, set by
	// `kubectl annotate` or a manifest, or by the deprecated --record flag.
	ChangeCauseAnnotation = "kubernetes.io/change-cause"
)

// MessageSource is where a save's message came from. It is the CommitRequest's
// configbutler.ai/message-from annotation, and .RequestMessageFrom in a requestTemplate.
type MessageSource string

const (
	// MessageFromCommitMessage is the configbutler.ai/commit-message annotation.
	MessageFromCommitMessage MessageSource = "commit-message"
	// MessageFromChangeCause is a sentence a person put in kubernetes.io/change-cause.
	MessageFromChangeCause MessageSource = "change-cause"
	// MessageFromRecordedCommand is a command line kubectl's --record put in
	// kubernetes.io/change-cause. The default message frames it as housekeeping: "chore: <command>".
	MessageFromRecordedCommand MessageSource = "recorded-command"
)

// recordedCommandPrefix frames a recorded command line in the default message.
const recordedCommandPrefix = "chore: "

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
		if IsRecordedCommand(changeCause) {
			return changeCause, MessageFromRecordedCommand
		}
		return changeCause, MessageFromChangeCause
	}
	return "", ""
}

// IsRecordedCommand reports whether a kubernetes.io/change-cause value is a command line kubectl's
// --record wrote. kubectl records only while --record is true, and lists every flag the command was
// given as " --name=value", --record itself included (parseCommandArguments in cli-runtime's
// record_flags.go), so a recorded value always holds a " --record=" flag. The program's name is no
// help: it is os.Args[0]'s base name, "oc" for OpenShift's client and whatever a symlink is called.
func IsRecordedCommand(changeCause string) bool {
	return strings.Contains(changeCause, " --record=")
}

// ChangeKeyFromMessage is the change key of a message that names no key of its own: "msg-" and the
// first 16 hex digits of the message's SHA-256. Writes with the same sentence are one change, and a
// stray write of the same person, carrying no message, is not swept in.
func ChangeKeyFromMessage(message string) string {
	sum := sha256.Sum256([]byte(message))
	return changeKeyFromMessagePrefix + hex.EncodeToString(sum[:])[:16]
}

// frameMessage is the default framing of a save's message without a requestTemplate: a recorded
// command line is housekeeping, every other message is the subject as written.
func frameMessage(message string, from MessageSource) string {
	if from == MessageFromRecordedCommand {
		return recordedCommandPrefix + message
	}
	return message
}
