// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// declarations is how the lists and maps of each type merge in the cluster that is applied to, as it serves that at
// /openapi/v3. A run reads the document of a group and version when it first merges an object of it, so a type whose CRD
// the run itself just wrote is read after that.
type declarations struct {
	openAPI openapi.Client

	mu    sync.Mutex
	kinds map[schema.GroupVersion]map[schema.GroupVersionKind]*fieldmerge.Declaration
}

// openAPIOf reads the schema with the identity of cfg.
func openAPIOf(cfg *rest.Config) (openapi.Client, error) {
	c, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return c.OpenAPIV3(), nil
}

// of is how an object merges. It is nil, so that every list is one value, for a type the cluster declares nothing of. A
// cluster that gives no answer is an error: merged without its schema, a push to a list would lose to any edit of it.
func (d *declarations) of(ctx context.Context, obj *unstructured.Unstructured) (*fieldmerge.Declaration, error) {
	gvk := obj.GroupVersionKind()
	gv := gvk.GroupVersion()
	d.mu.Lock()
	defer d.mu.Unlock()
	if kinds, read := d.kinds[gv]; read {
		return kinds[gvk], nil
	}
	kinds, err := d.read(ctx, gv)
	switch {
	case apierrors.IsNotFound(err), apierrors.IsForbidden(err):
		ctrl.Log.WithName("folder-apply").Info("the cluster does not say how the lists of a group and version merge: "+
			"each is merged as one value", "groupVersion", gv.String(), "error", err.Error())
	case err != nil:
		return nil, failed(protocol.CauseNoAnswer, fmt.Errorf("read how the lists of %s merge: %w", gv, err))
	}
	if d.kinds == nil {
		d.kinds = map[schema.GroupVersion]map[schema.GroupVersionKind]*fieldmerge.Declaration{}
	}
	d.kinds[gv] = kinds
	return kinds[gvk], nil
}

func (d *declarations) read(ctx context.Context, gv schema.GroupVersion) (
	map[schema.GroupVersionKind]*fieldmerge.Declaration, error) {
	notServed := apierrors.NewNotFound(schema.GroupResource{Resource: "openapi"}, gv.String())
	if d.openAPI == nil {
		return nil, notServed
	}
	paths, err := openapi.ToClientWithContext(d.openAPI).PathsWithContext(ctx)
	if err != nil {
		return nil, err
	}
	at := "apis/" + gv.String()
	if gv.Group == "" {
		at = "api/" + gv.Version
	}
	path, served := paths[at]
	if !served {
		return nil, notServed
	}
	document, err := path.SchemaWithContext(ctx, "application/json")
	if err != nil {
		return nil, err
	}
	// One document is more than a MiB, and takes many times that while it is parsed.
	buildMu.Lock()
	defer buildMu.Unlock()
	return fieldmerge.FromOpenAPI(document)
}
