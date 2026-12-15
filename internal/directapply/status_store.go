// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// StatusStore keeps an applier's State in its DirectApplier's status: the inventory, the operation
// and the stored plan. Save returns once the API server stored it, so a crash right after leaves
// exactly that state. The applier is the status's only writer; a conflict is a reconcile of its own
// that wrote the conditions meanwhile, and is retried on the object read again.
type StatusStore struct {
	Client client.Client
	Key    types.NamespacedName
}

// Load reads the state from the DirectApplier's status.
func (s StatusStore) Load(ctx context.Context) (State, error) {
	var da v1alpha3.DirectApplier
	if err := s.Client.Get(ctx, s.Key, &da); err != nil {
		return State{}, fmt.Errorf("read DirectApplier %s: %w", s.Key, err)
	}
	return stateOf(da.Status), nil
}

// Save writes the state to the DirectApplier's status, leaving its conditions as they are.
func (s StatusStore) Save(ctx context.Context, st State) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var da v1alpha3.DirectApplier
		if err := s.Client.Get(ctx, s.Key, &da); err != nil {
			return err
		}
		setState(&da.Status, st)
		return s.Client.Status().Update(ctx, &da)
	})
}

// stateOf is the State a DirectApplier's status holds.
func stateOf(status v1alpha3.DirectApplierStatus) State {
	st := State{}
	for _, e := range status.Inventory {
		st.Inventory = append(st.Inventory, InventoryEntry{
			APIVersion: e.APIVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name, UID: e.UID,
		})
	}
	if op := status.Operation; op != nil {
		st.Operation = &protocol.Operation{
			ID: op.ID, Commit: op.Commit, Mode: protocol.Mode(op.Mode), Phase: protocol.Phase(op.Phase),
			Reason: op.Reason,
		}
	}
	for _, p := range status.Plan {
		ref := protocol.ObjectRef{
			APIVersion: p.Object.APIVersion, Kind: p.Object.Kind, Namespace: p.Object.Namespace, Name: p.Object.Name,
		}
		st.Plan = append(st.Plan, protocol.Event{
			Event: protocol.EventPlan, Object: &ref, Action: protocol.Action(p.Action), Reason: p.Reason,
			ReadVersion: p.ReadVersion, Expect: p.Expect,
		})
	}
	return st
}

// setState writes st into a DirectApplier's status.
func setState(status *v1alpha3.DirectApplierStatus, st State) {
	status.Inventory = nil
	for _, e := range st.Inventory {
		status.Inventory = append(status.Inventory, v1alpha3.DirectApplierInventoryEntry{
			DirectApplierObjectRef: v1alpha3.DirectApplierObjectRef{
				APIVersion: e.APIVersion, Kind: e.Kind, Namespace: e.Namespace, Name: e.Name,
			},
			UID: e.UID,
		})
	}
	status.Operation = nil
	if op := st.Operation; op != nil {
		status.Operation = &v1alpha3.DirectApplierOperation{
			ID: op.ID, Commit: op.Commit, Mode: string(op.Mode), Phase: string(op.Phase), Reason: op.Reason,
		}
	}
	status.Plan = nil
	for _, ev := range st.Plan {
		if ev.Object == nil {
			continue
		}
		status.Plan = append(status.Plan, v1alpha3.DirectApplierPlanEntry{
			Object: v1alpha3.DirectApplierObjectRef{
				APIVersion: ev.Object.APIVersion, Kind: ev.Object.Kind,
				Namespace: ev.Object.Namespace, Name: ev.Object.Name,
			},
			Action: string(ev.Action), Reason: ev.Reason, ReadVersion: ev.ReadVersion, Expect: ev.Expect,
		})
	}
}
