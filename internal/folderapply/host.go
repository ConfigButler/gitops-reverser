// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Caller is who a request came from, as the authenticator found it.
type Caller struct {
	Username string
	UID      string
	Groups   []string
	Extra    map[string][]string
}

// Authorizer decides who may call a FolderApplier: Authenticate finds the caller of a request, and
// Allowed whether that caller may make the call verb on the FolderApplier key names.
type Authorizer interface {
	Authenticate(r *http.Request) (Caller, bool)
	Allowed(ctx context.Context, caller Caller, key types.NamespacedName, verb Verb) bool
}

// Host serves the protocol of every FolderApplier the applier process reconciles, each under
// {protocol.PathPrefix}{namespace}/{name}. It authenticates a caller before it reads anything of the request,
// and every refusal, an unknown FolderApplier and an unauthenticated caller included, answers 404, as
// an unknown path does.
type Host struct {
	// Authorizer, when set, decides who may call. Nil lets anyone call: for tests only.
	Authorizer Authorizer
	// Concurrent is how many runs go at once, whatever FolderAppliers they are of: a request beyond it is
	// answered 429. Defaults to DefaultConcurrent.
	Concurrent int

	mu      sync.RWMutex
	servers map[types.NamespacedName]*Server
	// turns are the locks that let one run of a FolderApplier go at a time, by its name: one deleted and
	// created again waits for the run of the one before.
	turns map[types.NamespacedName]*sync.Mutex
	// going counts the runs that hold a place.
	going int
}

// callerKey carries the authenticated caller of a request in its context.
type callerKey struct{}

// Applier is the applier served for key, or nil.
func (h *Host) Applier(key types.NamespacedName) *Applier {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if s := h.servers[key]; s != nil {
		return s.applier.Load()
	}
	return nil
}

// Serve serves a for key from now on.
func (h *Host) Serve(key types.NamespacedName, a *Applier) {
	s := NewServer(a)
	s.Authorize = func(r *http.Request, verb Verb) bool { return h.allowed(r, key, verb) }
	s.Place = h.place
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.servers == nil {
		h.servers = map[types.NamespacedName]*Server{}
	}
	h.servers[key] = s
}

// Remove stops serving key. A run in progress goes on to its end.
func (h *Host) Remove(key types.NamespacedName) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.servers, key)
	if turn := h.turns[key]; turn != nil && turn.TryLock() {
		// No run holds it. A request already on its way to the applier removed still takes this lock, not
		// the one a new FolderApplier gets: its store refuses it, since that object is not its own.
		delete(h.turns, key)
		turn.Unlock()
	}
}

// turnOf is the lock a run of key's FolderApplier holds.
func (h *Host) turnOf(key types.NamespacedName) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turns == nil {
		h.turns = map[types.NamespacedName]*sync.Mutex{}
	}
	if h.turns[key] == nil {
		h.turns[key] = &sync.Mutex{}
	}
	return h.turns[key]
}

// place takes one of the places for a run, until release; false when every one is taken.
func (h *Host) place() (func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	places := h.Concurrent
	if places <= 0 {
		places = DefaultConcurrent
	}
	if h.going >= places {
		return nil, false
	}
	h.going++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.going--
	}, true
}

func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, rest, ok := splitPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	h.mu.RLock()
	s := h.servers[key]
	h.mu.RUnlock()
	if s == nil {
		http.NotFound(w, r)
		return
	}
	if h.Authorizer != nil {
		caller, ok := h.Authorizer.Authenticate(r)
		if !ok {
			http.NotFound(w, r)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), callerKey{}, caller))
	}
	inner := r.Clone(r.Context())
	inner.URL.Path = "/" + rest
	s.ServeHTTP(w, inner)
}

// allowed asks the Authorizer whether the authenticated caller of r may make the call verb on key.
func (h *Host) allowed(r *http.Request, key types.NamespacedName, verb Verb) bool {
	if h.Authorizer == nil {
		return true
	}
	caller, ok := r.Context().Value(callerKey{}).(Caller)
	if !ok {
		return false
	}
	return h.Authorizer.Allowed(r.Context(), caller, key, verb)
}

// splitPath reads {protocol.PathPrefix}{namespace}/{name}{/rest} into the FolderApplier's key and the rest.
func splitPath(p string) (types.NamespacedName, string, bool) {
	rest, ok := strings.CutPrefix(p, protocol.PathPrefix)
	if !ok {
		return types.NamespacedName{}, "", false
	}
	namespace, rest, _ := strings.Cut(rest, "/")
	name, rest, _ := strings.Cut(rest, "/")
	if namespace == "" || name == "" {
		return types.NamespacedName{}, "", false
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, rest, true
}
