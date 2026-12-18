// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply" //nolint:depguard // the one test that has both sides
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// The scenarios of testdata/folder-apply, with the real folder-apply and a real API server in place of those of
// folder_apply_cluster_test.go. The fake is fast and says what we think that the two do; this says whether they do it.
//
// The worker sees ConfigMaps in both. On the API server each is a Thing: a custom resource whose type has the default and
// the refusal of the scenarios, so the server fills in the one and refuses the other by itself.

const thingCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: things.model.configbutler.ai}
spec:
  group: model.configbutler.ai
  names: {kind: Thing, listKind: ThingList, plural: things, singular: thing}
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          data:
            type: object
            default: {}
            properties:
              a: {type: string, maxLength: 8}
              b: {type: string, maxLength: 8}
              c: {type: string, maxLength: 8}
              d: {type: string, maxLength: 8, default: auto}
            x-kubernetes-validations:
            - rule: "!has(self.a) || !has(self.b) || (int(self.a.substring(1)) + int(self.b.substring(1))) % 5 != 0"
              message: these two do not go together
`

// realCluster is an API server with folder-apply beside it.
type realCluster struct {
	t       *testing.T
	client  client.Client
	applier *folderapply.Applier
	// forbidden, between and wrote are for the run that is going: the objects that folder-apply may not write, what
	// happens before its first write, and its writes in order.
	forbidden map[string]bool
	between   func()
	wrote     []realWrite
}

// realWrite is a write of folder-apply's, at a resourceVersion: nil for a deletion.
type realWrite struct {
	name    string
	object  *unstructured.Unstructured
	version int
}

// thingServer starts the one API server of the package's tests, when a test first needs it.
var thingServer = sync.OnceValues(func() (*rest.Config, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := sigsyaml.Unmarshal([]byte(thingCRD), crd); err != nil {
		return nil, err
	}
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}
	thingServerStops = env.Stop
	return env.Start()
})

// thingServerStops stops that server (TestMain).
var thingServerStops = func() error { return nil }

func newRealCluster(t *testing.T) *realCluster {
	t.Helper()
	cfg, err := thingServer()
	require.NoError(t, err)
	r := &realCluster{t: t}
	r.client, err = client.New(cfg, client.Options{})
	require.NoError(t, err)
	things := r.list()
	for i := range things.Items {
		require.NoError(t, r.client.Delete(t.Context(), &things.Items[i]))
	}
	applies := rest.CopyConfig(cfg)
	applies.Wrap(func(next http.RoundTripper) http.RoundTripper { return runs{r, next} })
	c, err := client.New(applies, client.Options{})
	require.NoError(t, err)
	d, err := discovery.NewDiscoveryClientForConfig(cfg)
	require.NoError(t, err)
	r.applier = folderapply.New(folderapply.Config{
		Repository: "repo", Branch: "main", Path: echoTarget, Owner: "default/" + echoTarget, Prune: true,
		OpenAPI: d.OpenAPIV3(), Concurrency: 1,
	}, c, c.RESTMapper(), &folderapply.MemoryStore{})
	return r
}

func (r *realCluster) list() *unstructured.UnstructuredList {
	r.t.Helper()
	things := &unstructured.UnstructuredList{}
	things.SetGroupVersionKind(
		schema.GroupVersionKind{Group: "model.configbutler.ai", Version: "v1", Kind: "ThingList"},
	)
	require.NoError(r.t, r.client.List(context.Background(), things, client.InNamespace("default")))
	return things
}

// now is the resourceVersion that the API server is at.
func (r *realCluster) now() int {
	r.t.Helper()
	version, err := strconv.Atoi(r.list().GetResourceVersion())
	require.NoError(r.t, err)
	return version
}

func thingNamed(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion("model.configbutler.ai/v1")
	u.SetKind("Thing")
	u.SetNamespace("default")
	u.SetName(name)
	return u
}

// runs is the way of folder-apply's requests to the API server.
type runs struct {
	r    *realCluster
	next http.RoundTripper
}

func (w runs) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet || req.URL.Query().Get("dryRun") != "" ||
		!strings.Contains(req.URL.Path, "/things/") {
		return w.next.RoundTrip(req)
	}
	if between := w.r.between; between != nil {
		w.r.between = nil
		between()
	}
	name := path.Base(req.URL.Path)
	if w.r.forbidden[name] && req.Method != http.MethodDelete {
		return jsonAnswer(req, http.StatusForbidden, metav1.Status{
			Status: metav1.StatusFailure, Reason: metav1.StatusReasonForbidden, Code: http.StatusForbidden,
			Message: "may not write " + name,
		})
	}
	resp, err := w.next.RoundTrip(req)
	if err != nil || resp.StatusCode >= http.StatusMultipleChoices {
		return resp, err
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	wrote := realWrite{name: name}
	if req.Method != http.MethodDelete {
		wrote.object = &unstructured.Unstructured{}
		err = wrote.object.UnmarshalJSON(raw)
	} else {
		wrote.version = w.r.now()
	}
	w.r.wrote = append(w.r.wrote, wrote)
	return resp, err
}

func jsonAnswer(req *http.Request, code int, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	return &http.Response{StatusCode: code, Request: req, Body: io.NopCloser(bytes.NewReader(raw)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}, err
}

// asObject is a Thing as the fake cluster has it.
func asObject(u *unstructured.Unstructured) *fakeObject {
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	return &fakeObject{uid: string(u.GetUID()), version: u.GetResourceVersion(), data: data,
		marked: u.GetAnnotations()[protocol.OwnerAnnotation] != ""}
}

// edits sets the data of an object through the API, and is the object then.
func (r *realCluster) edits(name string, data values) *fakeObject {
	r.t.Helper()
	u := thingNamed(name)
	err := r.client.Get(context.Background(), client.ObjectKeyFromObject(u), u)
	require.NoError(r.t, client.IgnoreNotFound(err))
	fields := map[string]any{}
	for key, value := range data {
		fields[key] = value
	}
	u.Object["data"] = fields
	if err != nil {
		require.NoError(r.t, r.client.Create(context.Background(), u, client.FieldOwner("kubectl")))
	} else {
		require.NoError(r.t, r.client.Update(context.Background(), u, client.FieldOwner("kubectl")))
	}
	return asObject(u)
}

func (r *realCluster) deletes(name string) {
	r.t.Helper()
	require.NoError(r.t, r.client.Delete(context.Background(), thingNamed(name)))
}

var (
	asThings = strings.NewReplacer(
		"apiVersion: v1\n",
		"apiVersion: model.configbutler.ai/v1\n",
		"kind: ConfigMap",
		"kind: Thing",
		`"apiVersion":"v1"`,
		`"apiVersion":"model.configbutler.ai/v1"`,
		`"kind":"ConfigMap"`,
		`"kind":"Thing"`,
	)
	asConfigMaps = strings.NewReplacer(
		`"apiVersion":"model.configbutler.ai/v1"`,
		`"apiVersion":"v1"`,
		`"kind":"Thing"`,
		`"kind":"ConfigMap"`,
	)
)

// applies has folder-apply do what the worker asked, and is its answer. c is told of each write, in order.
func (r *realCluster) applies(c *fakeCluster, ask ApplyRequest) ApplyResult {
	r.t.Helper()
	require.NoError(r.t, ask.Files.Err)
	req := protocol.Request{Protocol: protocol.Version, ID: "run", Repository: "repo", Branch: "main", Path: echoTarget,
		Commit: ask.Commit, Reason: string(ask.Reason), Files: ask.Files.Files, Before: ask.Files.Before,
		Known: ask.Files.Known, Unfinished: ask.Files.Unfinished, Reapply: ask.Files.Reapply}
	things := func(files map[string][]byte) map[string][]byte {
		if files == nil {
			return nil
		}
		out := map[string][]byte{}
		for name, content := range files {
			if out[name] = nil; content != nil {
				out[name] = []byte(asThings.Replace(string(content)))
			}
		}
		return out
	}
	req.Files, req.Before = things(req.Files), things(req.Before)
	// As over HTTP, with the kinds in the JSON renamed on the way.
	raw, err := json.Marshal(req)
	require.NoError(r.t, err)
	req = protocol.Request{}
	require.NoError(r.t, json.Unmarshal([]byte(asThings.Replace(string(raw))), &req))

	r.forbidden, r.between, r.wrote = c.forbidden, c.between, nil
	run, err := r.applier.Run(context.Background(), req, nil)
	require.NoError(r.t, err)
	for _, w := range r.wrote {
		if w.object == nil {
			if c.writing != nil {
				c.writing(w.name, c.objects[w.name], nil)
			}
			c.gone(applierUser, w.name, w.version)
			continue
		}
		next := asObject(w.object)
		if c.writing != nil {
			c.writing(w.name, c.objects[w.name], next)
		}
		c.has(w.name, next)
		c.undelivered = append(c.undelivered, c.event(w.name, applierUser))
	}

	raw, err = json.Marshal(run)
	require.NoError(r.t, err)
	run = protocol.Run{}
	require.NoError(r.t, json.Unmarshal([]byte(asConfigMaps.Replace(string(raw))), &run))
	res := ApplyResult{ID: ask.ID, Outcome: ApplySucceeded, Wrote: AppliedWrites{Written: run.Written,
		Deleted: run.Deleted, Kept: run.Kept, Agreed: run.Agreed}}
	if run.Phase != protocol.PhaseSucceeded {
		require.Contains(
			r.t,
			[]protocol.Cause{protocol.CauseWriteRefused, protocol.CausePruneFailed, protocol.CauseBuildFailed,
				protocol.CauseBeforeNotBuilt},
			run.Cause,
			run.Reason,
		)
		res.Cause = string(run.Cause)
		res.Outcome, res.Err = ApplyFailed, errors.New(run.Reason)
	}
	return res
}

// TestFolderApplyModel_ScenariosWithTheRealFolderApply plays the scenarios, and a few random runs, on a real API server.
// WINDOW_MODEL_REAL_SEEDS is how many.
func TestFolderApplyModel_ScenariosWithTheRealFolderApply(t *testing.T) {
	if testing.Short() {
		t.Skip("it starts an API server")
	}
	files, err := filepath.Glob(filepath.Join(scenarioDir, "*.txt"))
	require.NoError(t, err)
	slices.Sort(files)
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".txt"), func(t *testing.T) {
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			playOn(t, newFolderApplyModelOn(t, "real", newRealCluster(t)), parseScenario(t, string(content)))
		})
	}
	first := int64(envInt("WINDOW_MODEL_REAL_FIRST", 1))
	for seed := first; seed < first+int64(envInt("WINDOW_MODEL_REAL_SEEDS", 5)); seed++ {
		t.Run("seed-"+strconv.FormatInt(seed, 10), func(t *testing.T) {
			playRandomSteps(
				t,
				newFolderApplyModelOn(t, "real", newRealCluster(t)),
				seed,
				envInt("WINDOW_MODEL_STEPS", 60),
			)
		})
	}
}
