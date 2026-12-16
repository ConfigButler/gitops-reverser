// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

const (
	// DefaultConcurrent is how many runs a process has going at once, as kustomize-controller's
	// --concurrent.
	DefaultConcurrent = 4
	// maxStateBytes is how much of a FolderApplier's status its inventory may take. etcd takes an object of
	// 1.5 MiB; the rest is for the conditions and the operation.
	maxStateBytes = 1280 << 10
	// uidBytes is the length of a uid.
	uidBytes = 36
	// kib is a KiB.
	kib = 1 << 10
)

// fitsStatus refuses a folder whose inventory is too large to store, before anything is written.
func fitsStatus(inventory []InventoryEntry) error {
	// Each object at its longest: with the uid an answer brings.
	uid := strings.Repeat("u", uidBytes)
	st := State{Inventory: make([]InventoryEntry, len(inventory))}
	for i, e := range inventory {
		e.UID = uid
		st.Inventory[i] = e
	}
	var status v1alpha3.FolderApplierStatus
	setState(&status, st)
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	if len(raw) > maxStateBytes {
		return fmt.Errorf("the record of its %d objects takes %d KiB, and a FolderApplier holds %d KiB: apply it as "+
			"more than one folder", len(inventory), len(raw)/kib, maxStateBytes/kib)
	}
	return nil
}
