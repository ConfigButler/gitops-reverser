// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"fmt"
	"sort"

	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// Strategy is how the applier sends a folder.
type Strategy string

const (
	// StrategyStaged applies as kustomize-controller does, with fluxcd/pkg/ssa: per object a read,
	// a dry run and, when the dry run shows drift, a write. Three requests for a changed object.
	StrategyStaged Strategy = "staged"
	// StrategyLean reads each kind of each namespace with one list, and sends every object's write
	// at the version listed, with no dry run: an apply that changes nothing makes no version, so
	// skipping unchanged objects buys nothing. One request per object, and one per kind and
	// namespace. The plan events carry no expected values; a write whose answer is lost is dry-run
	// after the fact for them.
	StrategyLean Strategy = "lean"
)

// applyLean applies objects in ssa's order and stages: Namespaces, CRDs and ClusterRoles first and
// waited for, then classes, then the rest.
func (r *run) applyLean(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) error {
	sort.Sort(ssa.SortableUnstructureds(objects))
	var defs, classes, rest []*unstructured.Unstructured
	for _, o := range objects {
		switch {
		case utils.IsClusterDefinition(o):
			defs = append(defs, o)
		case utils.IsClassDefinition(o):
			classes = append(classes, o)
		default:
			rest = append(rest, o)
		}
	}
	rm := ssa.NewResourceManager(r.client, r.poller, ssa.Owner{Field: r.cfg.FieldManager, Group: "configbutler.ai"})
	for _, stage := range []struct {
		objects []*unstructured.Unstructured
		wait    bool
	}{{defs, true}, {classes, true}, {rest, false}} {
		if len(stage.objects) == 0 {
			continue
		}
		if err := r.applyStage(ctx, rec, stage.objects); err != nil {
			return err
		}
		if stage.wait {
			set := object.UnstructuredSetToObjMetadataSet(stage.objects)
			if err := rm.WaitForSetWithContext(ctx, set, ssa.WaitOptions{
				Interval: waitInterval, Timeout: r.cfg.WaitTimeout,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *run) applyStage(ctx context.Context, rec *recorder, stage []*unstructured.Unstructured) error {
	if err := rec.listFor(ctx, stage); err != nil {
		return err
	}
	for _, obj := range stage {
		utils.RemoveCABundleFromCRD(obj)
		r.send(rec.leanPlan(obj))
	}
	for _, obj := range stage {
		applied := obj.DeepCopy()
		opts := []client.PatchOption{client.FieldOwner(r.cfg.FieldManager), client.ForceOwnership}
		//nolint:staticcheck // the recorder reads answers from Patch, as ssa sends them
		if err := rec.Patch(ctx, applied, client.Apply, opts...); err != nil {
			return fmt.Errorf("%s apply failed: %w", refOf(obj), err)
		}
	}
	return nil
}

// listFor reads every object of the stage with one list per kind and namespace, and remembers the
// version of each: the version its write is sent at. An object the list does not hold is absent.
func (r *recorder) listFor(ctx context.Context, stage []*unstructured.Unstructured) error {
	type scope struct {
		gvk       schema.GroupVersionKind
		namespace string
	}
	scopes := map[scope]bool{}
	for _, obj := range stage {
		scopes[scope{obj.GroupVersionKind(), obj.GetNamespace()}] = true
		s := r.state(keyOf(obj))
		r.mu.Lock()
		s.readVersion, s.uid, s.live = "", "", nil
		r.mu.Unlock()
	}
	for sc := range scopes {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(sc.gvk.GroupVersion().WithKind(sc.gvk.Kind + "List"))
		var opts []client.ListOption
		if sc.namespace != "" {
			opts = append(opts, client.InNamespace(sc.namespace))
		}
		if err := r.Client.List(ctx, list, opts...); err != nil {
			return fmt.Errorf("list %s in %q: %w", sc.gvk.Kind, sc.namespace, err)
		}
		for i := range list.Items {
			item := &list.Items[i]
			item.SetGroupVersionKind(sc.gvk)
			s := r.state(keyOf(item))
			r.mu.Lock()
			s.readVersion, s.uid, s.live = item.GetResourceVersion(), string(item.GetUID()), item
			r.mu.Unlock()
		}
	}
	return nil
}

// leanPlan is the plan event of an object about to be applied without a dry run: what the list read,
// and no expected values.
func (r *recorder) leanPlan(obj *unstructured.Unstructured) protocol.Event {
	s := r.state(keyOf(obj))
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := protocol.Event{
		Event: protocol.EventPlan, Object: refOf(obj), UID: s.uid, ReadVersion: s.readVersion,
		Action: protocol.ActionApply,
	}
	if s.readVersion == "" {
		ev.Action = protocol.ActionCreate
	}
	return ev
}
