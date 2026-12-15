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

// Strategy is how the applier sends a folder.
type Strategy string

const (
	// StrategyStaged applies as kustomize-controller does, with fluxcd/pkg/ssa: per object a read,
	// a dry run and, when the dry run shows drift, a write. Three requests for a changed object.
	StrategyStaged Strategy = "staged"
	// StrategyLean reads the metadata of each kind of each namespace with one list (a get when the
	// stage holds one object of it), and sends every object's write at the version read, with no dry
	// run: an apply that changes nothing makes no version, so skipping unchanged objects buys
	// nothing. One request per object, and one per kind and namespace. The plan events carry no
	// expected values, and the write events no changed paths; a write whose answer is lost is
	// dry-run after the fact for its expected values.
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
	if err := rec.refuseAny(stage); err != nil {
		return err
	}
	for _, obj := range stage {
		utils.RemoveCABundleFromCRD(obj)
		r.send(rec.leanPlan(obj))
	}
	// One store of the plan, before any write of the stage: the writes then run side by side.
	if err := r.storePlan(ctx); err != nil {
		return err
	}
	return r.writeAll(ctx, rec, stage)
}

// writeAll sends the stage's writes, cfg.Concurrency at once: within a stage no write waits for
// another. After the first failure no write is started, and those in flight are answered and
// reported. None is canceled: a canceled write is one whose answer is lost.
func (r *run) writeAll(ctx context.Context, rec *recorder, stage []*unstructured.Unstructured) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	slots := make(chan struct{}, r.cfg.Concurrency)
	for _, obj := range stage {
		slots <- struct{}{}
		mu.Lock()
		failed := first != nil
		mu.Unlock()
		if failed {
			<-slots
			break
		}
		wg.Add(1)
		go func() {
			defer func() {
				<-slots
				wg.Done()
			}()
			applied := obj.DeepCopy()
			opts := []client.PatchOption{client.FieldOwner(r.cfg.FieldManager), client.ForceOwnership}
			//nolint:staticcheck // the recorder reads answers from Patch, as ssa sends them
			if err := rec.Patch(ctx, applied, client.Apply, opts...); err != nil {
				mu.Lock()
				if first == nil {
					first = fmt.Errorf("%s apply failed: %w", refOf(obj), err)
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
		if err := r.Client.List(ctx, list, opts...); err != nil {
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
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(obj), m)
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
