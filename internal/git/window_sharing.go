// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A GitTarget whose writers share windows (spec.commit.window.otherAuthors "Join",
// docs/design/commit-window-grouping.md, "Other people's writes") lets another person's write join a
// window when it is related to it: it carries the window's change key, or it writes an object the window
// holds under a key that agrees with the window's (equal, or one of them has none). A key decides before
// an object does. Those rules decide how someone who is not in a window enters it; someone already in it
// keeps writing in it (ownedBy), whatever they write next. An unrelated write of someone in no window
// never joins one, whatever the repository layout: it opens a window of its own, beside the others while
// the footprints allow (footprint.go). A person is in at most one
// window; a write that takes them into another person's window closes their own first
// (windowFinalizeReasonJoinedAnotherWindow).
//
// The window's first writer is its commit's author, fixed when it opens. Everyone else who wrote in it
// is a co-author, in the order of their first write: the operator appends a Co-authored-by trailer for
// each after the rendered message, so no template can leave them out. Any participant can save the
// window; a save from someone who wrote nothing in it is refused, as a save of another author's window
// is.
//
// Only resolved authors share. A write whose author was not found has no name to credit, and keeps a
// window of its own, as in every GitTarget.

// maxWindowAuthors is how many people one commit names: its author and up to seven co-authors. A write
// of one more person closes a full shared window first (windowFinalizeReasonAuthorLimit), and opens the
// next window of its change key with that person as its author. The bound keeps what a window, its
// record and the change history keep of people small, without cutting anyone from a commit.
const maxWindowAuthors = 8

// trailerCoAuthoredBy credits a co-author of a shared window: the key GitHub and GitLab read.
const trailerCoAuthoredBy = "Co-authored-by"

// ownedBy reports whether the window is the one the author of the write e is in: of e's author,
// attribution and GitTarget, or, for a shared window, one e's resolved author wrote in. A person has at
// most one such window per GitTarget.
func (w *openWindow) ownedBy(e Event) bool {
	if w == nil {
		return false
	}
	if !w.shared {
		return w.sameAuthor(e)
	}
	return w.sharesWith(e) && w.participates(e.UserInfo.Username)
}

// sharesWith reports whether the write e may join the window as another person's write: the window is
// shared, and e is of a resolved author on its GitTarget. Whether e is related to the window is
// sameKey's and sameObject's to say.
func (w *openWindow) sharesWith(e Event) bool {
	return w != nil && w.shared && e.Attribution == AttributionResolved &&
		e.GitTargetName == w.GitTarget && e.GitTargetNamespace == w.GitTargetNamespace
}

// sameKey reports whether the write e names the change key of the shared window, whoever wrote in it.
// Two shared windows of one GitTarget never have the same key, since a write of that key joins the
// window that has it.
func (w *openWindow) sameKey(e Event) bool {
	return e.ChangeKey != "" && w.sharesWith(e) && w.ChangeKey == e.ChangeKey
}

// sameObject reports whether the write e writes an object the shared window holds, under a key that
// agrees with the window's: the same key, or no key on one of them. A different key is another change,
// and the overlap closes the window instead (path_conflict).
func (w *openWindow) sameObject(e Event) bool {
	return w.sharesWith(e) && w.holds(e) &&
		(e.ChangeKey == "" || w.ChangeKey == "" || e.ChangeKey == w.ChangeKey)
}

// userInfoOverheadBytes is what keeping one identity costs beyond its strings.
const userInfoOverheadBytes = 64

// userInfoCharge is what keeping an identity costs against the retained-byte budget.
func userInfoCharge(user UserInfo) int64 {
	return userInfoOverheadBytes + int64(len(user.Username)+len(user.UID)+len(user.DisplayName)+len(user.Email))
}

// identitiesCharge is what a window, or the write it closed into, pays for keeping its author's and
// co-authors' identities: nothing while one person wrote it, since their identity is the one its
// writes carry. Once someone else writes, a later write can replace every write of the author, and
// the identities may be all that is left of them, so all of them are paid for from then on.
func identitiesCharge(author UserInfo, coAuthors []UserInfo) int64 {
	if len(coAuthors) == 0 {
		return 0
	}
	charge := userInfoCharge(author)
	for _, user := range coAuthors {
		charge += userInfoCharge(user)
	}
	return charge
}

