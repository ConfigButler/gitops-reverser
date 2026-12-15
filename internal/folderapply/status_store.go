// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// StatusStore keeps an applier's State in its FolderApplier's status: the inventory, the operation
// and the stored plan. Save returns once the API server stored it, so a crash right after leaves
// exactly that state. The applier is the status's only writer; a conflict is a reconcile of its own
// that wrote the conditions meanwhile, and is retried on the object read again.
type StatusStore struct {
	Client client.Client
	Key    types.NamespacedName
	// UID is the FolderApplier's. One created again under its name may apply another folder: an inventory
	// stored in it would have its prune delete what that folder never held.
	UID types.UID
}

// read reads the FolderApplier, and errs when it is gone or is another under the same name.
func (s StatusStore) read(ctx context.Context) (*v1alpha3.FolderApplier, error) {
	da := &v1alpha3.FolderApplier{}
	if err := s.Client.Get(ctx, s.Key, da); err != nil {
		return nil, fmt.Errorf("read FolderApplier %s: %w", s.Key, err)
	}
	if da.UID != s.UID {
		return nil, fmt.Errorf("FolderApplier %s was deleted and created again", s.Key)
	}
	return da, nil
}

// Load reads the state from the FolderApplier's status.
func (s StatusStore) Load(ctx context.Context) (State, error) {
	da, err := s.read(ctx)
	if err != nil {
		return State{}, err
	}
	return stateOf(da.Status), nil
}

// Save writes the state to the FolderApplier's status, leaving its conditions as they are.
func (s StatusStore) Save(ctx context.Context, st State) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		da, err := s.read(ctx)
		if err != nil {
			return err
		}
		setState(&da.Status, st)
		return s.Client.Status().Update(ctx, da)
	})
}

// stateOf is the State a FolderApplier's status holds.
func stateOf(status v1alpha3.FolderApplierStatus) State {
	st := State{}
	for _, e := range status.Inventory {
		st.Inventory = append(st.Inventory, InventoryEntry{
			APIVersion: e.APIVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name, UID: e.UID,
		})
	}
	if op := status.Operation; op != nil {
		st.Operation = &protocol.Operation{
			ID: op.ID, Commit: op.Commit, Mode: protocol.Mode(op.Mode), Phase: protocol.Phase(op.Phase),
			Cause: protocol.Cause(op.Cause), Reason: op.Reason,
		}
		for _, o := range op.OwnedByAnother {
			st.Operation.OwnedByAnother = append(st.Operation.OwnedByAnother,
				protocol.OwnedObject{Object: protocolRef(o.Object), Owner: o.Owner})
		}
	}
	for _, p := range status.Plan {
		ref := protocolRef(p.Object)
		if p.TakenUID != "" {
			st.Plan = append(st.Plan, protocol.Event{
				Event: protocol.EventTake, Object: &ref, UID: p.TakenUID, Version: p.ReadVersion,
			})
		}
		st.Plan = append(st.Plan, protocol.Event{
			Event: protocol.EventPlan, Object: &ref, Action: protocol.Action(p.Action), Reason: p.Reason,
			ReadVersion: p.ReadVersion, Expect: p.Expect,
		})
	}
	return st
}

// setState writes st into a FolderApplier's status.
func setState(status *v1alpha3.FolderApplierStatus, st State) {
	status.Inventory = nil
	for _, e := range st.Inventory {
		status.Inventory = append(status.Inventory, v1alpha3.FolderApplierInventoryEntry{
			FolderApplierObjectRef: v1alpha3.FolderApplierObjectRef{
				APIVersion: e.APIVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name,
			},
			UID: e.UID,
		})
	}
	status.Operation = nil
	if op := st.Operation; op != nil {
		status.Operation = &v1alpha3.FolderApplierOperation{
			ID: op.ID, Commit: op.Commit, Mode: string(op.Mode), Phase: string(op.Phase), Cause: string(op.Cause),
			Reason: op.Reason,
		}
		for _, o := range op.OwnedByAnother {
			status.Operation.OwnedByAnother = append(status.Operation.OwnedByAnother,
				v1alpha3.FolderApplierOwnedObject{Object: statusRef(o.Object), Owner: o.Owner})
		}
	}
	status.Plan = nil
	taken := "" // of the plan that follows (planLog.events)
	for _, ev := range st.Plan {
		if ev.Object == nil {
			continue
		}
		if ev.Event == protocol.EventTake {
			taken = ev.UID
			continue
		}
		status.Plan = append(status.Plan, v1alpha3.FolderApplierPlanEntry{
			Object: statusRef(*ev.Object), Action: string(ev.Action), Reason: ev.Reason, ReadVersion: ev.ReadVersion,
			TakenUID: taken, Expect: ev.Expect,
		})
		taken = ""
	}
}

func statusRef(r protocol.ObjectRef) v1alpha3.FolderApplierObjectRef {
	return v1alpha3.FolderApplierObjectRef{
		APIVersion: r.APIVersion, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name,
	}
}

func protocolRef(r v1alpha3.FolderApplierObjectRef) protocol.ObjectRef {
	return protocol.ObjectRef{APIVersion: r.APIVersion, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name}
}
