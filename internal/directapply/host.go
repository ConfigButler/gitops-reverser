// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

// PathPrefix is where the applier process serves each DirectApplier's protocol:
// {PathPrefix}{namespace}/{name}.
const PathPrefix = "/appliers/"

// Caller is who a request came from, as the authenticator found it.
type Caller struct {
	Username string
	UID      string
	Groups   []string
	Extra    map[string][]string
}

// Authorizer decides who may call a DirectApplier: Authenticate finds the caller of a request, and
// Allowed whether that caller may make the call verb on the DirectApplier key names.
type Authorizer interface {
	Authenticate(r *http.Request) (Caller, bool)
	Allowed(ctx context.Context, caller Caller, key types.NamespacedName, verb Verb) bool
}

// Host serves the protocol of every DirectApplier the applier process reconciles, each under
// {PathPrefix}{namespace}/{name}. It authenticates a caller before it reads anything of the request,
// and every refusal, an unknown DirectApplier and an unauthenticated caller included, answers 404, as
// an unknown path does.
type Host struct {
	// Authorizer, when set, decides who may call. Nil lets anyone call: for tests only.
	Authorizer Authorizer

	mu      sync.RWMutex
	servers map[types.NamespacedName]*Server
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

// splitPath reads {PathPrefix}{namespace}/{name}{/rest} into the DirectApplier's key and the rest.
func splitPath(p string) (types.NamespacedName, string, bool) {
	rest, ok := strings.CutPrefix(p, PathPrefix)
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
