// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// applyStaged applies objects in ssa's order and stages: Namespaces, CRDs and ClusterRoles first and
// waited for, then classes, then the rest.
//
// Each stage reads the metadata of each kind of each namespace with one list (a get when the stage
// holds one object of it), sends a dry run of every object, and then every object's write at the version
// read. That is two requests per object, and one per kind and namespace. As in ssa.ApplyAll, one object the
// API server refuses keeps the whole stage from being written, and not the stages before it: an object
// whose CustomResourceDefinition is in the same folder can only be checked once that is applied.
func (r *run) applyStaged(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) error {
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
	rm := ssa.NewResourceManager(r.client, r.poller, ssa.Owner{Field: rec.manager, Group: "configbutler.ai"})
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
			// Nothing was written to an object left as it is, so there is nothing to wait for.
			written := slices.DeleteFunc(slices.Clone(stage.objects), rec.leavesAlone)
			if len(written) == 0 {
				continue
			}
			set := object.UnstructuredSetToObjMetadataSet(written)
			if err := rm.WaitForSetWithContext(ctx, set, ssa.WaitOptions{
				Interval: waitInterval, Timeout: r.cfg.WaitTimeout,
			}); err != nil {
				return failed(protocol.CauseTimedOut, err)
			}
		}
	}
	return nil
}

func (r *run) applyStage(ctx context.Context, rec *recorder, stage []*unstructured.Unstructured) error {
	if err := rec.listFor(ctx, stage); err != nil {
		return err
	}
	if err := rec.refuseAny(stage); err != nil {
		return err
	}
	err := each(stage, r.cfg.Concurrency, func(obj *unstructured.Unstructured) error {
		if err := rec.dryRun(ctx, obj); err != nil {
			return fmt.Errorf("%s dry run failed: %w", refOf(obj), err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	managers := takenManagers(r.cfg.OverrideManagers)
	return each(stage, r.cfg.Concurrency, func(obj *unstructured.Unstructured) error {
		err := rec.takeFields(ctx, obj, managers)
		if err == nil {
			err = rec.write(ctx, obj)
		}
		if err != nil {
			return fmt.Errorf("%s apply failed: %w", refOf(obj), err)
		}
		return nil
	})
}

// each calls do for every item, atOnce at a time: within a stage no request waits for another. After the
// first failure no call is started, and those in flight end and are recorded. None is canceled: a
// canceled write is one whose answer is lost.
func each[T any](items []T, atOnce int, do func(T) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	slots := make(chan struct{}, atOnce)
	for _, item := range items {
		slots <- struct{}{}
		mu.Lock()
		stop := first != nil
		mu.Unlock()
		if stop {
			<-slots
			break
		}
		wg.Add(1)
		go func() {
			defer func() {
				<-slots
				wg.Done()
			}()
			if err := do(item); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return first
}

// listFor reads the metadata of every object of the stage, and remembers the version of each: the
// version its write is sent at. A kind and namespace the stage holds one object of is read with a
// get of that object; any other with one list of the metadata of every object there. Metadata is
// all a write needs (version, uid, deletion), and a whole list would carry every object of the kind:
// every CustomResourceDefinition of the cluster to apply one. An object the read does not find is
// absent.
func (r *recorder) listFor(ctx context.Context, stage []*unstructured.Unstructured) error {
	type scope struct {
		gvk       schema.GroupVersionKind
		namespace string
	}
	scopes := map[scope][]*unstructured.Unstructured{}
	wanted := map[objectKey]bool{}
	for _, obj := range stage {
		sc := scope{obj.GroupVersionKind(), obj.GetNamespace()}
		scopes[sc] = append(scopes[sc], obj)
		wanted[keyOf(obj)] = true
		r.see(keyOf(obj), objectState{})
	}
	for sc, objects := range scopes {
		if len(objects) == 1 {
			if err := r.read(ctx, objects[0]); err != nil {
				return err
			}
			continue
		}
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(sc.gvk.GroupVersion().WithKind(sc.gvk.Kind + "List"))
		var opts []client.ListOption
		if sc.namespace != "" {
			opts = append(opts, client.InNamespace(sc.namespace))
		}
		if err := r.client.List(ctx, list, opts...); err != nil {
			return fmt.Errorf("list %s in %q: %w", sc.gvk.Kind, sc.namespace, err)
		}
		for i := range list.Items {
			item := &list.Items[i]
			// kustomize puts spec.targetNamespace on a custom resource it does not know to be cluster-scoped.
			// The API server leaves it out.
			namespace := cmp.Or(item.Namespace, sc.namespace)
			key := objectKey{group: sc.gvk.Group, kind: sc.gvk.Kind, namespace: namespace, name: item.Name}
			if wanted[key] {
				r.see(key, stateOfObject(item))
			}
		}
	}
	return nil
}
