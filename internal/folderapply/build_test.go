// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	fluxkustomize "github.com/fluxcd/pkg/kustomize"
	"github.com/fluxcd/pkg/sourceignore"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

func configMapYAML(name string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: team-a\n"
}

func kustomizationYAML(resources ...string) string {
	return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [" +
		strings.Join(resources, ", ") + "]\n"
}

// fluxFolder is a folder of a source as kustomize-controller finds it on its disk: source-controller leaves
// out of an artifact what its default patterns ignore.
func fluxFolder(t *testing.T, files map[string]string, dir string) (string, string) {
	t.Helper()
	root := t.TempDir()
	ignored := sourceignore.NewDefaultMatcher(nil, nil)
	for p, content := range files {
		if ignored.Match(strings.Split(p, "/"), false) {
			continue
		}
		at := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(at), 0o750))
		require.NoError(t, os.WriteFile(at, []byte(content), 0o600))
	}
	at := filepath.Join(root, filepath.FromSlash(dir))
	require.NoError(t, os.MkdirAll(at, 0o750))
	return root, at
}

// names are the objects as kind/name, sorted.
func names(objects []*unstructured.Unstructured) []string {
	out := []string{}
	for _, obj := range objects {
		out = append(out, obj.GetKind()+"/"+obj.GetName())
	}
	sort.Strings(out)
	return out
}

// A folder with no kustomization is built as Flux builds it: the generated kustomization lists what Flux's own
// generator lists, and the build makes the objects Flux's makes, or fails where Flux's fails.
func TestBuildFolder_BuildsAPlainFolderAsFluxDoes(t *testing.T) {
	list := "apiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: ConfigMap\n    metadata: {name: one}\n" +
		"  - apiVersion: v1\n    kind: ConfigMap\n    metadata: {name: two}\n"
	for _, tc := range []struct {
		name, dir string
		files     map[string]string
		want      []string
		fails     string
	}{
		{name: "files of every depth, several documents in one", dir: "apps", files: map[string]string{
			"apps/a.yaml": configMapYAML("a") + "---\n" + configMapYAML("a2"), "apps/team/b.yml": configMapYAML("b"),
			"other/c.yaml": configMapYAML("c"), "appsearch/d.yaml": configMapYAML("d"),
		}, want: []string{"ConfigMap/a", "ConfigMap/a2", "ConfigMap/b"}},
		{name: "the root of the repository", dir: "", files: map[string]string{
			"a.yaml": configMapYAML("a"), "deep/er/b.yaml": configMapYAML("b"),
		}, want: []string{"ConfigMap/a", "ConfigMap/b"}},
		{name: "the items of a List", dir: "apps", files: map[string]string{"apps/list.yaml": list},
			want: []string{"ConfigMap/one", "ConfigMap/two"}},
		{name: "a folder below that has a kustomization, which is built and not looked into", dir: "apps",
			files: map[string]string{
				"apps/a.yaml":                   configMapYAML("a"),
				"apps/web/kustomization.yaml":   kustomizationYAML("b.yaml", "../../base"),
				"apps/web/b.yaml":               configMapYAML("b"),
				"apps/web/not-listed.yaml":      configMapYAML("not-listed"),
				"apps/web/x/kustomization.yaml": kustomizationYAML("../b.yaml"),
				"base/Kustomization":            kustomizationYAML("c.yaml"),
				"base/c.yaml":                   configMapYAML("c"),
			}, want: []string{"ConfigMap/a", "ConfigMap/b", "ConfigMap/c"}},
		{name: "files that are no manifests to Flux", dir: "apps", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"), "apps/.sops.yaml": "creation_rules: []\n",
			"apps/b.json":                  `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"b"}}`,
			"apps/README.md":               "# Apps\n",
			"apps/.github/workflows/x.yml": "on: push\n",
		}, want: []string{"ConfigMap/a"}},
		{name: "nothing to apply", dir: "apps", files: map[string]string{"apps/README.md": "# Apps\n"}, want: []string{}},
		{name: "an object kustomize leaves out", dir: "apps", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"),
			"apps/local.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: local\n  annotations:\n" +
				"    config.kubernetes.io/local-config: \"true\"\n",
		}, want: []string{"ConfigMap/a"}},
		{name: "two documents for one object", dir: "apps", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"), "apps/b.yaml": configMapYAML("a"),
		}, fails: "already registered id"},
		{name: "a YAML file that is no manifest", dir: "apps", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"), "apps/values.yaml": "replicas: 2\n",
		}, fails: "values.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, err := buildFolder(context.Background(), toBytes(tc.files), tc.dir, "", nil)

			root, at := fluxFolder(t, tc.files, tc.dir)
			manifest, _, _, genErr := fluxkustomize.NewGenerator(root, unstructured.Unstructured{
				Object: map[string]any{"spec": map[string]any{}},
			}).GenerateManifest(at)
			if tc.fails != "" {
				require.ErrorContains(t, err, tc.fails)
				if genErr == nil {
					require.NoError(t, os.WriteFile(filepath.Join(at, "kustomization.yaml"), manifest, 0o600))
					_, genErr = fluxkustomize.SecureBuild(root, at, false)
				}
				require.Error(t, genErr, "Flux fails too")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, names(objects))

			require.NoError(t, genErr)
			require.NoError(t, os.WriteFile(filepath.Join(at, "kustomization.yaml"), manifest, 0o600))
			built, err := fluxkustomize.SecureBuild(root, at, false)
			require.NoError(t, err)
			fromFlux := []string{}
			for _, r := range built.Resources() {
				fromFlux = append(fromFlux, r.GetKind()+"/"+r.GetName())
			}
			require.ElementsMatch(t, fromFlux, names(objects))

			var flux, ours kustypes.Kustomization
			require.NoError(t, yaml.Unmarshal(manifest, &flux))
			tree := []manifestedit.FileContent{}
			for p, content := range tc.files {
				tree = append(tree, manifestedit.FileContent{Path: p, Content: []byte(content)})
			}
			generated, err := generateKustomization(tree, tc.dir)
			require.NoError(t, err)
			require.NoError(t, yaml.Unmarshal(generated.Content, &ours))
			require.ElementsMatch(t, flux.Resources, ours.Resources)
		})
	}
}

