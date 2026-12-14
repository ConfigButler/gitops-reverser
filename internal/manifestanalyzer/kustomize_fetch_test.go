// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/kustomize/kyaml/filesys"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// A kustomization comes out of a repository anyone with push access writes. Kustomize fetches every
// field it loads that names a URL, with an http.Client that has no timeout, and clones every base that
// names a Git repository. These tests point each such field at a server that counts its connections,
// and require that no build ever connects and that the refusal names the field.

// fetchServer counts every connection made to it. A hanging server accepts and never answers.
type fetchServer struct {
	url   string
	conns atomic.Int64
}

func newFetchServer(t *testing.T, hang bool) *fetchServer {
	t.Helper()
	s := &fetchServer{}
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fetched\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	s.url = srv.URL
	return s
}

// fetchCase is one tree whose build reaches a URL, and the field the refusal must name.
type fetchCase struct {
	name  string
	files map[string]string
	field string
}

const fetchConfigMap = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n"

// httpFetchCases are the fields kustomize hands to its loader as a file to read: each one names a URL.
func httpFetchCases() []fetchCase {
	withObject := func(kustomization string, more ...string) map[string]string {
		files := map[string]string{"app/kustomization.yaml": kustomization, "app/cm.yaml": fetchConfigMap}
		for i := 0; i+1 < len(more); i += 2 {
			files[more[i]] = more[i+1]
		}
		return files
	}
	return []fetchCase{
		{
			name:  "a resource",
			files: withObject("resources: [cm.yaml, '{{URL}}/deploy.yaml']\n"),
			field: "app/kustomization.yaml: resources[1]",
		},
		{
			name:  "a patch path",
			files: withObject("resources: [cm.yaml]\npatches:\n- path: '{{URL}}/patch.yaml'\n"),
			field: "app/kustomization.yaml: patches[0].path",
		},
		{
			name:  "a strategic merge patch",
			files: withObject("resources: [cm.yaml]\npatchesStrategicMerge: ['{{URL}}/patch.yaml']\n"),
			field: "app/kustomization.yaml: patchesStrategicMerge[0]",
		},
		{
			name: "a JSON 6902 patch path",
			files: withObject("resources: [cm.yaml]\npatchesJson6902:\n- target: {version: v1, kind: ConfigMap, " +
				"name: settings}\n  path: '{{URL}}/ops.yaml'\n"),
			field: "app/kustomization.yaml: patchesJson6902[0].path",
		},
		{
			name:  "a transformer",
			files: withObject("resources: [cm.yaml]\ntransformers: ['{{URL}}/transformer.yaml']\n"),
			field: "app/kustomization.yaml: transformers[0]",
		},
		{
			name:  "a generator",
			files: withObject("resources: [cm.yaml]\ngenerators: ['{{URL}}/generator.yaml']\n"),
			field: "app/kustomization.yaml: generators[0]",
		},
		{
			name:  "a validator",
			files: withObject("resources: [cm.yaml]\nvalidators: ['{{URL}}/validator.yaml']\n"),
			field: "app/kustomization.yaml: validators[0]",
		},
		{
			name:  "a transformer configuration",
			files: withObject("resources: [cm.yaml]\nconfigurations: ['{{URL}}/config.yaml']\n"),
			field: "app/kustomization.yaml: configurations[0]",
		},
		{
			name:  "an OpenAPI schema",
			files: withObject("resources: [cm.yaml]\nopenapi:\n  path: '{{URL}}/schema.json'\n"),
			field: "app/kustomization.yaml: openapi.path",
		},
		{
			name:  "a replacement",
			files: withObject("resources: [cm.yaml]\nreplacements:\n- path: '{{URL}}/replacement.yaml'\n"),
			field: "app/kustomization.yaml: replacements[0].path",
		},
		{
			name:  "a CRD",
			files: withObject("resources: [cm.yaml]\ncrds: ['{{URL}}/crd.json']\n"),
			field: "app/kustomization.yaml: crds[0]",
		},
		{
			name:  "a configMapGenerator file",
			files: withObject("configMapGenerator:\n- name: gen\n  files: ['{{URL}}/data.txt']\n"),
			field: "app/kustomization.yaml: configMapGenerator[0].files[0]",
		},
		{
			name:  "a configMapGenerator file under a key",
			files: withObject("configMapGenerator:\n- name: gen\n  files: ['data={{URL}}/data.txt']\n"),
			field: "app/kustomization.yaml: configMapGenerator[0].files[0]",
		},
		{
			name:  "a configMapGenerator env file",
			files: withObject("configMapGenerator:\n- name: gen\n  envs: ['{{URL}}/data.env']\n"),
			field: "app/kustomization.yaml: configMapGenerator[0].envs[0]",
		},
		{
			name:  "a secretGenerator file",
			files: withObject("secretGenerator:\n- name: gen\n  files: ['{{URL}}/data.txt']\n"),
			field: "app/kustomization.yaml: secretGenerator[0].files[0]",
		},
		{
			name: "a transformer configured inline",
			files: withObject("resources: [cm.yaml]\ntransformers:\n- |\n  apiVersion: builtin\n" +
				"  kind: PatchTransformer\n  metadata:\n    name: inline\n  path: '{{URL}}/patch.yaml'\n"),
			field: "app/kustomization.yaml: transformers[0]: path",
		},
		{
			name: "a transformer configured in a file",
			files: withObject("resources: [cm.yaml]\ntransformers: [transformer.yaml]\n",
				"app/transformer.yaml", "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: file\n"+
					"path: '{{URL}}/patch.yaml'\n"),
			field: "app/kustomization.yaml: transformers[0]: app/transformer.yaml: path",
		},
		{
			name: "a generator configured in a file",
			files: withObject("resources: [cm.yaml]\ngenerators: [generator.yaml]\n",
				"app/generator.yaml", "apiVersion: builtin\nkind: ConfigMapGenerator\nmetadata:\n  name: gen\n"+
					"envs: ['{{URL}}/data.env']\n"),
			field: "app/kustomization.yaml: generators[0]: app/generator.yaml: envs[0]",
		},
		{
			name: "transformers built from a kustomization",
			files: withObject("resources: [cm.yaml]\ntransformers: [../transformers]\n",
				"transformers/kustomization.yaml", "resources: [patch.yaml]\n",
				"transformers/patch.yaml", "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: built\n"+
					"path: '{{URL}}/patch.yaml'\n"),
			field: "app/kustomization.yaml: transformers[0]",
		},
		{
			name: "a base reached through components",
			files: withObject("resources: [cm.yaml]\ncomponents: [../component]\n",
				"component/kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n"+
					"patches:\n- path: '{{URL}}/patch.yaml'\n"),
			field: "component/kustomization.yaml: patches[0].path",
		},
		{
			name: "a base whose file is named Kustomization",
			files: withObject("resources: [cm.yaml, ../base]\n",
				"base/Kustomization", "resources: ['{{URL}}/deploy.yaml']\n"),
			field: "base/Kustomization: resources[0]",
		},
		{
			name: "a base whose file is named kustomization.yml",
			files: withObject("resources: [cm.yaml, ../base]\n",
				"base/kustomization.yml", "patches:\n- path: '{{URL}}/patch.yaml'\n"),
			field: "base/kustomization.yml: patches[0].path",
		},
		{
			name: "a Helm values file",
			files: withObject("helmCharts:\n- name: chart\n  valuesFile: '{{URL}}/values.yaml'\n",
				"app/charts/chart/Chart.yaml", "apiVersion: v2\nname: chart\nversion: 0.1.0\n"),
			field: "app/kustomization.yaml: helmCharts[0].valuesFile",
		},
	}
}

