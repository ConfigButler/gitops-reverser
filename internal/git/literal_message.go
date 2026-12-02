// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// generatedTrailerKeyPattern matches a line that git reads as one of the trailers a commit's account
// ends with (commit_trailers.go): any key that starts with Audit-, the prefix the account reserves,
// Commit-Request or Change, in any case, with optional spaces before the colon, as git matches a trailer
// key. The CEL rule on
// CommitRequest.spec.message is the same pattern; TestGeneratedTrailerKeyPattern_IsTheCRDRule keeps
// the two equal.
const generatedTrailerKeyPattern = `(?im)^(audit-[a-z0-9-]+|commit-request|change) *:`

var generatedTrailerKey = regexp.MustCompile(generatedTrailerKeyPattern)

// scissorsMark is the cut line git ends a message at when it reads trailers, whatever comment string
// precedes it (wt_status_locate_end): the generated block after one is invisible to every trailer
// reader, --no-divider included. The CEL rule on CommitRequest.spec.message refuses it too;
// TestScissorsMark_IsTheCRDRule keeps the two equal.
const scissorsMark = "------------------------ >8 ------------------------"

// ValidateLiteralCommitMessage checks a literal override without altering its bytes. It refuses a
// line with a generated trailer key (generatedTrailerKeyPattern), and git's scissors line
// (scissorsMark).
// Empty means omission internally; the API schema rejects an explicitly empty field.
func ValidateLiteralCommitMessage(message string) error {
	if message == "" {
		return nil
	}
	if !utf8.ValidString(message) || utf8.RuneCountInString(message) > 1024 {
		return errors.New("commit message must contain at most 1024 valid Unicode characters")
	}
	if strings.TrimSpace(message) == "" {
		return errors.New("commit message must contain a non-whitespace character")
	}
	for _, r := range message {
		if (r < 0x20 && r != '\n') || r == 0x7f {
			return errors.New("commit message must not contain ASCII control characters other than newline")
		}
	}
	// A save's message precedes the generated block, so a line of its own with one of these keys is a
	// trailer a reader could take for the account's.
	if generatedTrailerKey.MatchString(message) {
		return errors.New("commit message must not contain a line starting with an Audit- key, " +
			"Commit-Request or Change followed by a colon: GitOps Reverser writes those trailers itself")
	}
	if strings.Contains(message, scissorsMark) {
		return errors.New("commit message must not contain git's scissors line, " + scissorsMark +
			": git reads no trailer after it, so it would hide the trailers GitOps Reverser writes")
	}
	return nil
}
