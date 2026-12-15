// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
// holds one object of it), and sends every object's write at the version read, with no dry run: an
// apply that changes nothing makes no version, so skipping unchanged objects buys nothing. That is one
// request per object, and one per kind and namespace. So the plan events carry no expected values, and
// a write whose answer is lost is dry-run after the fact for them.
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
			set := object.UnstructuredSetToObjMetadataSet(stage.objects)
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
	if err := r.takeFields(ctx, rec, stage); err != nil {
		return err
	}
	for _, obj := range stage {
		r.send(rec.planApply(obj))
	}
	// One store of the plan, before any write of the stage: the writes then run side by side.
	if err := r.storePlan(ctx); err != nil {
		return err
	}
	return each(stage, r.cfg.Concurrency, func(obj *unstructured.Unstructured) error {
		if err := rec.write(ctx, obj); err != nil {
			return fmt.Errorf("%s apply failed: %w", refOf(obj), err)
		}
		return nil
	})
}

// each calls do for every item, atOnce at a time: within a stage no request waits for another. After the
// first failure no call is started, and those in flight end and are reported. None is canceled: a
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
	for _, obj := range stage {
		sc := scope{obj.GroupVersionKind(), obj.GetNamespace()}
		scopes[sc] = append(scopes[sc], obj)
		s := r.state(keyOf(obj))
		r.mu.Lock()
		s.absent()
		r.mu.Unlock()
	}
	for sc, objects := range scopes {
		if len(objects) == 1 {
			if err := r.readMetadata(ctx, objects[0]); err != nil {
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
			s := r.state(objectKey{group: sc.gvk.Group, kind: sc.gvk.Kind, namespace: item.Namespace, name: item.Name})
			r.mu.Lock()
			s.seeMetadata(item)
			r.mu.Unlock()
		}
	}
	return nil
}

// readMetadata reads one object's metadata.
func (r *recorder) readMetadata(ctx context.Context, obj *unstructured.Unstructured) error {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(obj.GroupVersionKind())
	err := r.client.Get(ctx, client.ObjectKeyFromObject(obj), m)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("read %s: %w", refOf(obj), err)
	}
	s := r.state(keyOf(obj))
	r.mu.Lock()
	s.seeMetadata(m)
	r.mu.Unlock()
	return nil
}

// planApply is the plan event of an object about to be applied.
func (r *recorder) planApply(obj *unstructured.Unstructured) protocol.Event {
	s := r.state(keyOf(obj))
	r.mu.Lock()
	defer r.mu.Unlock()
	return planned(obj, s)
}

// planned is the plan event of a write of obj sent as s was last read. Call with the recorder's lock held.
func planned(obj *unstructured.Unstructured, s *objectState) protocol.Event {
	ev := protocol.Event{
		Event: protocol.EventPlan, Object: refOf(obj), UID: s.uid, ReadVersion: s.readVersion,
		Action: protocol.ActionApply,
	}
	if s.readVersion == "" {
		ev.Action = protocol.ActionCreate
	}
	return ev
}