// gitFetchCases are the entries kustomize clones as a Git repository.
func gitFetchCases() []fetchCase {
	return []fetchCase{
		{
			name: "a component in a Git repository",
			files: map[string]string{
				"app/kustomization.yaml": "resources: [cm.yaml]\ncomponents: ['{{URL}}/org/repo.git']\n",
				"app/cm.yaml":            fetchConfigMap,
			},
			field: "app/kustomization.yaml: components[0]",
		},
		{
			name: "a base in a Git repository",
			files: map[string]string{
				"app/kustomization.yaml": "resources: [cm.yaml, '{{URL}}/org/repo.git//base?ref=main']\n",
				"app/cm.yaml":            fetchConfigMap,
			},
			field: "app/kustomization.yaml: resources[1]",
		},
		{
			// Not a URL kustomize's loader fetches over HTTP: only the Git URL test catches it.
			name: "a component cloned over SSH",
			files: map[string]string{
				"app/kustomization.yaml": "resources: [cm.yaml]\ncomponents: ['ssh://git@{{HOST}}/org/repo.git']\n",
				"app/cm.yaml":            fetchConfigMap,
			},
			field: "app/kustomization.yaml: components[0]",
		},
	}
}

func fetchTree(c fetchCase, url string) []manifestedit.FileContent {
	files := make([]manifestedit.FileContent, 0, len(c.files))
	expand := strings.NewReplacer("{{URL}}", url, "{{HOST}}", strings.TrimPrefix(url, "http://"))
	for p, content := range c.files {
		files = append(files, manifestedit.FileContent{Path: p, Content: []byte(expand.Replace(content))})
	}
	return files
}

