// SPDX-License-Identifier: Apache-2.0

package git

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// generatedTrailerKeyPattern matches a line that git reads as one of the trailers a commit's account
// ends with (commit_trailers.go): Audit-ID, any Audit-ID- key, Audit-Matched or Commit-Request, in any
// case, with optional spaces before the colon, as git matches a trailer key. The CEL rule on
// CommitRequest.spec.message is the same pattern; TestGeneratedTrailerKeyPattern_IsTheCRDRule keeps
// the two equal.
const generatedTrailerKeyPattern = `(?im)^(audit-id(-[a-z0-9-]*)?|audit-matched|commit-request) *:`

var generatedTrailerKey = regexp.MustCompile(generatedTrailerKeyPattern)

// ValidateLiteralCommitMessage checks a literal override without altering its bytes. It refuses a
// line with a generated trailer key (generatedTrailerKeyPattern).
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
		return errors.New("commit message must not contain a line starting with Audit-ID, Audit-Matched " +
			"or Commit-Request followed by a colon: GitOps Reverser writes those trailers itself")
	}
	return nil
}