// coAuthorCharge is what the window's charge grows by for user, the co-author noteWriter just added:
// their identity, and with the first co-author the author's too (identitiesCharge).
func (w *openWindow) coAuthorCharge(user UserInfo) int64 {
	if len(w.coAuthors) == 1 {
		return userInfoCharge(w.authorInfo) + userInfoCharge(user)
	}
	return userInfoCharge(user)
}

// fullFor reports whether the write e would make one person too many in the window: a shared window that
// names maxWindowAuthors already, of which e's author is not one.
func (w *openWindow) fullFor(e Event) bool {
	return w.shared && 1+len(w.coAuthors) >= maxWindowAuthors && !w.participates(e.UserInfo.Username)
}

// participates reports whether username wrote in the window: its author, or one of its co-authors.
func (w *openWindow) participates(username string) bool {
	if username == w.Author {
		return true
	}
	return slices.ContainsFunc(w.coAuthors, func(u UserInfo) bool { return u.Username == username })
}

// noteWriter records the author of the write e, which the window just collected, and reports whether
// they are a new co-author.
func (w *openWindow) noteWriter(e Event) bool {
	if !w.shared || w.participates(e.UserInfo.Username) {
		return false
	}
	w.coAuthors = append(w.coAuthors, e.UserInfo)
	return true
}

// saves reports whether the request's author may save the window, whatever its change key: the window
// is of the request's GitTarget, and of its author, or, for a shared window, the author wrote in it.
func (p *pendingCommitRequest) saves(w *openWindow) bool {
	if p == nil || w == nil {
		return false
	}
	if !w.shared {
		return p.sameAuthorAs(w)
	}
	return p.gitTargetName == w.GitTarget && p.gitTargetNamespace == w.GitTargetNamespace &&
		p.attribution.NamesActor() && w.participates(p.author.Username)
}

// coAuthorLines is a Co-authored-by line for each of users, signed the way the commit's author is
// (authorName, authorEmail), in their order.
func coAuthorLines(users []UserInfo) []string {
	lines := make([]string, 0, len(users))
	for _, user := range users {
		lines = append(lines, fmt.Sprintf("%s: %s <%s>", trailerCoAuthoredBy, authorName(user), authorEmail(user)))
	}
	return lines
}

// trailerLine matches a line git reads as a trailer: a key of letters, digits and "-", then a colon,
// with spaces or tabs allowed before it.
var trailerLine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*[ \t]*:`)

// withCoAuthors appends a Co-authored-by line for each of coAuthors to the rendered message. Git and the
// forges read trailers from the message's last paragraph alone, so the lines join that paragraph when it
// is a trailer block, and form a paragraph of their own otherwise. The message is kept byte for byte
// before them, and its final line breaks after them.
func withCoAuthors(message string, coAuthors []UserInfo) string {
	if len(coAuthors) == 0 {
		return message
	}
	lines := strings.Join(coAuthorLines(coAuthors), "\n")
	body := strings.TrimRight(message, "\n")
	end := message[len(body):]
	if body == "" {
		return lines + end
	}
	if last, ok := lastParagraph(body); ok && isTrailerParagraph(last) {
		return body + "\n" + lines + end
	}
	return body + "\n\n" + lines + end
}

// lastParagraph returns what follows the last blank line of body, and false when body has no blank
// line. A blank line is empty or holds only spaces and tabs, and a run of them separates paragraphs as
// one does, as git reads them.
func lastParagraph(body string) (string, bool) {
	lines := strings.Split(body, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			return strings.Join(lines[i+1:], "\n"), true
		}
	}
	return "", false
}

// isTrailerParagraph reports whether paragraph is a block of trailers, as git reads one: it opens with a
// trailer, and every other line is a trailer or folds the value of the one before it, starting with a
// space or a tab.
func isTrailerParagraph(paragraph string) bool {
	for i, line := range strings.Split(paragraph, "\n") {
		folded := i > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t"))
		if !folded && !trailerLine.MatchString(line) {
			return false
		}
	}
	return true
}
