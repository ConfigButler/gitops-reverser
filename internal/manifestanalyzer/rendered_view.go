// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// RenderedView is what a tree deploys, keyed so that two trees can be compared object by object
// whatever the bytes and the document order: the planned-output spike compares the trees two
// commit orders leave behind (docs/future/commit-window-use-cases.md, "How windows find overlap").
//
// A key is "<render root>|<kind>.<group>|<namespace>|<name>" for an object a kustomize render root
// builds, and "<file>|<kind>.<group>|<namespace>|<name>" for a document of a YAML file no render
// root reads; the group is empty for the core group. The value is the object as canonical JSON.
//
// A file no render root reads is deployed only when no directory above it, up to the tree's
// root, holds a kustomization. Flux and Argo CD build a directory that has one, and apply nothing
// it does not list: a file it stops listing is no longer deployed, and a patch file is never an
// object of its own.
//
// Two cases make the view an error rather than an answer, because a view that absorbed them would
// call two trees equal that deploy different things: a root that does not build, and one object
// identity (group, kind, namespace, name) deployed twice, from two roots, two files or one file.
// Without the group, a Flux Kustomization and a kustomize.config.k8s.io one, or two kinds of the
// same name in different groups, would overwrite each other silently.
func RenderedView(files []manifestedit.FileContent) (map[string]string, error) {
	v := renderedView{view: map[string]string{}, from: map[string]string{}}
	reached := map[string]struct{}{}
	kusts := parseKustomizations(files)
	for _, root := range renderTargets(kusts) {
		objects, err := renderRoot(files, root)
		if err != nil {
			return nil, fmt.Errorf("render root %q: %w", root, err)
		}
		for _, ro := range objects {
			if ro.OriginPath != "" {
				reached[ro.OriginPath] = struct{}{}
			}
			if err := v.add(root, ro.Object); err != nil {
				return nil, err
			}
		}
	}
	inputs := generatorInputPaths(kusts)
	for _, f := range files {
		p := filepathToSlash(f.Path)
		if _, ok := reached[p]; ok || isKustomizationFile(p) {
			continue
		}
		if _, ok := inputs[p]; ok || !isYAMLPath(p) || underKustomization(p, kusts) {
			continue
		}
		if err := v.addDocuments(p, f.Content); err != nil {
			return nil, err
		}
	}
	return v.view, nil
}

// underKustomization reports whether a directory above the file, up to the tree's root, holds a
// kustomization: a deployer builds that directory, and applies only what the build lists.
func underKustomization(p string, kusts map[string]*kustomizationDoc) bool {
	for dir := slashDir(p); ; dir = slashDir(dir) {
		if _, ok := kusts[dir]; ok {
			return true
		}
		if dir == "." || dir == "" {
			return false
		}
	}
}

// renderedView accumulates a view, and the scope each deployed identity came from.
type renderedView struct {
	view map[string]string
	from map[string]string
}

// addDocuments adds every object document of a plain YAML file, keyed by the file. A document
// without a kind is not an object (a values file, a build directive) and is not deployed.
func (v renderedView) addDocuments(file string, content []byte) error {
	// DocumentCount skips empty documents and DocumentBody does not, so walk the bodies until
	// they run out: a count would stop short of the last document of a file holding an empty one.
	for i := 0; ; i++ {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			return nil
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || obj.GetKind() == "" {
			continue
		}
		if err := v.add(file, obj); err != nil {
			return err
		}
	}
}

func (v renderedView) add(scope string, obj *unstructured.Unstructured) error {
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

// generatorInputPaths is every file a configMapGenerator reads, slash-relative to the tree.
func generatorInputPaths(kusts map[string]*kustomizationDoc) map[string]struct{} {
	out := map[string]struct{}{}
	for _, k := range kusts {
		for _, entry := range k.configMapGenerators {
			for _, f := range entry.Files {
				out[f.Path] = struct{}{}
			}
			for _, env := range entry.Envs {
				out[env] = struct{}{}
			}
		}
	}
	return out
}

func isYAMLPath(p string) bool {
	switch path.Ext(p) {
	case ".yaml", ".yml":
		return true
	default:
		return false
	}
}