// renderWithin renders the folder app of files, failing the test when the build does not return in
// time: a build that fetches from a server that never answers never returns.
func renderWithin(t *testing.T, files []manifestedit.FileContent) ([]RenderedEvidence, error) {
	t.Helper()
	type result struct {
		objects []RenderedEvidence
		err     error
	}
	done := make(chan result, 1)
	go func() {
		objects, err := NewTreeRenderer(files, TreeRenderOptions{}).Render("app")
		done <- result{objects, err}
	}()
	select {
	case r := <-done:
		return r.objects, r.err
	case <-time.After(20 * time.Second):
		t.Fatal("the build did not return: it is waiting on the network")
		return nil, nil
	}
}

func TestTreeRenderer_NoBuildFetchesAURL(t *testing.T) {
	for _, hang := range []bool{false, true} {
		for _, c := range httpFetchCases() {
			name := c.name
			if hang {
				name += " from a server that never answers"
			}
			t.Run(name, func(t *testing.T) {
				server := newFetchServer(t, hang)

				_, err := renderWithin(t, fetchTree(c, server.url))

				assert.Zero(t, server.conns.Load(), "connections to the server")
				require.ErrorIs(t, err, errRemoteFetch)
				assert.Contains(t, err.Error(), c.field)
			})
		}
	}
}

func TestTreeRenderer_NoBuildClonesAGitRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH: kustomize could not clone, whatever the build checks")
	}
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_SSH_COMMAND", "ssh -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null")
	for _, c := range gitFetchCases() {
		t.Run(c.name, func(t *testing.T) {
			server := newFetchServer(t, false)

			_, err := renderWithin(t, fetchTree(c, server.url))

			assert.Zero(t, server.conns.Load(), "connections to the server")
			require.ErrorIs(t, err, errRemoteFetch)
			assert.Contains(t, err.Error(), c.field)
		})
	}
}

// A transformer configuration the tree only names is read from its blob. A read that fails is not
// taken for a file with nothing to check: kustomize reads it again, and a read that then succeeds
// would hand it a URL to fetch.
func TestTreeRenderer_AnUnreadPluginConfigurationIsRefused(t *testing.T) {
	server := newFetchServer(t, false)
	config := "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: blob\npath: " +
		server.url + "/patch.yaml\n"
	reads := 0
	r := NewTreeRenderer(nil, TreeRenderOptions{Read: func(string, string) ([]byte, error) {
		reads++
		if reads == 1 {
			return nil, errors.New("the object store is unavailable")
		}
		return []byte(config), nil
	}})
	r.Update([]FileChange{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml]\ntransformers: [transformer.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte(fetchConfigMap)},
		{Path: "app/transformer.yaml", Blob: "transformer"},
	})

	_, err := r.Render("app")

	assert.Zero(t, server.conns.Load(), "connections to the server")
	require.ErrorContains(t, err,
		"app/kustomization.yaml: transformers[0]: app/transformer.yaml could not be read to check what it loads")
}

