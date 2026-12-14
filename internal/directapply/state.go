// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// InventoryEntry is one object the applier applied, or is about to: the candidates of a later
// prune. UID is empty for an object an apply is about to create.
type InventoryEntry struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	UID        string `json:"uid,omitempty"`
}

func entryOf(obj *unstructured.Unstructured, uid string) InventoryEntry {
	return InventoryEntry{
		APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(),
		Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: uid,
	}
}

// id is an entry's identity across API versions: group, kind, namespace and name.
func (e InventoryEntry) id() objectKey {
	group := ""
	if i := strings.IndexByte(e.APIVersion, '/'); i >= 0 {
		group = e.APIVersion[:i]
	}
	return objectKey{group: group, kind: e.Kind, namespace: e.Namespace, name: e.Name}
}

func (e InventoryEntry) ref() *protocol.ObjectRef {
	return &protocol.ObjectRef{APIVersion: e.APIVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name}
}

// State is what the applier keeps across its own restarts: what it applied, and the operation it
// ran last. The DirectApplier's status will hold it; the spike keeps it behind StateStore.
type State struct {
	Inventory []InventoryEntry    `json:"inventory,omitempty"`
	Operation *protocol.Operation `json:"operation,omitempty"`
	// Plan holds the plan events of the operation, stored before any write they announce: after a
	// crash, the operator decides each write whose answer it never got by them. An object with no
	// plan here was never written by the operation.
	Plan []protocol.Event `json:"plan,omitempty"`
}

// StateStore keeps the applier's State. Save must be durable when it returns: a crash right after
// it leaves exactly that state.
type StateStore interface {
	Load(ctx context.Context) (State, error)
	Save(ctx context.Context, s State) error
}

// MemoryStore is a StateStore in memory. Two Applier values over one MemoryStore are the same
// applier before and after a restart.
type MemoryStore struct {
	mu    sync.Mutex
	state State
}

// Load returns a copy of the state.
func (m *MemoryStore) Load(context.Context) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyState(m.state), nil
}

// Save replaces the state.
func (m *MemoryStore) Save(_ context.Context, s State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = copyState(s)
	return nil
}

func copyState(s State) State {
	out := State{
		Inventory: append([]InventoryEntry(nil), s.Inventory...),
		Plan:      append([]protocol.Event(nil), s.Plan...),
	}
	if s.Operation != nil {
		op := *s.Operation
		out.Operation = &op
	}
	return out
}
