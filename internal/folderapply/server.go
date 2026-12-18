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

// bodyTimeout bounds how long a caller may take to send a request's body: a run holds a place that every
// FolderApplier shares while it arrives.
const bodyTimeout = time.Minute

// Verb is what a caller asks of the applier, as a SubjectAccessReview would name it.
type Verb string

const (
	VerbDescribe Verb = "describe"
	VerbApply    Verb = "apply"
)

// Server serves the protocol for one applier under the URL it is mounted at:
//
//	GET  {url}            describe
//	POST {url}/apply      apply; the status comes when the run starts, the body when it has ended
//	GET  {url}/runs/{id}  a run, as far as it is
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
// run holds in memory, and only for a caller that may ask for it.
func (s *Server) apply(w http.ResponseWriter, r *http.Request, a *Applier) {
	if !s.allowed(r, VerbApply) {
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
	run, code, err := serveRun(w, r, a, body, release)
	switch {
	case errors.Is(err, errKilled):
		// The run died: the answer breaks off where it would have begun.
	case errors.Is(err, ErrRefused):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), code)
	default:
		_ = json.NewEncoder(w).Encode(run)
	}
}

// serveRun reads the request and makes its run. It sends the status once the run starts, so a caller knows at once
// that it was taken. It releases the run's place before the answer is sent: a caller that does not read holds none.
func serveRun(w http.ResponseWriter, r *http.Request, a *Applier, body io.Reader,
	release func()) (protocol.Run, int, error) {
	defer release()
	req, code, err := readRequest(body)
	if err != nil {
		return protocol.Run{}, code, err
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	// The run goes on when the caller goes away: a run the applier started is finished and
	// recorded, and the operator reads the record. Its own timeout bounds it.
	run, err := a.RunReserved(context.WithoutCancel(r.Context()), req, func() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
	})
	return run, http.StatusInternalServerError, err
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
	case sizeOf(req.Files) > protocol.MaxFileBytes || sizeOf(req.Before) > protocol.MaxFileBytes:
		return req, http.StatusBadRequest, fmt.Errorf("the files of a request may be %d bytes", protocol.MaxFileBytes)
	}
	return req, http.StatusOK, nil
}

func sizeOf(files map[string][]byte) int {
	size := 0
	for _, content := range files {
		size += len(content)
	}
	return size
}

func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
