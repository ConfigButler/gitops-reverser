// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// buildFolder builds dir from the request's files with the graph's own render: a folder with a
// kustomization is built by kustomize in memory, behind the fetch guard; a plain folder is every
// object in its YAML files, below it included, as Flux reads one. Nothing touches a disk or the
// network.
func buildFolder(files map[string][]byte, dir string) ([]*unstructured.Unstructured, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	tree := make([]manifestedit.FileContent, 0, len(files))
	for p, content := range files {
		tree = append(
			tree,
			manifestedit.FileContent{Path: strings.TrimPrefix(path.Clean("/"+p), "/"), Content: content},
		)
	}
	sort.Slice(tree, func(i, j int) bool { return tree[i].Path < tree[j].Path })

	renderer := manifestanalyzer.NewTreeRenderer(tree, manifestanalyzer.TreeRenderOptions{})
	if _, isBuild := renderer.Build(dir); isBuild {
		rendered, err := renderer.RenderWith(dir, nil)
		if err != nil {
			return nil, fmt.Errorf("build %s: %w", displayDir(dir), err)
		}
		out := make([]*unstructured.Unstructured, 0, len(rendered))
		for _, r := range rendered {
			out = append(out, r.Object)
		}
		return out, nil
	}
	return plainFolder(tree, dir)
}

func displayDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// plainFolder decodes every object of the YAML and JSON files at or below dir. A document that is not
// a Kubernetes object is left out.
func plainFolder(tree []manifestedit.FileContent, dir string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, f := range tree {
		if dir != "" && !strings.HasPrefix(f.Path, dir+"/") {
			continue
		}
		switch path.Ext(f.Path) {
		case ".yaml", ".yml", ".json":
		default:
			continue
		}
		objects, err := decodeObjects(f)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}

// decodeBufferBytes is how far the decoder looks ahead to tell JSON from YAML.
const decodeBufferBytes = 4096

func decodeObjects(f manifestedit.FileContent) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(f.Content), decodeBufferBytes)
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		if u.GetAPIVersion() == "" || u.GetKind() == "" {
			// Not a Kubernetes object (a .sops.yaml, a values file): not part of the folder's
			// objects, as Flux and the dependency graph read a plain folder.
			continue
		}
		out = append(out, u)
	}
}