// Objects are normalized as Flux normalizes them, before they are compared or sent: stringData is data, and a
// port has its protocol.
func TestBuildFolder_NormalizesObjectsAsFluxDoes(t *testing.T) {
	objects, err := buildFolder(context.Background(), toBytes(map[string]string{
		"apps/secret.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  motto: hello\n",
		"apps/service.yaml": "apiVersion: v1\nkind: Service\nmetadata:\n  name: web\nspec:\n  ports:\n" +
			"    - port: 80\n",
	}), "apps", "", nil)
	require.NoError(t, err)
	byKind := map[string]*unstructured.Unstructured{}
	for _, obj := range objects {
		byKind[obj.GetKind()] = obj
	}
	require.Equal(t, map[string]any{"motto": "aGVsbG8="}, byKind["Secret"].Object["data"])
	require.NotContains(t, byKind["Secret"].Object, "stringData")
	ports, _, err := unstructured.NestedSlice(byKind["Service"].Object, "spec", "ports")
	require.NoError(t, err)
	require.Equal(t, "TCP", ports[0].(map[string]any)["protocol"])
}

// An object SOPS encrypted fails the build, whether its values are in data, in stringData or of a kind of
// its own. An object with a field named sops that SOPS did not write does not.
func TestBuildFolder_RefusesAnObjectThatIsStillEncrypted(t *testing.T) {
	block := "sops:\n  mac: ENC[AES256_GCM,data:x,type:str]\n  lastmodified: \"2026-12-15T00:00:00Z\"\n"
	for _, tc := range []struct{ name, doc string }{
		{"data", "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\ndata:\n  motto: ENC[AES256_GCM,data:x]\n" + block},
		{"stringData",
			"apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  motto: ENC[AES256_GCM,data:x]\n" + block},
		{"another kind", "apiVersion: example.com/v1\nkind: Login\nmetadata:\n  name: db\nspec:\n  motto: ENC[x]\n" + block},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildFolder(context.Background(),
				toBytes(map[string]string{"apps/a.yaml": configMapYAML("a"), "apps/x.yaml": tc.doc}),
				"apps", "", nil,
			)
			require.ErrorIs(t, err, errEncrypted)
			require.ErrorContains(t, err, "apps/x.yaml")
		})
	}
	objects, err := buildFolder(context.Background(), toBytes(map[string]string{
		"apps/x.yaml": "apiVersion: example.com/v1\nkind: Kitchen\nmetadata:\n  name: soup\nsops:\n  stock: true\n",
	}), "apps", "", nil)
	require.NoError(t, err)
	require.Len(t, objects, 1)
}

