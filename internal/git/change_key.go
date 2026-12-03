// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A change key names the change a write belongs to (docs/future/commit-window-use-cases.md, "Saving: a
// change key on every write"). A write carries it in its Audit-ID header, as "chg-<key>.<n>", and names
// the window it lands in: its author's open window takes the first key written in it, and a write of
// another key closes that window first (docs/design/commit-window-grouping.md). A CommitRequest that
// names a key in spec.changeKey needs a window of that key, and finishes that change only. One without a
// key saves the window its author has open, whatever its key, and finishes the change of the window it
// attached to, if that window took a key (finishChange). Keys are chosen by clients and unbounded in
// number, so a key is never a metric label.

const (
	// ChangeKeyAuditIDPrefix starts every Audit-ID that carries a change key. A fixed prefix keeps a
	// client that already sends structured audit IDs from getting a key by accident.
	ChangeKeyAuditIDPrefix = "chg-"
	// ChangeKeyAuditIDSeparator ends the key inside an Audit-ID: what follows it is the client's own,
	// different for every request, since audit consumers pair a request's stages by its ID.
	ChangeKeyAuditIDSeparator = "."
	// ChangeKeyMaxLength is the longest change key: a DNS label's length, so a key is also a valid
	// label value.
	ChangeKeyMaxLength = 63
	// ChangeKeyPattern is the syntax of a change key: a DNS label, lowercase letters, digits and "-",
	// starting and ending with a letter or digit. The schema of CommitRequest.spec.changeKey is the same
	// pattern; TestChangeKeyPattern_IsTheCRDRule keeps the two equal.
	ChangeKeyPattern = `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
)

var changeKeySyntax = regexp.MustCompile(ChangeKeyPattern)

// ValidChangeKey reports whether key is a change key.
func ValidChangeKey(key string) bool {
	return len(key) <= ChangeKeyMaxLength && changeKeySyntax.MatchString(key)
}

// ChangeKeyFromAuditID is the change key an Audit-ID carries, or "" when it carries none. Only the
// exact shape "chg-<key>.<n>", with a valid key and a non-empty <n>, carries one: a server-made UUID,
// a client's own tracing ID and every near miss are keyless.
func ChangeKeyFromAuditID(auditID string) string {
	rest, ok := strings.CutPrefix(auditID, ChangeKeyAuditIDPrefix)
	if !ok {
		return ""
	}
	key, suffix, ok := strings.Cut(rest, ChangeKeyAuditIDSeparator)
	if !ok || suffix == "" || !ValidChangeKey(key) {
		return ""
	}
	return key
}

// changeKeyPatternMaxLength bounds spec.commit.changeKey.fromAuditID, as the schema does.
const changeKeyPatternMaxLength = 512

// ChangeKeyMatcher reads the change key from an Audit-ID by a GitTarget's pattern. The zero value,
// and a nil one, read it by the built-in rule (ChangeKeyFromAuditID).
type ChangeKeyMatcher struct {
	re *regexp.Regexp
}

// CompileChangeKeyPattern compiles spec.commit.changeKey.fromAuditID. The pattern must match the
// whole Audit-ID, so it is anchored at both ends, and it must have exactly one capture group, the
// key. Go's regexp is RE2: matching is linear in the length of the ID, whatever the pattern, so a
// pattern a tenant writes cannot stall the worker. An empty pattern is the built-in rule.
func CompileChangeKeyPattern(pattern string) (*ChangeKeyMatcher, error) {
	if pattern == "" {
		return &ChangeKeyMatcher{}, nil
	}
	if len(pattern) > changeKeyPatternMaxLength {
		return nil, fmt.Errorf("longer than %d characters", changeKeyPatternMaxLength)
	}
	re, err := regexp.Compile(`^(?:` + pattern + `)$`)
	if err != nil {
		return nil, err
	}
	if groups := re.NumSubexp(); groups != 1 {
		return nil, fmt.Errorf("has %d capture groups; it needs exactly one, the change key "+
			"(write other groups as (?:...))", groups)
	}
	return &ChangeKeyMatcher{re: re}, nil
}

// KeyFrom is the change key auditID carries, or "" when it carries none: when the pattern does not
// match the whole ID, or the captured text is not a change key.
func (m *ChangeKeyMatcher) KeyFrom(auditID string) string {
	if m == nil || m.re == nil {
		return ChangeKeyFromAuditID(auditID)
	}
	match := m.re.FindStringSubmatch(auditID)
	if match == nil || !ValidChangeKey(match[1]) {
		return ""
	}
	return match[1]
}

// maxEarlierWindowsPerChange bounds the earlier windows a change remembers, and a CommitRequest lists
// (CommitRequest.status.earlierCommitWindows): the newest are kept.
const maxEarlierWindowsPerChange = 10

// maxRememberedChanges bounds how many changes the worker remembers the closed windows of: past it,
// the change whose window closed longest ago is forgotten first.
const maxRememberedChanges = 256

// changeID is a change: its key, written by one author to one GitTarget. Two authors who use one key
// have two changes, and so does one key used in two GitTargets. Where writers share windows, a change
// is its key in its GitTarget, whoever writes it: shared is set and author is empty.
type changeID struct {
	gitTargetName      string
	gitTargetNamespace string
	author             string
	namesActor         bool
	shared             bool
	key                string
}

// changeOf is the change a window collects, by the comparison a CommitRequest matches it with.
func changeOf(w *openWindow) changeID {
	if w.shared {
		return changeID{
			gitTargetName: w.GitTarget, gitTargetNamespace: w.GitTargetNamespace, namesActor: true, shared: true,
			key: w.ChangeKey,
		}
	}
	return changeID{
		gitTargetName: w.GitTarget, gitTargetNamespace: w.GitTargetNamespace, author: w.Author,
		namesActor: w.Attribution.NamesActor(), key: w.ChangeKey,
	}
}

// change is the change of key a request finishes: the shared change once it attached to a shared
// window, or once sharedChangeOf found its author wrote in one that closed; its author's otherwise. key
// is the key of the window it attached to, which a request without a key of its own takes too.
func (p *pendingCommitRequest) change(key string) changeID {
	if p.sharedChange {
		return changeID{
			gitTargetName: p.gitTargetName, gitTargetNamespace: p.gitTargetNamespace, namesActor: true,
			shared: true, key: key,
		}
	}
	return changeID{
		gitTargetName: p.gitTargetName, gitTargetNamespace: p.gitTargetNamespace, author: p.author.Username,
		namesActor: p.attribution.NamesActor(), key: key,
	}
}

// changeHistory is the windows of each keyed change that closed before a save finished it: what
// splits a change, when anything closes its window before the person is done. A save that finishes the
// change lists them, so the split is visible, and forgets them: a key used again after that starts a
// new change in all but name. It is bounded per change and in changes.
type changeHistory struct {
	changes map[changeID]*closedWindows
	seq     uint64
}

// closedWindows is the windows of one change that closed, oldest first, and when the last one did, in
// the order of every change's closes.
type closedWindows struct {
	windows []closedWindow
	seq     uint64
}

// closedWindow is one closed window of a change, and the people who wrote in it when it was shared: a
// save of theirs that reaches no window finishes the shared change (sharedChangeOf). They are at most
// maxWindowAuthors, and are forgotten with the window, so what a change remembers is bounded by its
// windows.
type closedWindow struct {
	name         WindowName
	participants []string
}

// closed remembers window, which just closed, as a window of its change. A keyless window is no
// change's.
func (h *changeHistory) closed(window *openWindow) {
	if window.ChangeKey == "" || window.name == "" {
		return
	}
	if h.changes == nil {
		h.changes = map[changeID]*closedWindows{}
	}
	id := changeOf(window)
	entry := h.changes[id]
	if entry == nil {
		if len(h.changes) >= maxRememberedChanges {
			h.forgetOldest()
		}
		entry = &closedWindows{}
		h.changes[id] = entry
	}
	h.seq++
	entry.seq = h.seq
	closed := closedWindow{name: WindowName{Name: window.name, Namespace: window.GitTargetNamespace}}
	if window.shared {
		closed.participants = append(closed.participants, window.Author)
		for _, user := range window.coAuthors {
			closed.participants = append(closed.participants, user.Username)
		}
	}
	entry.windows = append(entry.windows, closed)
	if over := len(entry.windows) - maxEarlierWindowsPerChange; over > 0 {
		entry.windows = append([]closedWindow(nil), entry.windows[over:]...)
	}
}

// forgetOldest forgets the change whose window closed longest ago.
func (h *changeHistory) forgetOldest() {
	var oldest changeID
	var oldestSeq uint64
	for id, entry := range h.changes {
		if oldestSeq == 0 || entry.seq < oldestSeq {
			oldest, oldestSeq = id, entry.seq
		}
	}
	delete(h.changes, oldest)
}

// earlier is the windows of change that closed, oldest first, except the one named except.
func (h *changeHistory) earlier(change changeID, except string) []WindowName {
	entry := h.changes[change]
	if entry == nil {
		return nil
	}
	var out []WindowName
	for _, window := range entry.windows {
		if window.name.Name != except {
			out = append(out, window.name)
		}
	}
	return out
}

// sharedChangeOf reports whether the request, which attached to no window, saves the shared change of
// its key: a shared window of the key closed, and its author wrote in it. A save of someone who wrote
// nothing in the change leaves the change to its participants, as it would not attach to its window.
func (h *changeHistory) sharedChangeOf(p *pendingCommitRequest) bool {
	if !p.attribution.NamesActor() {
		return false
	}
	shared := changeID{
		gitTargetName: p.gitTargetName, gitTargetNamespace: p.gitTargetNamespace, namesActor: true, shared: true,
		key: p.changeKey,
	}
	entry := h.changes[shared]
	if entry == nil {
		return false
	}
	for _, window := range entry.windows {
		if slices.Contains(window.participants, p.author.Username) {
			return true
		}
	}
	return false
}

// finished forgets change: a save finished it.
func (h *changeHistory) finished(change changeID) {
	delete(h.changes, change)
}
