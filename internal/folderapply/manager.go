// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	// managerPrefix begins the field manager of every FolderApplier.
	managerPrefix = "folder-apply/"
	// maxManagerBytes is the longest field manager the API server takes.
	maxManagerBytes = 128
	// managerHashBytes is how much of a name's hash ends a field manager that was cut.
	managerHashBytes = 8
)

// fieldManagerOf is the field manager of the FolderApplier owner names, as <namespace>/<name>. Each has
// one of its own, so two that write one object conflict: the API server then refuses the second one's
// create. A name too long for a field manager is cut, and ends in a hash of the whole.
func fieldManagerOf(owner string) string {
	manager := managerPrefix + owner
	if len(manager) <= maxManagerBytes {
		return manager
	}
	sum := sha256.Sum256([]byte(owner))
	suffix := "-" + hex.EncodeToString(sum[:managerHashBytes])
	return manager[:maxManagerBytes-len(suffix)] + suffix
}
