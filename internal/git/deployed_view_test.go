// SPDX-License-Identifier: Apache-2.0

package git

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// deployedView is what a tree deploys, keyed so that two trees can be compared object by object
// whatever the bytes and the document order: the window pair tests compare the trees two commit
// orders leave behind (docs/future/commit-window-use-cases.md, "How windows find overlap"). The
// render roots build through a TreeRenderer, the renderer the write path uses.
//
// A key is "<render root>|<kind>.<group>|<namespace>|<name>" for an object a kustomize render root
// builds, and "<file>|<kind>.<group>|<namespace>|<name>" for a document of a YAML file no build
// reads; the group is empty for the core group. The value is the object as canonical JSON.
//
// A file no build reads is deployed only when no directory above it, up to the tree's root, holds
// a kustomization. Flux and Argo CD build a directory that has one, and apply nothing it does not
// list: a file it stops listing is no longer deployed, and a patch or a generator input is never an
// object of its own.
//
// Two cases make the view an error rather than an answer, because a view that absorbed them would
// call two trees equal that deploy different things: a root that does not build, and one object
// identity (group, kind, namespace, name) deployed twice, from two roots, two files or one file.
func deployedView(files []manifestedit.FileContent) (map[string]string, error) {
	r := manifestanalyzer.NewTreeRenderer(files, manifestanalyzer.TreeRenderOptions{})
	v := deployed{view: map[string]string{}, from: map[string]string{}}
	read := map[string]struct{}{}
	for _, root := range r.RenderTargets() {
		objects, reads, err := r.RenderRecorded(root)
		if err != nil {
			return nil, fmt.Errorf("render root %q: %w", root, err)
		}
		for _, f := range reads.Files {
			read[f] = struct{}{}
		}
		for _, ro := range objects {
			if err := v.add(root, ro.Object); err != nil {
				return nil, err
			}
		}
	}
	builds := r.Builds()
	for _, f := range files {
		p := f.Path
		if _, ok := read[p]; ok || !isYAMLPath(p) || underBuild(p, builds) {
			continue
		}
		if err := v.addDocuments(p, f.Content); err != nil {
			return nil, err
		}
	}
	return v.view, nil
}

// underBuild reports whether a directory above the file, up to the tree's root, holds a
// kustomization: a deployer builds that directory, and applies only what the build lists.
func underBuild(p string, builds map[string]string) bool {
	for dir := path.Dir(p); ; dir = path.Dir(dir) {
		if _, ok := builds[dir]; ok {
			return true
		}
		if dir == "." || dir == "/" {
			return false
		}
	}
}

func isYAMLPath(p string) bool {
	switch path.Ext(p) {
	case ".yaml", ".yml":
		return true
	default:
		return false
	}
}

// deployed accumulates a view, and the scope each deployed identity came from.
type deployed struct {
	view map[string]string
	from map[string]string
}

// addDocuments adds every object document of a plain YAML file, keyed by the file. A document
// without a kind is not an object (a values file, a build directive) and is not deployed.
func (v deployed) addDocuments(file string, content []byte) error {
	// Every body, empty ones included: DocumentCount skips empty documents, so a loop bounded by
	// it stops short of the last document of a file holding an empty one.
	for _, body := range manifestedit.DocumentBodies(content) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		if err := v.add(file, obj); err != nil {
			return err
		}
	}
	return nil
}

func (v deployed) add(scope string, obj *unstructured.Unstructured) error {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return err
	}
	gvk := obj.GroupVersionKind()
	identity := fmt.Sprintf("%s.%s|%s|%s", gvk.Kind, gvk.Group, obj.GetNamespace(), obj.GetName())
	if prev, dup := v.from[identity]; dup {
		return fmt.Errorf("%w: %s from %s and %s", errDuplicateIdentity, identity, prev, scope)
	}
	v.from[identity] = scope
	v.view[scope+"|"+identity] = string(raw)
	return nil
}

