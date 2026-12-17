// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
)

// servedOpenAPI is an API server's /openapi/v3: the documents by path, each at a URL that names its version.
type servedOpenAPI struct {
	documents map[string]string
	version   string
	err       error
	// indexes and reads count the requests for the index and for each document.
	indexes int
	reads   map[string]int
}

func (s *servedOpenAPI) Paths() (map[string]openapi.GroupVersion, error) {
	s.indexes++
	if s.err != nil {
		return nil, s.err
	}
	paths := map[string]openapi.GroupVersion{}
	for path := range s.documents {
		paths[path] = servedDocument{server: s, path: path}
	}
	return paths, nil
}

func (s *servedOpenAPI) client() (openapi.Client, error) { return s, nil }

type servedDocument struct {
	server *servedOpenAPI
	path   string
}

func (d servedDocument) Schema(string) ([]byte, error) {
	if d.server.reads == nil {
		d.server.reads = map[string]int{}
	}
	d.server.reads[d.path]++
	return []byte(d.server.documents[d.path]), nil
}

func (d servedDocument) ServerRelativeURL() string {
	return "/openapi/v3/" + d.path + "?hash=" + d.server.version
}

// orderDocument is the OpenAPI document of a CRD whose lines are keyed by key.
func orderDocument(key string) string {
	return `{"openapi":"3.0.0","components":{"schemas":{"o":{"type":"object",
		"x-kubernetes-group-version-kind":[{"group":"shop.example.com","version":"v1","kind":"Order"}],
		"properties":{"lines":{"type":"array","x-kubernetes-list-type":"map","x-kubernetes-list-map-keys":["` + key + `"],
			"items":{"type":"object","properties":{"` + key + `":{"type":"string"}}}}}}}}}`
}

func TestMergeDeclarations_AreReadOnceAndAgainWhenTheSchemaChanges(t *testing.T) {
	const path = "apis/shop.example.com/v1"
	order := schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}
	server := &servedOpenAPI{version: "1", documents: map[string]string{path: orderDocument("sku"), "api/v1": "{}"}}
	var d mergeDeclarations
	keys := func() []fieldmerge.Key {
		declared := d.of(order, logr.Discard(), server.client)
		require.NotNil(t, declared)
		return declared.Fields["lines"].Keys
	}

	d.refresh(logr.Discard(), server.client)
	assert.Zero(t, server.indexes, "nobody asked for anything yet")

	assert.Equal(t, []fieldmerge.Key{{Name: "sku"}}, keys())
	keys()
	d.refresh(logr.Discard(), server.client)
	assert.Equal(t, map[string]int{path: 1}, server.reads, "one document, read once while its hash is the same")

	server.version, server.documents[path] = "2", orderDocument("id")
	assert.Equal(t, []fieldmerge.Key{{Name: "sku"}}, keys(), "an edit does not wait for the cluster")
	d.refresh(logr.Discard(), server.client)
	assert.Equal(t, []fieldmerge.Key{{Name: "id"}}, keys())

	server.version, server.err = "3", errors.New("unreachable")
	d.refresh(logr.Discard(), server.client)
	assert.Equal(t, []fieldmerge.Key{{Name: "id"}}, keys(), "what was read is kept while the cluster cannot be read")
}

func TestMergeDeclarations_ThatCannotBeReadAreTriedAgainAtTheNextRefresh(t *testing.T) {
	order := schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}
	server := &servedOpenAPI{err: errors.New("unreachable"), version: "1", documents: map[string]string{}}
	var d mergeDeclarations
	assert.Nil(t, d.of(order, logr.Discard(), server.client))
	assert.Nil(t, d.of(order, logr.Discard(), server.client))
	assert.Equal(t, 1, server.indexes, "the worker does not wait for the cluster at every edit")

	server.err = nil
	d.refresh(logr.Discard(), server.client)
	assert.Nil(t, d.of(order, logr.Discard(), server.client), "the CRD is not served yet")
	server.documents["apis/shop.example.com/v1"] = orderDocument("sku")
	d.refresh(logr.Discard(), server.client)
	assert.NotNil(t, d.of(order, logr.Discard(), server.client))
}

// The branch worker asks from its event loop, so it waits for a slow cluster once, and not for long. The read goes on.
func TestMergeDeclarations_ASlowClusterHoldsUpOneEditForAMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}
		server := &servedOpenAPI{
			version:   "1",
			documents: map[string]string{"apis/shop.example.com/v1": orderDocument("sku")},
		}
		slow := func() (openapi.Client, error) {
			time.Sleep(time.Minute)
			return server, nil
		}
		var d mergeDeclarations
		ask := func() (*fieldmerge.Declaration, time.Duration) {
			start := time.Now()
			return d.of(order, logr.Discard(), slow), time.Since(start)
		}
		declared, took := ask()
		assert.Nil(t, declared)
		assert.Equal(t, declarationWait, took)
		declared, took = ask()
		assert.Nil(t, declared)
		assert.Zero(t, took, "the next edit does not wait again")

		time.Sleep(time.Minute)
		synctest.Wait()
		declared, _ = ask()
		assert.NotNil(t, declared, "what was read meanwhile")
		assert.Equal(t, 1, server.indexes)
	})
}

// A CRD changes while the first read of it is slow: a refresh reads the new schema, and the old one that comes in after
// it is dropped.
func TestMergeDeclarations_AFirstReadThatComesInLateDoesNotReplaceANewerOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "apis/shop.example.com/v1"
		order := schema.GroupVersionKind{Group: "shop.example.com", Version: "v1", Kind: "Order"}
		old := &servedOpenAPI{version: "1", documents: map[string]string{path: orderDocument("sku")}}
		slow := func() (openapi.Client, error) {
			time.Sleep(time.Minute)
			return old, nil
		}
		var d mergeDeclarations
		assert.Nil(t, d.of(order, logr.Discard(), slow))
		changed := &servedOpenAPI{version: "2", documents: map[string]string{path: orderDocument("id")}}
		d.refresh(logr.Discard(), changed.client)

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, []fieldmerge.Key{{Name: "id"}}, d.of(order, logr.Discard(), slow).Fields["lines"].Keys)
	})
}
