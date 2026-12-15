// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/fluxcd/pkg/sourceignore"
	"github.com/fluxcd/pkg/ssa/normalize"
	"github.com/fluxcd/pkg/ssa/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/api/konfig"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// buildMu lets one build run at a time: kustomize keeps the schemas of a build in a global
// (kubernetes-sigs/kustomize#3659), and a build is the part of a run that takes the most memory.
var buildMu sync.Mutex //nolint:gochecknoglobals // one for the process, as what it guards

// buildFolder makes the objects dir applies from the request's files, as kustomize-controller makes
// them: kustomize builds dir, with a kustomization generated for a folder that has none, and the
// objects are normalized. The build is the dependency graph's own, in memory and behind its fetch
// guard, so it touches neither a disk nor the network.
func buildFolder(files map[string][]byte, dir string) ([]*unstructured.Unstructured, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	tree := make([]manifestedit.FileContent, 0, len(files)+1)
	for p, content := range files {
		tree = append(
			tree,
			manifestedit.FileContent{Path: strings.TrimPrefix(path.Clean("/"+p), "/"), Content: content},
		)
	}
	sort.Slice(tree, func(i, j int) bool { return tree[i].Path < tree[j].Path })
	if !slices.ContainsFunc(tree, func(f manifestedit.FileContent) bool { return isKustomizationOf(dir, f.Path) }) {
		generated, err := generateKustomization(tree, dir)
		if err != nil || len(generated.Content) == 0 {
			return nil, err
		}
		tree = append(tree, generated)
	}

	objects, err := render(tree, dir)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", displayDir(dir), err)
	}
	if err := refuseEncrypted(objects); err != nil {
		return nil, err
	}
	if err := normalize.UnstructuredList(objects); err != nil {
		return nil, err
	}
	for _, obj := range objects {
		utils.RemoveCABundleFromCRD(obj)
	}
	return objects, nil
}

func render(tree []manifestedit.FileContent, dir string) ([]*unstructured.Unstructured, error) {
	buildMu.Lock()
	defer buildMu.Unlock()
	rendered, err := manifestanalyzer.NewTreeRenderer(tree, manifestanalyzer.TreeRenderOptions{}).RenderWith(dir, nil)
	if err != nil {
		return nil, err
	}
	out := make([]*unstructured.Unstructured, 0, len(rendered))
	for _, r := range rendered {
		out = append(out, r.Object)
	}
	return out, nil
}

func displayDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// isKustomizationOf reports whether the file p is a kustomization of the folder dir itself.
func isKustomizationOf(dir, p string) bool {
	return folderOf(p) == dir && slices.Contains(konfig.RecognizedKustomizationFileNames(), path.Base(p))
}

// folderOf is the folder that holds p; "" is the root of the repository.
func folderOf(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}

// generateKustomization writes the kustomization kustomize-controller builds for a folder that has none:
// its resources are every folder below dir that has one, not looked into any further, and every other
// YAML file. It has no content when that leaves nothing to build. Flux's own generator (fluxcd/pkg/kustomize) reads
// only a disk; TestBuildFolder_BuildsAPlainFolderAsFluxDoes holds this one against it.
func generateKustomization(tree []manifestedit.FileContent, dir string) (manifestedit.FileContent, error) {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	ignored := sourceignore.NewDefaultMatcher(nil, nil)
	var below []string
	builds := map[string]bool{}
	for _, f := range tree {
		p, inside := strings.CutPrefix(f.Path, prefix)
		if !inside || ignored.Match(strings.Split(f.Path, "/"), false) {
			continue
		}
		below = append(below, p)
		if isKustomizationOf(folderOf(p), p) {
			builds[folderOf(p)] = true
		}
	}
	var resources []string
	listed := map[string]bool{}
	for _, p := range below {
		resource := p
		if build := outermostBuild(builds, p); build != "" {
			resource = build
		} else if ext := path.Ext(p); ext != ".yaml" && ext != ".yml" {
			continue
		}
		if !listed[resource] {
			listed[resource] = true
			resources = append(resources, "./"+resource)
		}
	}
	generated := manifestedit.FileContent{Path: prefix + konfig.DefaultKustomizationFileName()}
	if len(resources) == 0 {
		return generated, nil
	}
	content, err := yaml.Marshal(kustypes.Kustomization{
		TypeMeta:  kustypes.TypeMeta{APIVersion: kustypes.KustomizationVersion, Kind: kustypes.KustomizationKind},
		Resources: resources,
	})
	if err != nil {
		return generated, fmt.Errorf("generate a kustomization for %s: %w", displayDir(dir), err)
	}
	generated.Content = content
	return generated, nil
}

// outermostBuild is the folder nearest to the root that holds p and is in builds; "" for none.
func outermostBuild(builds map[string]bool, p string) string {
	for i, c := range p {
		if c == '/' && builds[p[:i]] {
			return p[:i]
		}
	}
	return ""
}

// errEncrypted refuses a build that holds an object as SOPS encrypted it. The API server would refuse
// it too, when other objects may have been written already, and would store one whose encrypted values
// are in stringData.
var errEncrypted = errors.New("encrypted with SOPS, and this FolderApplier decrypts nothing")

// refuseEncrypted refuses every object that still carries the block SOPS leaves beside what it
// encrypted, as kustomize-controller refuses a Secret.
func refuseEncrypted(objects []*unstructured.Unstructured) error {
	var errs []error
	for _, obj := range objects {
		if sops, isMap := obj.Object["sops"].(map[string]any); isMap && sops["mac"] != nil {
			errs = append(errs, fmt.Errorf("%s: %w", refOf(obj), errEncrypted))
		}
	}
	return errors.Join(errs...)
}