// A transformer configuration is checked as it is read, and kustomize reads the file again to build
// it. The bytes kustomize is given are the bytes that were checked: a second read that would name a
// URL is never made.
func TestTreeRenderer_APluginConfigurationIsBuiltFromTheBytesChecked(t *testing.T) {
	server := newFetchServer(t, false)
	local := "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: blob\npath: patch.yaml\n"
	remote := "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: blob\npath: " +
		server.url + "/patch.yaml\n"
	reads := 0
	r := NewTreeRenderer(nil, TreeRenderOptions{Read: func(string, string) ([]byte, error) {
		reads++
		if reads == 1 {
			return []byte(local), nil
		}
		return []byte(remote), nil
	}})
	r.Update([]FileChange{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [cm.yaml]\ntransformers: [transformer.yaml]\n")},
		{Path: "app/cm.yaml", Content: []byte(fetchConfigMap)},
		{Path: "app/patch.yaml", Content: []byte(fetchConfigMap + "data:\n  patched: \"yes\"\n")},
		{Path: "app/transformer.yaml", Blob: "transformer"},
	})

	objects, err := r.Render("app")

	assert.Zero(t, server.conns.Load(), "connections to the server")
	require.NoError(t, err)
	require.Len(t, objects, 1)
	assert.Equal(t, map[string]any{"patched": "yes"}, objects[0].Object.Object["data"])
}

// A file named like a kustomization is a kustomization only where kustomize builds one. Copied into a
// ConfigMap from a folder no build opens, it is data: the URLs it names are written into the object,
// never loaded.
func TestTreeRenderer_AKustomizationCopiedAsDataIsNotChecked(t *testing.T) {
	server := newFetchServer(t, false)
	payload := "resources: ['" + server.url + "/deploy.yaml']\n"
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("configMapGenerator:\n- name: payload\n" +
			"  files: [../payload/kustomization.yaml]\n  options: {disableNameSuffixHash: true}\n")},
		{Path: "payload/kustomization.yaml", Content: []byte(payload)},
	}

	objects, err := renderWithin(t, files)

	assert.Zero(t, server.conns.Load(), "connections to the server")
	require.NoError(t, err)
	require.Len(t, objects, 1)
	assert.Equal(t, map[string]any{"kustomization.yaml": payload}, objects[0].Object.Object["data"])
}

// The same file is checked when the build also opens its folder as a base.
func TestTreeRenderer_AKustomizationCopiedAsDataAndBuiltAsABaseIsRefused(t *testing.T) {
	server := newFetchServer(t, false)
	files := []manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("resources: [../payload]\nconfigMapGenerator:\n" +
			"- name: payload\n  files: [../payload/kustomization.yaml]\n")},
		{Path: "payload/kustomization.yaml", Content: []byte("resources: ['" + server.url + "/deploy.yaml']\n")},
	}

	_, err := renderWithin(t, files)

	assert.Zero(t, server.conns.Load(), "connections to the server")
	require.ErrorIs(t, err, errRemoteFetch)
	assert.Contains(t, err.Error(), "payload/kustomization.yaml: resources[0]")
}

// Kustomize reads with ReadFile, but a file opened instead is served the same way: a kustomization in a
// root is checked, a checked plugin configuration is its checked bytes, any other file is the wrapped
// filesystem's.
func TestFetchGuard_OpenServesWhatReadFileServes(t *testing.T) {
	fSys := filesys.MakeFsInMemory()
	require.NoError(t, fSys.WriteFile("/app/kustomization.yaml",
		[]byte("transformers: [transformer.yaml]\nresources: [https://example.com/deploy.yaml]\n")))
	require.NoError(t, fSys.WriteFile("/app/transformer.yaml", []byte("apiVersion: builtin\nkind: PatchTransformer\n"+
		"metadata:\n  name: checked\npath: patch.yaml\n")))
	require.NoError(t, fSys.WriteFile("/data/kustomization.yaml", []byte("resources: [https://example.com/x.yaml]\n")))
	guard := &fetchGuard{FileSystem: fSys}
	_, err := filesys.ConfirmDir(guard, "/app")
	require.NoError(t, err)
	require.NoError(t, guard.refusePluginEntry("/app", "transformer.yaml"))
	require.NoError(t, fSys.WriteFile("/app/transformer.yaml", []byte("changed after the check\n")))

	_, err = guard.Open("/app/kustomization.yaml")
	require.ErrorIs(t, err, errRemoteFetch)
	assert.Equal(t, "apiVersion: builtin\nkind: PatchTransformer\nmetadata:\n  name: checked\npath: patch.yaml\n",
		string(openAndRead(t, guard, "/app/transformer.yaml")))
	assert.Equal(t, "resources: [https://example.com/x.yaml]\n",
		string(openAndRead(t, guard, "/data/kustomization.yaml")))
}

