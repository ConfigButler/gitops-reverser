// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"strings"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// sourceStampPrefix opens the comment line an encrypted file starts with: the version of the live
// object it was written from.
//
// Encrypting the same object twice gives different bytes and nothing here decrypts, so the file
// itself cannot say whether it is current. The ciphertext cache can, but it starts empty, and without
// the stamp every restart rewrote every encrypted file.
//
// It is a comment and not an annotation because an annotation would reach the live object through an
// applier, move its resourceVersion, and so make itself stale.
const sourceStampPrefix = "# configbutler.ai/source: "

// sourceStamp is the stamp line for the object version meta names, or "" when meta names none: a
// producer that observed no object leaves both empty, and an empty version must never match.
func sourceStamp(meta ResourceMeta) string {
	if !isOneWord(meta.UID) || !isOneWord(meta.ResourceVersion) {
		return ""
	}
	return sourceStampPrefix + "uid=" + meta.UID + " resourceVersion=" + meta.ResourceVersion + "\n"
}

// isOneWord reports whether s is not empty and holds no whitespace. Both values come from the source
// cluster, and a line break in one would end the comment.
func isOneWord(s string) bool {
	fields := strings.Fields(s)
	return len(fields) == 1 && fields[0] == s
}

// stampSource puts the stamp above an encrypted file. It goes on after encryption: SOPS leaves
// comments out of its integrity check, but encrypts them under a rule that covers the whole file. A
// file that cannot carry a stamp is returned as it is, and is rewritten after a restart.
func stampSource(encrypted []byte, meta ResourceMeta) []byte {
	stamp := sourceStamp(meta)
	if stamp == "" || !carriesStamp(encrypted) {
		return encrypted
	}
	return append([]byte(stamp), encrypted...)
}

// stampedFrom reports whether file is an encrypted file written from exactly the version meta names.
//
// It trusts the stamp: a file edited in Git that kept its stamp is taken as current. What it does not
// trust is a file that is no longer encrypted, since decrypting one in place keeps its comments.
func stampedFrom(file []byte, meta ResourceMeta) bool {
	stamp := sourceStamp(meta)
	return stamp != "" && bytes.HasPrefix(file, []byte(stamp)) && carriesStamp(file)
}

// carriesStamp reports whether content is one SOPS-encrypted document that a comment cannot change.
// Under encrypted_comment_regex and unencrypted_comment_regex a comment decides what is encrypted, so
// a stamp such a pattern matches would make the file impossible to decrypt.
func carriesStamp(content []byte) bool {
	if manifestedit.DocumentCount(content) != 1 {
		return false
	}
	var doc struct {
		SOPS map[string]any `json:"sops"`
	}
	if err := sigsyaml.Unmarshal(content, &doc); err != nil || len(doc.SOPS) == 0 {
		return false
	}
	_, encryptedByComment := doc.SOPS["encrypted_comment_regex"]
	_, unencryptedByComment := doc.SOPS["unencrypted_comment_regex"]
	return !encryptedByComment && !unencryptedByComment
}
