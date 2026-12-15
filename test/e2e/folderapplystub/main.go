// SPDX-License-Identifier: Apache-2.0

// Command folderapplystub is a stub FolderApplier for the FolderApplyClaim e2e spec
// (test/e2e/folder_apply_claim_e2e_test.go). It speaks the operator's side of the protocol in
// internal/folderapply/protocol and nothing more: it answers describe with what it applies and its
// last operation, takes signed apply requests, and ends each one Succeeded at once. It applies
// nothing, so the report it answers an apply with is its end alone.
//
// Every call must carry the X-Signature a Flux generic-hmac Receiver checks: "sha256=" and the hex
// HMAC-SHA256 of the body, keyed by SIGNING_KEY. The check is written here on its own, not taken from
// the operator, so the spec proves the operator signs as the protocol says. A call that does not
// check is refused with 401. Each request taken, and each call refused, is one JSON line on stdout,
// which the spec reads from the pod's log.
//
// Configured by the environment: SIGNING_KEY, REPOSITORY, BRANCH and APPLIED_PATH (what describe
// answers), URL_PATH (the path describe is served at, "/" by default) and LISTEN (":8080").
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

const (
	// maxBody bounds a request body: the operator sends no files yet.
	maxBody = 1 << 20
	// readHeaderTimeout bounds how long a caller may take to send its headers.
	readHeaderTimeout = 10 * time.Second
)

type stub struct {
	key      []byte
	describe protocol.Describe

	mu        sync.Mutex
	operation *protocol.Operation
}

func main() {
	s := &stub{
		key: []byte(mustEnv("SIGNING_KEY")),
		describe: protocol.Describe{
			Protocol: protocol.Version, Repository: mustEnv("REPOSITORY"), Branch: mustEnv("BRANCH"),
			Path: os.Getenv("APPLIED_PATH"),
		},
	}
	base := "/" + strings.Trim(os.Getenv("URL_PATH"), "/")
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base, s.serveDescribe)
	mux.HandleFunc("POST "+strings.TrimSuffix(base, "/")+"/apply", s.serveApply)
	listen := os.Getenv("LISTEN")
	if listen == "" {
		listen = ":8080"
	}
	server := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: readHeaderTimeout}
	log.Fatal(server.ListenAndServe())
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}

// signedBody reads the body and reports whether its signature checks; it answers 401 when not.
func (s *stub) signedBody(w http.ResponseWriter, r *http.Request, call string) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, false
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(r.Header.Get("X-Signature")), []byte(want)) {
		record(map[string]string{"event": "refused", "call": call})
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

func (s *stub) serveDescribe(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.signedBody(w, r, "describe"); !ok {
		return
	}
	s.mu.Lock()
	d := s.describe
	if s.operation != nil {
		op := *s.operation
		d.Operation = &op
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d)
}

func (s *stub) serveApply(w http.ResponseWriter, r *http.Request) {
	body, ok := s.signedBody(w, r, "apply")
	if !ok {
		return
	}
	var req protocol.Request
	if err := json.Unmarshal(body, &req); err != nil || req.Protocol != protocol.Version || req.ID == "" {
		http.Error(w, fmt.Sprintf("not a protocol %d request", protocol.Version), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.operation = &protocol.Operation{ID: req.ID, Commit: req.Commit, Mode: req.Mode, Phase: protocol.PhaseSucceeded}
	s.mu.Unlock()
	record(map[string]string{"event": "accepted", "id": req.ID, "commit": req.Commit, "reason": req.Reason})
	w.Header().Set("Content-Type", protocol.ContentType)
	_ = protocol.NewEventWriter(w).Write(protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded})
}

// record writes one JSON line on stdout.
func record(fields map[string]string) {
	line, _ := json.Marshal(fields)
	fmt.Println(string(line))
}
