// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/fluxcd/pkg/ssa"
	"github.com/fluxcd/pkg/ssa/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// applyStaged applies objects in ssa's order and stages: Namespaces, CRDs and ClusterRoles first and
// waited for, then classes, then the rest.
//
// Each stage reads the objects of each kind and namespace with one list (a get when the stage holds one object of
// it), sends a dry run of every object, and then writes those the dry run says would change (drifted), each at the
// version read. That is one request per object, one more for each that changes, and one per page of a kind and
// namespace. As in ssa.ApplyAll, one object the API server refuses keeps the whole stage from being written, and not
// the stages before it: an object whose CustomResourceDefinition is in the same folder can only be checked once that
// is applied.
//
// A request that says what its push changed has that merged into each object, so an edit stays (push). With one that
// does not, an edit made after the dry run to an object the commit does not change stays, since no write follows. One to
// an object it does change, or whose fields are taken over, can be overwritten: the write is sent again at the edit's
// version.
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
			if err := r.timed(stepWait, func() error {
				return rm.WaitForSetWithContext(ctx, set, ssa.WaitOptions{
					Interval: waitInterval, Timeout: r.cfg.WaitTimeout,
				})
			}); err != nil {
				return failed(protocol.CauseTimedOut, err)
			}
		}
	}
	return nil
}

func (r *run) applyStage(ctx context.Context, rec *recorder, stage []*unstructured.Unstructured) error {
	if err := r.timed(stepRead, func() error { return rec.listFor(ctx, stage) }); err != nil {
		return err
	}
	if err := rec.refuseAny(stage); err != nil {
		return err
	}
	todo := make([]*pending, len(stage))
	for i, obj := range stage {
		todo[i] = &pending{obj: obj}
	}
	var refused refusals
	err := r.timed(stepDryRun, func() error {
		return each(todo, r.cfg.Concurrency, func(p *pending) error {
			var err error
			if p.changes, err = rec.dryRun(ctx, p.obj); err == nil {
				return nil
			}
			rec.refusedPush(ctx, p.obj, err)
			failed := fmt.Errorf("%s dry run failed: %w", refOf(p.obj), err)
			if refusesContent(err) {
				refused.add(failed) // the others are asked about all the same: whoever corrects this sees all of it
				return nil
			}
			return failed
		})
	})
	if err = errors.Join(refused.err(), err); err != nil {
		return err
	}
	managers := takenManagers(r.cfg.OverrideManagers)
	return r.timed(stepWrite, func() error {
		return each(todo, r.cfg.Concurrency, func(p *pending) error {
			err := rec.applyPending(ctx, p, managers)
			rec.count(p.obj, err)
			if err != nil {
				rec.refusedPush(ctx, p.obj, err)
				return fmt.Errorf("%s apply failed: %w", refOf(p.obj), err)
			}
			rec.settled(p.obj)
			return nil
		})
	})
}

// refusals are the objects of a stage that the API server refused, in the order of their names.
type refusals struct {
	mu   sync.Mutex
	errs []error
}

func (r *refusals) add(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

func (r *refusals) err() error {
	slices.SortFunc(r.errs, func(a, b error) int { return cmp.Compare(a.Error(), b.Error()) })
	return errors.Join(r.errs...)
}

// pending is an object of a stage, and whether its dry run says a write would change it.
type pending struct {
	obj     *unstructured.Unstructured
	changes bool
}

// applyPending takes over the fields other managers hold, and writes the object when that changed anything or the dry
// run says the write would.
func (r *recorder) applyPending(ctx context.Context, p *pending, managers []ssa.FieldManager) error {
	took := false
	// What a push removed of an object that is merged is known from the push, and not from who holds the field.
	if r.push.changeTo(keyOf(p.obj)) == nil {
		var err error
		if took, err = r.takeFields(ctx, p.obj, managers); err != nil {
			return err
		}
	}
	if took || p.changes {
		if err := r.write(ctx, p.obj); err != nil {
			return err
		}
	}
	if err := r.agree(ctx, p.obj); err != nil {
		return err
	}
	// Also after a write: an edit since the dry run can have left nothing to write.
	r.keep(p.obj)
	return nil
}

// count counts what was done with an object, whose writes ended with err: also one that failed after the first of them
// made a version. One that is left alone is not counted.
func (r *recorder) count(u *unstructured.Unstructured, err error) {
	if made := r.state(keyOf(u)).made; made != "" {
		r.did(made)
	} else if err == nil && !r.leavesAlone(u) {
		r.did(actionUnchanged)
	}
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

// listPage is how many objects one request of a list asks for, so that a namespace full of large objects is not held
// in memory at once.
const listPage = 100

// scope is what one list reads: the objects of one kind in one namespace, "" for a cluster-scoped kind.
type scope struct {
	gvk       schema.GroupVersionKind
	namespace string
}

// listFor reads every object of the stage: the version its write is sent at, who holds its fields, and what its dry
// run is compared with. A kind and namespace the stage holds one object of is read with a get of that object, so that
// applying one CustomResourceDefinition does not read every one of the cluster; any other with one list. An object
// the read does not find is absent.
func (r *recorder) listFor(ctx context.Context, stage []*unstructured.Unstructured) error {
	scopes := map[scope][]*unstructured.Unstructured{}
	wanted := map[objectKey]bool{}
	for _, obj := range stage {
		sc := scope{obj.GroupVersionKind(), obj.GetNamespace()}
		scopes[sc] = append(scopes[sc], obj)
		wanted[keyOf(obj)] = true
		r.see(keyOf(obj), objectState{})
	}
	for sc, objects := range scopes {
		var err error
		if len(objects) == 1 {
			err = r.read(ctx, objects[0])
		} else {
			err = r.list(ctx, sc, wanted)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// list reads the objects of sc page by page, and keeps those in wanted.
func (r *recorder) list(ctx context.Context, sc scope, wanted map[objectKey]bool) error {
	next := ""
	for {
		page := &unstructured.UnstructuredList{}
		page.SetGroupVersionKind(sc.gvk.GroupVersion().WithKind(sc.gvk.Kind + "List"))
		if err := r.client.List(ctx, page, client.InNamespace(sc.namespace), client.Limit(listPage),
			client.Continue(next)); err != nil {
			return fmt.Errorf("list %s in %q: %w", sc.gvk.Kind, sc.namespace, err)
		}
		for i := range page.Items {
			item := &page.Items[i]
			// kustomize puts spec.targetNamespace on a custom resource it does not know to be cluster-scoped.
			// The API server leaves it out.
			namespace := cmp.Or(item.GetNamespace(), sc.namespace)
			key := objectKey{group: sc.gvk.Group, kind: sc.gvk.Kind, namespace: namespace, name: item.GetName()}
			if !wanted[key] {
				continue
			}
			s, err := stateOfRead(item)
			if err != nil {
				return err
			}
			r.see(key, s)
		}
		if next = page.GetContinue(); next == "" {
			return nil
		}
	}
}
