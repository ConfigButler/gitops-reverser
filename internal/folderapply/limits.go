// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

const (
	// DefaultConcurrent is how many runs a process has going at once, as kustomize-controller's
	// --concurrent.
	DefaultConcurrent = 4
	// maxStateBytes is how much of a FolderApplier's status its inventory and plan may take. etcd takes an
	// object of 1.5 MiB; the rest is for the conditions, the operation, and the fields some plans carry.
	maxStateBytes = 1280 << 10
	// uidBytes is the length of a uid, and versionBytes the longest a resourceVersion can be.
	uidBytes     = 36
	versionBytes = 20
	// kib is a KiB.
	kib = 1 << 10
)

// fitsStatus refuses a folder whose inventory and plan are too large to store, before anything is written:
// the plan is stored before each stage, and a folder that does not fit would otherwise fail with part of it
// applied.
func fitsStatus(inventory []InventoryEntry) error {
	// What each object adds at its longest: the uid an answer brings, and the plan of its write.
	uid, version := strings.Repeat("u", uidBytes), strings.Repeat("9", versionBytes)
	st := State{Inventory: make([]InventoryEntry, len(inventory)), Plan: make([]protocol.Event, len(inventory))}
	for i, e := range inventory {
		st.Plan[i] = protocol.Event{
			Event: protocol.EventPlan, Object: e.ref(), Action: protocol.ActionCreate, ReadVersion: version,
		}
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

// planLog is the plan of a run as it is stored: the last plan of each object, in the order they were first
// announced, so it never holds more than one entry for an object.
type planLog struct {
	order   []objectKey
	entries map[objectKey]planEntry
	// changes counts what was added.
	changes int
}

// planEntry is the last plan of an object. take is the applier's own write that made the version the plan
// was read at, when there was one.
type planEntry struct {
	plan protocol.Event
	take *protocol.Event
}

func (l *planLog) add(ev protocol.Event) {
	if ev.Object == nil || (ev.Event != protocol.EventPlan && ev.Event != protocol.EventTake) {
		return
	}
	key := InventoryEntry{
		APIVersion: ev.Object.APIVersion, Kind: ev.Object.Kind, Namespace: ev.Object.Namespace, Name: ev.Object.Name,
	}.id()
	if l.entries == nil {
		l.entries = map[objectKey]planEntry{}
	}
	entry, known := l.entries[key]
	if !known {
		l.order = append(l.order, key)
	}
	if ev.Event == protocol.EventTake {
		entry.take = &ev
	} else {
		if entry.take != nil && entry.take.Version != ev.ReadVersion {
			entry.take = nil // something wrote the object since
		}
		entry.plan = ev
	}
	l.entries[key] = entry
	l.changes++
}

// events are the plans as a report has them: a take before the plan of the write it was made for.
func (l *planLog) events() []protocol.Event {
	out := make([]protocol.Event, 0, len(l.order))
	for _, key := range l.order {
		entry := l.entries[key]
		if entry.take != nil && entry.take.Version == entry.plan.ReadVersion {
			out = append(out, *entry.take)
		}
		out = append(out, entry.plan)
	}
	return out
}