// spec.targetNamespace puts every namespaced object in it, over what its file or the folder's kustomization says,
// and renames a Namespace object, as Flux's does. Two objects that end up as one fail the build, as in Flux, and
// the message names their two files where Flux's quotes both objects whole.
func TestBuildFolder_PutsTheFolderInItsTargetNamespaceAsFluxDoes(t *testing.T) {
	none := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: none}\n"
	namespace := "apiVersion: v1\nkind: Namespace\nmetadata: {name: team-a}\n"
	role := "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata: {name: reader}\n"
	for _, tc := range []struct {
		name      string
		files     map[string]string
		want      []string
		fails     string
		fluxFails string
	}{
		{name: "a folder without a kustomization", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"), "apps/none.yaml": none, "apps/ns.yaml": namespace, "apps/role.yaml": role,
		}, want: []string{"ClusterRole//reader", "ConfigMap/shop/a", "ConfigMap/shop/none", "Namespace//shop"}},
		{name: "a kustomization with a namespace of its own", files: map[string]string{
			"apps/kustomization.yaml": "namespace: theirs\n" + kustomizationYAML("a.yaml", "base"),
			"apps/a.yaml":             configMapYAML("a"), "apps/base/kustomization.yaml": kustomizationYAML("b.yaml"),
			"apps/base/b.yaml": none,
		}, want: []string{"ConfigMap/shop/a", "ConfigMap/shop/none"}},
		{name: "two objects that become one", files: map[string]string{
			"apps/a.yaml": configMapYAML("a"), "apps/b.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
				"  name: a\n  namespace: team-b\n",
		}, fails: `spec.targetNamespace "shop" gives two objects one identity, ConfigMap "a": in apps/a.yaml and apps/b.yaml`,
			fluxFails: "namespace transformation produces ID conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, err := buildFolder(context.Background(), toBytes(tc.files), "apps", "shop", nil)
			root, at := fluxFolder(t, tc.files, "apps")
			manifest, kfile, _, genErr := fluxkustomize.NewGenerator(root, unstructured.Unstructured{
				Object: map[string]any{"spec": map[string]any{"targetNamespace": "shop"}},
			}).GenerateManifest(at)
			require.NoError(t, genErr)
			require.NoError(t, os.WriteFile(kfile, manifest, 0o600))
			built, fluxErr := fluxkustomize.SecureBuild(root, at, false)
			if tc.fails != "" {
				require.ErrorContains(t, err, tc.fails)
				require.ErrorContains(t, fluxErr, tc.fluxFails)
				return
			}
			require.NoError(t, err)
			require.NoError(t, fluxErr)
			ours, flux := []string{}, []string{}
			for _, o := range objects {
				ours = append(ours, o.GetKind()+"/"+o.GetNamespace()+"/"+o.GetName())
			}
			for _, r := range built.Resources() {
				flux = append(flux, r.GetKind()+"/"+r.GetNamespace()+"/"+r.GetName())
			}
			require.ElementsMatch(t, tc.want, ours)
			require.ElementsMatch(t, flux, ours)
		})
	}
}

// When something was decrypted for the build, a name may be what was decrypted, so the conflict names the files
// and the kind alone. A folder that does not build without the target namespace either gets no such answer.
func TestNamespaceConflict_LeavesTheNameOutWhenSomethingWasDecrypted(t *testing.T) {
	tree := []manifestedit.FileContent{
		{Path: "apps/a.yaml", Content: []byte(configMapYAML("token"))},
		{Path: "apps/b.yaml", Content: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: token\n" +
			"  namespace: team-b\n")},
		{Path: "apps/kustomization.yaml", Content: []byte(kustomizationYAML("a.yaml", "b.yaml"))},
	}
	got := namespaceConflict(tree, "apps", "shop", &decryptor{sources: []string{"apps/env.sops"}})
	require.Equal(t, `spec.targetNamespace "shop" gives two objects one identity, ConfigMap: `+
		`in apps/a.yaml and apps/b.yaml`, got)
	require.NotContains(t, got, "token")

	broken := []manifestedit.FileContent{tree[0], tree[1], {Path: "apps/kustomization.yaml",
		Content: []byte(kustomizationYAML("a.yaml", "missing.yaml"))}}
	require.Empty(t, namespaceConflict(broken, "apps", "shop", nil))
}
