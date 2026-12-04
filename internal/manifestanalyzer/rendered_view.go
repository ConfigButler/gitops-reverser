// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"encoding/json"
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
// A key is "<render root>|<kind>|<namespace>|<name>" for an object a kustomize render root builds,
// and "<file>|<kind>|<namespace>|<name>" for a document of a YAML file no render root reads. The
// value is the object as canonical JSON. A root that does not build is an error: a view that
// skipped it would call two trees equal that deploy different things.
func RenderedView(files []manifestedit.FileContent) (map[string]string, error) {
	view := map[string]string{}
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
			if err := addToView(view, root, ro.Object); err != nil {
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
		if _, ok := inputs[p]; ok || !isYAMLPath(p) {
			continue
		}
		if err := addDocumentsToView(view, p, f.Content); err != nil {
			return nil, err
		}
	}
	return view, nil
}

// addDocumentsToView adds every object document of a plain YAML file, keyed by the file.
func addDocumentsToView(view map[string]string, file string, content []byte) error {
	for i := range manifestedit.DocumentCount(content) {
		body, ok := manifestedit.DocumentBody(content, i)
		if !ok {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(body, &obj.Object); err != nil || len(obj.Object) == 0 {
			continue
		}
		if err := addToView(view, file, obj); err != nil {
			return err
		}
	}
	return nil
}

func addToView(view map[string]string, scope string, obj *unstructured.Unstructured) error {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return err
	}
	view[fmt.Sprintf("%s|%s|%s|%s", scope, obj.GetKind(), obj.GetNamespace(), obj.GetName())] = string(raw)
	return nil
}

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
