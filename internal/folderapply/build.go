// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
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
// guard, so it touches neither a disk nor the network. dec opens what is encrypted, where
// kustomize-controller does: the files a kustomization reads before the build, and the objects after it.
// namespace is spec.targetNamespace, empty for none.
func buildFolder(ctx context.Context, files map[string][]byte, dir, namespace string,
	dec *decryptor) ([]*unstructured.Unstructured, error) {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	tree, err := treeOf(files, dir)
	if err != nil || len(tree) == 0 {
		return nil, err
	}
	if tree, err = dec.decryptSources(ctx, tree, dir); err != nil {
		return nil, err
	}
	placed, err := inNamespace(tree, dir, namespace)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", displayDir(dir), err)
	}
	rendered, err := render(placed, dir)
	switch {
	case err != nil && namespace != "":
		if conflict := namespaceConflict(tree, dir, namespace, dec); conflict != "" {
			return nil, fmt.Errorf("build %s: %s", displayDir(dir), conflict)
		}
		fallthrough
	case err != nil && dec != nil && len(dec.sources) > 0:
		return nil, fmt.Errorf("build %s: kustomize refuses it, and its message is left out, since it can quote "+
			"what was decrypted: %s", displayDir(dir), strings.Join(dec.sources, ", "))
	case err != nil:
		return nil, fmt.Errorf("build %s: %w", displayDir(dir), err)
	}
	if err := openObjects(ctx, rendered, dec); err != nil {
		return nil, err
	}
	return normalized(rendered, dec)
}

// namespaceConflict names the files whose objects spec.targetNamespace gives one identity, when the
// folder builds without it; "" when it does not build either, or no two objects meet. Kustomize's own
// message quotes both objects whole, data and all, and it reaches the claim's status; the files say
// more. The objects' names are left out when anything was decrypted, since a name can be.
func namespaceConflict(tree []manifestedit.FileContent, dir, namespace string, dec *decryptor) string {
	rendered, err := render(tree, dir)
	if err != nil {
		return ""
	}
	type identity struct{ group, kind, name string }
	files := map[identity][]string{}
	var order []identity
	for _, r := range rendered {
		gvk := r.Object.GroupVersionKind()
		id := identity{group: gvk.Group, kind: gvk.Kind, name: r.Object.GetName()}
		if files[id] == nil {
			order = append(order, id)
		}
		file := fileOf(r)
		if file == "" {
			file = "an object of no file"
		}
		files[id] = append(files[id], file)
	}
	for _, id := range order {
		if len(files[id]) == 1 {
			continue
		}
		what := id.kind
		if dec == nil || len(dec.sources) == 0 {
			what = fmt.Sprintf("%s %q", id.kind, id.name)
		}
		return fmt.Sprintf("spec.targetNamespace %q gives two objects one identity, %s: in %s",
			namespace, what, strings.Join(files[id], " and "))
	}
	return ""
}

// treeOf is the request's files in the order of their paths, with the kustomization kustomize-controller generates when
// dir has none. It is empty when that leaves nothing to build.
func treeOf(files map[string][]byte, dir string) ([]manifestedit.FileContent, error) {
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

	return tree, nil
}

// inNamespace is tree with the kustomization of dir putting every object in namespace, as kustomize-controller
// writes spec.targetNamespace into it. A kustomization that does not parse is left for kustomize to refuse.
func inNamespace(tree []manifestedit.FileContent, dir, namespace string) ([]manifestedit.FileContent, error) {
	if namespace == "" {
		return tree, nil
	}
	tree = slices.Clone(tree)
	for i, f := range tree {
		var kustomization map[string]any
		if !isKustomizationOf(dir, f.Path) || yaml.Unmarshal(f.Content, &kustomization) != nil {
			continue
		}
		if kustomization == nil {
			kustomization = map[string]any{}
		}
		kustomization["namespace"] = namespace
		content, err := yaml.Marshal(kustomization)
		if err != nil {
			return nil, err
		}
		tree[i].Content = content
	}
	return tree, nil
}

// normalized are the rendered objects as kustomize-controller normalizes them.
func normalized(rendered []manifestanalyzer.RenderedEvidence, dec *decryptor) ([]*unstructured.Unstructured, error) {
	objects := make([]*unstructured.Unstructured, 0, len(rendered))
	for _, r := range rendered {
		if err := normalize.UnstructuredList([]*unstructured.Unstructured{r.Object}); err != nil {
			if dec.holds(r.Object) {
				err = fmt.Errorf("%s: what was decrypted is no valid %s", in(fileOf(r), r.Object), r.Object.GetKind())
			}
			return nil, err
		}
		utils.RemoveCABundleFromCRD(r.Object)
		objects = append(objects, r.Object)
	}
	return objects, nil
}

// openObjects decrypts the objects that are encrypted, and refuses those that still are.
func openObjects(ctx context.Context, rendered []manifestanalyzer.RenderedEvidence, dec *decryptor) error {
	var errs []error
	for _, r := range rendered {
		err := dec.decryptObject(ctx, r.Object, fileOf(r))
		if err == nil && isEncrypted(r.Object) && !decryptDisabled(r.Object) {
			err = fmt.Errorf("%s: %w", in(fileOf(r), r.Object), errEncrypted)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// fileOf is the file a rendered object came from: its own, or the kustomization that generated it.
func fileOf(r manifestanalyzer.RenderedEvidence) string {
	if r.OriginPath != "" {
		return r.OriginPath
	}
	return r.GeneratedBy.ConfiguredIn
}

func render(tree []manifestedit.FileContent, dir string) ([]manifestanalyzer.RenderedEvidence, error) {
	buildMu.Lock()
	defer buildMu.Unlock()
	return manifestanalyzer.NewTreeRenderer(tree, manifestanalyzer.TreeRenderOptions{}).RenderWith(dir, nil)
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
var errEncrypted = errors.New("encrypted with SOPS, and this FolderApplier has no spec.decryption")
