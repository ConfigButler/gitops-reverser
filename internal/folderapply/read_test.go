// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// The read of a stage, measured: what reading a stage costs in requests and in the bytes the API server
// sends back. A whole list carries every object of the kind in the namespace (for a cluster-scoped
// kind, in the cluster); a metadata list carries each one's metadata; a get carries one object.

// readCost counts the reads a client sends and the bytes of their answers.
type readCost struct {
	mu       sync.Mutex
	requests int
	bytes    int64
}

func (c *readCost) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("%d requests, %d bytes", c.requests, c.bytes)
}

func (c *readCost) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		if err != nil || req.Method != http.MethodGet {
			return resp, err
		}
		c.mu.Lock()
		c.requests++
		c.mu.Unlock()
		resp.Body = &countingBody{ReadCloser: resp.Body, cost: c}
		return resp, nil
	})
}

type countingBody struct {
	io.ReadCloser

	cost *readCost
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.cost.mu.Lock()
	b.cost.bytes += int64(n)
	b.cost.mu.Unlock()
	return n, err
}

// countingClient is a client of the shared control plane whose reads are counted.
func countingClient(t *testing.T) (client.Client, *readCost) {
	t.Helper()
	cost := &readCost{}
	cfg := rest.CopyConfig(shared.config)
	cfg.WrapTransport = cost.wrap
	hc, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	require.NoError(t, err)
	c, err := client.New(cfg, client.Options{HTTPClient: hc, Mapper: mapper})
	require.NoError(t, err)
	// Discovery is the mapper's, once per client: not part of a read.
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"},
		{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"},
	} {
		_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		require.NoError(t, err)
	}
	*cost = readCost{}
	return c, cost
}

// stageReadCosts measures three ways of reading a stage: the read as built, a metadata list of
// every kind and namespace, and the whole list.
func stageReadCosts(t *testing.T, stage []*unstructured.Unstructured) (*readCost, *readCost, *readCost) {
	t.Helper()
	ctx := context.Background()
	c, built := countingClient(t)
	rec := newRecorder(c, fieldManagerOf("test/web"), func(protocol.Write) {})
	require.NoError(t, rec.listFor(ctx, stage))
	for _, obj := range stage {
		require.NotEmpty(t, rec.state(keyOf(obj)).version, "%s is read", refOf(obj))
	}

	type scope struct {
		gvk schema.GroupVersionKind
		ns  string
	}
	scopes := map[scope]bool{}
	for _, obj := range stage {
		scopes[scope{obj.GroupVersionKind(), obj.GetNamespace()}] = true
	}
	c, metadataList := countingClient(t)
	c2, wholeList := countingClient(t)
	for sc := range scopes {
		listKind := sc.gvk.GroupVersion().WithKind(sc.gvk.Kind + "List")
		meta := &metav1.PartialObjectMetadataList{}
		meta.SetGroupVersionKind(listKind)
		require.NoError(t, c.List(ctx, meta, client.InNamespace(sc.ns)))
		whole := &unstructured.UnstructuredList{}
		whole.SetGroupVersionKind(listKind)
		require.NoError(t, c2.List(ctx, whole, client.InNamespace(sc.ns)))
	}
	return built, metadataList, wholeList
}

// crd is a CustomResourceDefinition of kind in group, with a schema of fields properties: a CRD's
// schema is most of its size.
func crd(group, kind string, fields int) *unstructured.Unstructured {
	props := map[string]any{}
	for i := range fields {
		props[fmt.Sprintf("setting%03d", i)] = map[string]any{
			"type":        "string",
			"description": strings.Repeat("A setting of the test kind, as an operator documents one. ", 2),
		}
	}
	plural := strings.ToLower(kind) + "s"
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": plural + "." + group},
		"spec": map[string]any{
			"group": group, "scope": "Namespaced",
			"names": map[string]any{"kind": kind, "plural": plural, "singular": strings.ToLower(kind)},
			"versions": []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"spec": map[string]any{"type": "object", "properties": props},
					},
				}},
			}},
		},
	}}
}

// One CRD applied in a cluster that holds many: the whole list carries every CRD of the cluster,
// the metadata list every CRD's metadata (its managedFields included), and the get one CRD.
func TestStageRead_OneCRDInAClusterThatHoldsManyReadsThatCRDAlone(t *testing.T) {
	group := fmt.Sprintf("many%d.folderapply.test", namespaces.Add(1))
	for i := range 40 {
		other := crd(group, fmt.Sprintf("Other%02d", i), 60)
		applyAs(t, other, "someone-else")
	}
	applied := crd("one."+group, "Applied", 60)
	applyAs(t, applied.DeepCopy(), fieldManagerOf("test/web"))

	built, metadataList, wholeList := stageReadCosts(t, []*unstructured.Unstructured{applied})
	t.Logf("one CRD among %d+ in the cluster:", 41)
	t.Logf("  stage read (a get):  %s", built)
	t.Logf("  metadata list:      %s", metadataList)
	t.Logf("  whole list:         %s", wholeList)
	require.Equal(t, 1, built.requests)
	require.Less(t, built.bytes*20, wholeList.bytes, "the get reads a twentieth of the whole list at most")
	require.Less(t, built.bytes, metadataList.bytes)
}

// A folder of ConfigMaps in a namespace that also holds large ones the folder does not: the whole
// list carries their data, the metadata list does not.
func TestStageRead_AFolderBesideLargeObjectsReadsTheirMetadataOnly(t *testing.T) {
	ns := shared.namespace(t, "s-read-beside")
	for i := range 20 {
		big := configMap(ns, fmt.Sprintf("release-record-%02d", i), map[string]any{
			"release": strings.Repeat("r", 32<<10),
		})
		applyAs(t, big, "helm")
	}
	objects, err := buildFolder(context.Background(), toBytes(sizedFolder(ns, 75, 64)), "apps/web", "", nil)
	require.NoError(t, err)
	for _, obj := range objects {
		applyAs(t, obj.DeepCopy(), fieldManagerOf("test/web"))
	}

	built, metadataList, wholeList := stageReadCosts(t, objects)
	t.Logf("75 ConfigMaps beside 20 of 32 KB:")
	t.Logf("  stage read (a metadata list): %s", built)
	t.Logf("  whole list:                  %s", wholeList)
	require.Equal(t, 1, built.requests)
	require.Equal(t, metadataList.bytes, built.bytes)
	require.Less(t, built.bytes*10, wholeList.bytes, "the metadata list reads a tenth of the whole list at most")
}

// applyAs applies obj to the shared control plane as manager, forcing ownership.
func applyAs(t *testing.T, obj *unstructured.Unstructured, manager string) {
	t.Helper()
	//nolint:staticcheck // the fixture applies through Patch, as ssa does
	require.NoError(t, shared.client.Patch(context.Background(), obj, client.Apply,
		client.FieldOwner(manager), client.ForceOwnership))
}

func toBytes(files map[string]string) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for p, content := range files {
		out[p] = []byte(content)
	}
	return out
}
