// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// maxRequestBytes caps an apply request: the files of one folder and what its build reads.
const maxRequestBytes = 64 << 20

// Verb is what a caller asks of the applier, as a SubjectAccessReview would name it.
type Verb string

const (
	VerbDescribe Verb = "describe"
	VerbApply    Verb = "apply"
	VerbPlan     Verb = "plan"
)

// Server serves the protocol for one applier under the URL it is mounted at:
//
//	GET  {url}            describe
//	POST {url}/apply      apply, plan or recover; the answer is the report stream
//	GET  {url}/runs/{id}  a run as the applier recorded it
//
// Every refusal, an unauthorized caller included, answers 404, like an unknown path.
type Server struct {
	applier atomic.Pointer[Applier]
	// Authorize, when set, decides whether the request may make the call. The applier's own
	// deployment checks a ServiceAccount token with a TokenReview and the verb with a
	// SubjectAccessReview.
	Authorize func(r *http.Request, verb Verb) bool
}

// NewServer serves a.
func NewServer(a *Applier) *Server {
	s := &Server{}
	s.applier.Store(a)
	return s
}

// Swap replaces the applier served, as a restarted process does; nil serves 503, as a process
// that is down does.
func (s *Server) Swap(a *Applier) {
	s.applier.Store(a)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := s.applier.Load()
	if a == nil {
		http.Error(w, "the applier is not running", http.StatusServiceUnavailable)
		return
	}
	path := strings.Trim(r.URL.Path, "/")
	switch {
	case r.Method == http.MethodGet && path == "":
		if !s.allowed(r, VerbDescribe) {
			http.NotFound(w, r)
			return
		}
		d, err := a.Describe(r.Context())
		writeJSON(w, d, err)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "runs/"):
		if !s.allowed(r, VerbDescribe) {
			http.NotFound(w, r)
			return
		}
		run, found, err := a.Record(r.Context(), strings.TrimPrefix(path, "runs/"))
		if err == nil && !found {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, run, err)
	case r.Method == http.MethodPost && path == "apply":
		s.apply(w, r, a)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) allowed(r *http.Request, verb Verb) bool {
	return s.Authorize == nil || s.Authorize(r, verb)
}

func (s *Server) apply(w http.ResponseWriter, r *http.Request, a *Applier) {
	var req protocol.Request
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes)).Decode(&req); err != nil {
		http.Error(w, "a request the applier cannot read", http.StatusBadRequest)
		return
	}
	verb := VerbApply
	if req.Mode == protocol.ModePlan {
		verb = VerbPlan
	}
	if !s.allowed(r, verb) {
		http.NotFound(w, r)
		return
	}

	// The run goes on when the caller goes away: a run the applier started is finished and
	// recorded, and the operator reads the record. Its own timeout bounds it.
	ctx := context.WithoutCancel(r.Context())
	started := false
	var out *protocol.EventWriter
	_, err := a.Run(ctx, req, func(ev protocol.Event) {
		if !started {
			started = true
			w.Header().Set("Content-Type", protocol.ContentType)
			w.WriteHeader(http.StatusOK)
			out = protocol.NewEventWriter(w)
		}
		// A caller that went away makes the write fail; the run carries on regardless.
		_ = out.Write(ev)
	})
	switch {
	case started:
		// The report has been sent, or broke off where the run died.
	case errors.Is(err, ErrBusy):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, ErrRefused):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
