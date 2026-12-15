// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// A run holds a place that every FolderApplier shares, so no caller may keep it waiting.
const (
	// bodyTimeout bounds how long a caller may take to send a request's body.
	bodyTimeout = time.Minute
	// eventTimeout bounds how long a caller may take to receive one event of the report. One that stopped
	// reading gets no more of it, and the run goes on, as when the caller went away.
	eventTimeout = 10 * time.Second
)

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
	// Place, when set, takes one of the places the process has for runs, until release; false when all are
	// taken.
	Place func() (release func(), ok bool)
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

// apply serves one run. It takes the run's place before it reads the request, whose files are most of what a
// run holds in memory, and only for a caller that may ask this applier for something.
func (s *Server) apply(w http.ResponseWriter, r *http.Request, a *Applier) {
	if !s.allowed(r, VerbApply) && !s.allowed(r, VerbPlan) {
		http.NotFound(w, r)
		return
	}
	body := http.MaxBytesReader(w, r.Body, protocol.MaxRequestBytes)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTimeout))
	release, refused, code := s.reserve(a)
	if release == nil {
		// Read to its end first: a caller still sending would see a broken connection, not the answer.
		_, _ = io.Copy(io.Discard, body)
		http.Error(w, refused, code)
		return
	}
	defer release()
	req, code, err := readRequest(body)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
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
	started, gone := false, false
	var out *protocol.EventWriter
	_, err = a.RunReserved(ctx, req, func(ev protocol.Event) {
		if !started {
			started = true
			w.Header().Set("Content-Type", protocol.ContentType)
			w.WriteHeader(http.StatusOK)
			out = protocol.NewEventWriter(w)
		}
		if gone {
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(eventTimeout))
		gone = out.Write(ev) != nil
	})
	switch {
	case started:
		// The report has been sent, or broke off where the run died.
	case errors.Is(err, ErrRefused):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// reserve takes the applier's turn and a place for a run, until release. Without one it says why not.
func (s *Server) reserve(a *Applier) (func(), string, int) {
	turn, err := a.Reserve()
	if err != nil {
		return nil, err.Error(), http.StatusConflict
	}
	if s.Place == nil {
		return turn, "", 0
	}
	place, ok := s.Place()
	if !ok {
		turn()
		return nil, "as many runs are in progress as this process takes", http.StatusTooManyRequests
	}
	return func() {
		place()
		turn()
	}, "", 0
}

// readRequest decodes an apply request. With an error comes the status that answers it.
func readRequest(body io.Reader) (protocol.Request, int, error) {
	var req protocol.Request
	err := json.NewDecoder(body).Decode(&req)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return req, http.StatusBadRequest, fmt.Errorf("a request may be %d bytes, its files in base64", tooLarge.Limit)
	case errors.Is(err, os.ErrDeadlineExceeded):
		return req, http.StatusRequestTimeout, errors.New("the request took too long to arrive")
	case err != nil:
		return req, http.StatusBadRequest, errors.New("a request the applier cannot read")
	}
	return req, http.StatusOK, nil
}

func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
