// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"

	"github.com/ConfigButler/gitops-reverser/internal/fieldmerge"
)

// How the lists and maps of a type merge is declared in its schema, which the cluster that holds the objects serves at
// /openapi/v3, one document per group and version. Every authenticated user may read it by default.
//
// Only the groups and versions somebody asked for are read, and only the declarations are kept: one document can be more
// than a MiB. Each refresh of the cluster's catalog, which a CRD change brings and which also runs on a timer, reads the
// index again, and the documents whose hash in it changed. The first edit of a group and version
// waits for its document, for a moment (declarationWait); a read that failed is tried again at the next refresh.

// openAPIServer is a discovery client that serves OpenAPI v3.
type openAPIServer interface {
	OpenAPIV3() openapi.Client
}

// mergeDeclarations is what one cluster declares.
type mergeDeclarations struct {
	mu   sync.Mutex
	docs map[schema.GroupVersion]*declaredTypes
}

// declaredTypes is what one document declares. url names the document with its hash, empty when it could not be read.
type declaredTypes struct {
	// read is closed once the first read of the document ended, and waited says somebody waited for it in vain.
	read   chan struct{}
	waited bool

	url   string
	kinds map[schema.GroupVersionKind]*fieldmerge.Declaration
}

// declarationWait is how long an edit waits for the first read of what its type declares. The branch worker asks from
// its event loop, so a slow cluster must not hold up its pushes. The read goes on, for the edits after this one.
const declarationWait = 5 * time.Second

// MergeDeclarations is how the lists and maps of a kind merge in the cluster clusterID names, as its schema declares it.
// Nil when that cannot be read: every list is then one field, which is said in the log.
func (m *Manager) MergeDeclarations(clusterID string, kind schema.GroupVersionKind) *fieldmerge.Declaration {
	cc := m.clusterContextByID(clusterID)
	if cc == nil {
		cc = m.cluster(clusterID)
	}
	return cc.declarations.of(
		kind,
		m.Log.WithName("merge-declarations").WithValues("clusterID", describeCluster(clusterID)),
		func() (openapi.Client, error) {
			ctx, cancel := context.WithTimeout(context.Background(), sourceClusterDialTimeout)
			defer cancel()
			disco, err := m.clusterDiscovery(ctx, clusterID)
			if err != nil {
				return nil, err
			}
			return openAPIOf(disco)
		},
	)
}

func openAPIOf(disco apiResourceDiscovery) (openapi.Client, error) {
	server, ok := disco.(openAPIServer)
	if !ok {
		return nil, errors.New("the discovery client serves no OpenAPI")
	}
	return server.OpenAPIV3(), nil
}

func (d *mergeDeclarations) of(
	kind schema.GroupVersionKind, log logr.Logger, client func() (openapi.Client, error),
) *fieldmerge.Declaration {
	gv := kind.GroupVersion()
	d.mu.Lock()
	doc, asked := d.docs[gv]
	if !asked {
		if d.docs == nil {
			d.docs = map[schema.GroupVersion]*declaredTypes{}
		}
		doc = &declaredTypes{read: make(chan struct{})}
		d.docs[gv] = doc
		go d.readInBackground(gv, doc, log, client)
	}
	wait := !doc.waited
	d.mu.Unlock()

	if wait {
		timer := time.NewTimer(declarationWait)
		defer timer.Stop()
		select {
		case <-doc.read:
		case <-timer.C:
			log.Info("The cluster is slow to say how the lists of a group and version merge; every list in an edit is "+
				"written as one field until it did", "groupVersion", gv.String())
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	doc.waited = true
	return doc.kinds[kind]
}

func (d *mergeDeclarations) readInBackground(
	gv schema.GroupVersion, doc *declaredTypes, log logr.Logger, client func() (openapi.Client, error),
) {
	defer close(doc.read)
	url, kinds, err := readFirst(client, gv)
	if err != nil {
		log.Info("Cannot read how the lists of a group and version merge; every list in an edit is written as one "+
			"field until it can be read", "groupVersion", gv.String(), "error", err.Error())
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// A refresh that ended meanwhile read a newer document.
	if doc.url == "" {
		doc.url, doc.kinds = url, kinds
	}
}

func readFirst(
	client func() (openapi.Client, error), gv schema.GroupVersion,
) (string, map[schema.GroupVersionKind]*fieldmerge.Declaration, error) {
	paths, err := readIndex(client)
	if err != nil {
		return "", nil, err
	}
	return readDeclared(paths, gv)
}

// refresh reads the documents that were asked for and changed since. One that cannot be read keeps what it said.
func (d *mergeDeclarations) refresh(log logr.Logger, client func() (openapi.Client, error)) {
	d.mu.Lock()
	known := make(map[schema.GroupVersion]string, len(d.docs))
	for gv, doc := range d.docs {
		known[gv] = doc.url
	}
	d.mu.Unlock()
	if len(known) == 0 {
		return
	}
	// Read without the lock: a branch worker may ask meanwhile, from its event loop.
	paths, err := readIndex(client)
	if err != nil {
		log.V(1).Info("Cannot read the OpenAPI index; keeping the declarations read before", "error", err.Error())
		return
	}
	for gv, url := range known {
		if path, served := paths[openAPIPath(gv)]; served && path.ServerRelativeURL() == url &&
			strings.Contains(url, "hash=") {
			continue
		}
		readURL, kinds, err := readDeclared(paths, gv)
		if err != nil {
			log.V(1).Info("Cannot read the OpenAPI document of a group and version; keeping what it declared",
				"groupVersion", gv.String(), "error", err.Error())
			continue
		}
		d.mu.Lock()
		d.docs[gv].url, d.docs[gv].kinds = readURL, kinds
		d.mu.Unlock()
	}
}

func readIndex(client func() (openapi.Client, error)) (map[string]openapi.GroupVersion, error) {
	c, err := client()
	if err != nil {
		return nil, err
	}
	paths, err := c.Paths()
	if err != nil {
		return nil, fmt.Errorf("read the OpenAPI index: %w", err)
	}
	return paths, nil
}

func readDeclared(
	paths map[string]openapi.GroupVersion, gv schema.GroupVersion,
) (string, map[schema.GroupVersionKind]*fieldmerge.Declaration, error) {
	path, served := paths[openAPIPath(gv)]
	if !served {
		return "", nil, fmt.Errorf("the cluster serves no OpenAPI document for %s", gv)
	}
	document, err := path.Schema("application/json")
	if err != nil {
		return "", nil, fmt.Errorf("read the OpenAPI document of %s: %w", gv, err)
	}
	kinds, err := fieldmerge.FromOpenAPI(document)
	if err != nil {
		return "", nil, fmt.Errorf("the OpenAPI document of %s: %w", gv, err)
	}
	return path.ServerRelativeURL(), kinds, nil
}

// openAPIPath is where the index lists a group and version.
func openAPIPath(gv schema.GroupVersion) string {
	if gv.Group == "" {
		return "api/" + gv.Version
	}
	return "apis/" + gv.Group + "/" + gv.Version
}
