// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi/openapitest"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// measureMemory applies as many of the largest requests as there are places, over objects that are in the cluster
// already, and prints the peak of this process's resident memory in bytes. Every run holds what it built and what it
// read while the others do. With of "push" each request says what its push changed, which is every object.
func measureMemory(of string) error {
	body, want, err := denseRequest(of)
	if err != nil {
		return err
	}
	errs := make(chan error, DefaultConcurrent)
	var read sync.WaitGroup
	read.Add(DefaultConcurrent)
	for range DefaultConcurrent {
		go func() { errs <- applyDense(body, want, &read) }()
	}
	for range DefaultConcurrent {
		if err := <-errs; err != nil {
			return err
		}
	}
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, usage.Maxrss<<10) // Linux counts it in KiB
	return err
}

// denseRequest is the largest request, and how many objects it has.
func denseRequest(of string) ([]byte, int, error) {
	req := protocol.Request{Protocol: protocol.Version, ID: "run-1", Commit: "c1", Repository: testRepo,
		Branch: testBranch, Path: "apps", Files: map[string][]byte{}}
	if of == "push" {
		req.Before = map[string][]byte{}
	}
	for i, size := 0, 0; ; i++ {
		doc, name := denseDeployment(i), fmt.Sprintf("apps/deployment-%05d.yaml", i)
		if size += len(doc); size > protocol.MaxFileBytes {
			break
		}
		req.Files[name] = doc
		if of == "push" {
			req.Before[name] = doc
			req.Files[name] = bytes.ReplaceAll(doc, []byte("image: nginx"), []byte("image: httpd"))
			var known bytes.Buffer
			if err := writeDenseLive(&known, i); err != nil {
				return nil, 0, err
			}
			req.Known = append(req.Known, known.Bytes())
		}
	}
	body, err := json.Marshal(req)
	if err == nil && len(body) > protocol.MaxRequestBytes {
		err = fmt.Errorf("a request of %d bytes, and it may be %d", len(body), protocol.MaxRequestBytes)
	}
	return body, len(req.Files), err
}

// applyDense applies the request body, of want Deployments that are all in the cluster as they are in the folder. It
// waits with its first dry run until every other run has read its objects too.
func applyDense(body []byte, want int, read *sync.WaitGroup) error {
	server := &denseServer{objects: want, hasRead: sync.OnceFunc(read.Done), othersRead: read.Wait}
	defer server.hasRead() // also when it fails before that, for the others not to wait for it
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	c, err := client.New(&rest.Config{Host: "http://dense.test", Transport: roundTripperFunc(server.serve), QPS: -1},
		client.Options{Mapper: mapper})
	if err != nil {
		return err
	}
	req, _, err := readRequest(http.MaxBytesReader(nil, readCloser{bytes.NewReader(body)}, protocol.MaxRequestBytes))
	if err != nil {
		return err
	}
	a := New(Config{Owner: denseOwner, Repository: testRepo, Branch: testBranch, Path: "apps",
		OpenAPI: openapitest.NewEmbeddedFileClient()}, c, mapper, &MemoryStore{})
	run, err := a.Run(context.Background(), req, nil)
	switch {
	case err != nil:
		return err
	case run.Phase != protocol.PhaseSucceeded || len(run.Written) > 0:
		return fmt.Errorf("%s, %d written: %s", run.Phase, len(run.Written), run.Reason)
	case server.dryRuns.Load() != int64(want):
		return fmt.Errorf("%d dry runs of %d objects", server.dryRuns.Load(), want)
	}
	return nil
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

const denseOwner = "team-a/web"

// denseServer answers for an API server that holds the Deployments of denseDeployment. It makes each answer when it is
// asked for, so that it takes next to no memory of its own.
type denseServer struct {
	objects int
	// hasRead says this run has read its objects, and othersRead waits until every run has.
	hasRead, othersRead func()

	dryRuns atomic.Int64
}

func (s *denseServer) serve(req *http.Request) (*http.Response, error) {
	var answer bytes.Buffer
	answerTo := s.dryRun
	if req.Method == http.MethodGet {
		answerTo = s.list
	}
	if err := answerTo(&answer, req); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(&answer), Request: req}, nil
}