// errDuplicateIdentity refuses a view in which one object is deployed twice.
var errDuplicateIdentity = errors.New("one object identity is deployed twice")

// Two kinds named Kustomization in two groups are two objects, and neither overwrites the other.
func TestDeployedView_KeysCarryTheGroup(t *testing.T) {
	view, err := deployedView([]manifestedit.FileContent{
		{Path: "flux.yaml", Content: []byte("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\n" +
			"metadata:\n  name: apps\n  namespace: flux-system\n")},
		{Path: "other.yaml", Content: []byte("apiVersion: example.org/v1\nkind: Kustomization\n" +
			"metadata:\n  name: apps\n  namespace: flux-system\n")},
		{Path: "values.yaml", Content: []byte("replicas: 2\n")},
	})
	require.NoError(t, err)
	assert.Contains(t, view, "flux.yaml|Kustomization.kustomize.toolkit.fluxcd.io|flux-system|apps")
	assert.Contains(t, view, "other.yaml|Kustomization.example.org|flux-system|apps")
	assert.Len(t, view, 2, "a document without a kind is not deployed")
}

// One object deployed from two files makes the view unavailable, not a silent overwrite.
func TestDeployedView_DuplicateIdentityIsAnError(t *testing.T) {
	cm := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: a\n")
	_, err := deployedView([]manifestedit.FileContent{
		{Path: "one.yaml", Content: cm},
		{Path: "two.yaml", Content: cm},
	})
	require.ErrorIs(t, err, errDuplicateIdentity)

	_, err = deployedView(
		[]manifestedit.FileContent{{Path: "all.yaml", Content: append(append(cm, "---\n"...), cm...)}},
	)
	require.ErrorIs(t, err, errDuplicateIdentity)
}

// A file holding an empty document keeps every document after it: DocumentCount skips the empty
// one, so a loop bounded by the count stopped short of the last.
func TestDeployedView_EmptyDocumentKeepsTheLast(t *testing.T) {
	view, err := deployedView([]manifestedit.FileContent{{Path: "all.yaml", Content: []byte(
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n---\n---\n" +
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n")}})
	require.NoError(t, err)
	assert.Contains(t, view, "all.yaml|ConfigMap.||a")
	assert.Contains(t, view, "all.yaml|ConfigMap.||b")
}

// A file under a kustomization that the build does not list is not deployed, nor is a patch or a
// generator input, even one outside every kustomization: a deployer builds the directory and
// applies only what the build lists. Without a kustomization above it, and read by no build, a
// file is deployed on its own.
func TestDeployedView_OnlyWhatABuildListsUnderAKustomization(t *testing.T) {
	cm := func(name string) []byte {
		return []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  a: b\n")
	}
	view, err := deployedView([]manifestedit.FileContent{
		{Path: "app/kustomization.yaml", Content: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n" +
			"kind: Kustomization\nresources: [listed.yaml]\npatches:\n- path: patch.yaml\n- path: ../shared/patch.yaml\n" +
			"configMapGenerator:\n- name: generated\n  files: [../shared/input.yaml]\n")},
		{Path: "app/listed.yaml", Content: cm("listed")},
		{Path: "app/patch.yaml", Content: cm("listed")},
		{Path: "app/unlisted.yaml", Content: cm("unlisted")},
		{Path: "app/sub/nested.yaml", Content: cm("nested")},
		{Path: "shared/patch.yaml", Content: cm("listed")},
		{Path: "shared/input.yaml", Content: cm("input")},
		{Path: "plain/alone.yaml", Content: cm("alone")},
	})
	require.NoError(t, err)
	keys := make([]string, 0, len(view))
	for k := range view {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	require.Len(t, keys, 3, "%v", keys)
	assert.True(t, strings.HasPrefix(keys[0], "app|ConfigMap.||generated-"), keys[0])
	assert.Contains(t, view, "app|ConfigMap.||listed")
	assert.Contains(t, view, "plain/alone.yaml|ConfigMap.||alone")
}