func openAndRead(t *testing.T, fSys filesys.FileSystem, p string) []byte {
	t.Helper()
	f, err := fSys.Open(p)
	require.NoError(t, err)
	defer f.Close()
	content, err := io.ReadAll(f)
	require.NoError(t, err)
	return content
}

// A build of local files is unchanged: a base, a patch, a generator input and a transformer configured
// from a local patch all build. So does a URL in a field kustomize writes into objects and never
// loads: an annotation, a literal, an inline patch's value.
func TestTreeRenderer_ALocalBuildStillBuilds(t *testing.T) {
	files := []manifestedit.FileContent{
		{Path: "base/kustomization.yaml", Content: []byte("resources: [cm.yaml]\n")},
		{Path: "base/cm.yaml", Content: []byte(fetchConfigMap + "data:\n  level: info\n")},
		{Path: "app/kustomization.yaml", Content: []byte("resources: [../base]\n" +
			"patches:\n- path: patch.yaml\n" +
			"- patch: |\n    - op: add\n      path: /data/docs\n      value: https://example.com/docs\n" +
			"  target: {kind: ConfigMap, name: settings}\n" +
			"transformers: [transformer.yaml]\n" +
			"commonAnnotations:\n  example.com/docs: https://example.com/docs\n" +
			"configMapGenerator:\n- name: generated\n  files: [data=data.txt]\n" +
			"  literals: [source=https://example.com/source]\n" +
			"  options: {disableNameSuffixHash: true}\n")},
		{Path: "app/patch.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n" +
			"data:\n  level: debug\n")},
		{Path: "app/transformer.yaml", Content: []byte("apiVersion: builtin\nkind: PatchTransformer\n" +
			"metadata:\n  name: local\npath: transformer-patch.yaml\n")},
		{Path: "app/transformer-patch.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
			"  name: settings\ndata:\n  extra: \"yes\"\n")},
		{Path: "app/data.txt", Content: []byte("hello\n")},
	}

	objects, err := NewTreeRenderer(files, TreeRenderOptions{}).Render("app")

	require.NoError(t, err)
	byName := map[string]map[string]any{}
	for _, o := range objects {
		byName[o.Object.GetName()] = o.Object.Object
	}
	require.Len(t, byName, 2)
	assert.Equal(t, map[string]any{
		"level": "debug", "docs": "https://example.com/docs", "extra": "yes",
	}, byName["settings"]["data"])
	assert.Equal(t, map[string]any{"data": "hello\n", "source": "https://example.com/source"},
		byName["generated"]["data"])
}

// Whether a path is remote is kustomize's own test, the http(s) scheme its loader fetches and the Git
// URL parser it clones by, so a local path that only looks like a host is not refused.
func TestKustomizeFetches_IsKustomizesOwnTest(t *testing.T) {
	for _, c := range []struct {
		entry  string
		remote bool
	}{
		{"deploy.yaml", false},
		{"../base", false},
		{"key=data.txt", false},
		{"ghcr.io/example/app", false}, // no scheme, no user: kustomize reads a local path
		{"gitlab.com/example/repo", false},
		{"https://example.com/deploy.yaml", true},
		{" https://example.com/deploy.yaml ", true},
		{"HTTP://example.com/deploy.yaml", true},
		{"key=https://example.com/data.txt", true},
		{"github.com/example/repo//base", true}, // kustomize clones a github.com path
		{"git@github.com:example/repo.git", true},
		{"deploy@git.example.com:org/repo", true},
		{"ssh://git@example.com/org/repo", true},
		{"file:///srv/repo.git", true}, // a clone, if not a fetch: refused all the same
	} {
		assert.Equal(t, c.remote, kustomizeFetches(c.entry), c.entry)
	}
}