// list answers one page of the Deployments.
func (s *denseServer) list(answer *bytes.Buffer, req *http.Request) error {
	from, _ := strconv.Atoi(req.URL.Query().Get("continue"))
	limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
	to, next := min(from+limit, s.objects), ""
	if to < s.objects {
		next = strconv.Itoa(to)
	}
	fmt.Fprintf(answer, `{"kind":"DeploymentList","apiVersion":"apps/v1","metadata":{"continue":%q},"items":[`, next)
	for i := from; i < to; i++ {
		if i > from {
			answer.WriteByte(',')
		}
		if err := writeDenseLive(answer, i); err != nil {
			return err
		}
	}
	answer.WriteString("]}")
	return nil
}

// dryRun answers a dry run with the Deployment as it is, once every run has read its own.
func (s *denseServer) dryRun(answer *bytes.Buffer, req *http.Request) error {
	_, _ = io.Copy(io.Discard, req.Body)
	_ = req.Body.Close()
	s.dryRuns.Add(1)
	s.hasRead()
	s.othersRead()
	i, err := strconv.Atoi(strings.TrimPrefix(path.Base(req.URL.Path), "web-"))
	if err != nil {
		return err
	}
	return writeDenseLive(answer, i)
}

// writeDenseLive writes the Deployment i as an API server answers it once folder-apply applied it: with its defaults,
// its managedFields and its status.
func writeDenseLive(w io.Writer, i int) error {
	var live map[string]any
	if err := yaml.Unmarshal(denseDeployment(i), &live); err != nil {
		return err
	}
	containers := live["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"]
	held := map[string]any{}
	for _, c := range containers.([]any) {
		c := c.(map[string]any)
		c["imagePullPolicy"], c["resources"] = "IfNotPresent", map[string]any{}
		c["terminationMessagePath"], c["terminationMessagePolicy"] = "/dev/termination-log", "File"
		env := map[string]any{".": map[string]any{}}
		for _, e := range c["env"].([]any) {
			env[fmt.Sprintf(`k:{"name":%q}`, e.(map[string]any)["name"])] = map[string]any{
				".": map[string]any{}, "f:name": map[string]any{}, "f:value": map[string]any{}}
		}
		held[fmt.Sprintf(`k:{"name":%q}`, c["name"])] = map[string]any{
			".": map[string]any{}, "f:name": map[string]any{}, "f:image": map[string]any{}, "f:env": env}
	}
	metadata := live["metadata"].(map[string]any)
	metadata["uid"], metadata["resourceVersion"] = fmt.Sprintf("2f1c6c0e-0000-4000-8000-%012d", i), "1"
	metadata["annotations"] = map[string]any{protocol.OwnerAnnotation: denseOwner}
	metadata["managedFields"] = []any{map[string]any{
		"manager": fieldManagerOf(denseOwner), "operation": "Apply", "apiVersion": "apps/v1", "fieldsType": "FieldsV1",
		"fieldsV1": map[string]any{"f:spec": map[string]any{"f:template": map[string]any{"f:spec": map[string]any{
			"f:containers": held}}}},
	}}
	live["status"] = map[string]any{"observedGeneration": 1, "replicas": 1}
	return json.NewEncoder(w).Encode(live)
}

// denseDeployment is a manifest of many small values: what takes the most memory for its size.
func denseDeployment(i int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web-%d\n  namespace: team-a\nspec:\n"+
		"  selector:\n    matchLabels: {app: web-%d}\n  template:\n    metadata:\n      labels: {app: web-%d}\n"+
		"    spec:\n      containers:\n", i, i, i)
	for c := range 8 {
		fmt.Fprintf(&b, "        - name: c%d\n          image: nginx:%d\n          env:\n", c, i)
		for e := range 10 {
			fmt.Fprintf(&b, "            - name: E%d\n              value: \"v%d\"\n", e, e)
		}
	}
	return b.Bytes()
}
