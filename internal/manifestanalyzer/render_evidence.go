// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// TreeRenderer renders the kustomize builds of one tree and reports the evidence kustomize
// leaves on each object: the file it came from, the generator that made it, the transformers
// that touched it, and which images: and replicas: entries supply its values.
//
// It is the analyzer's renderer seen from outside the package, for a consumer such as the
// dependency graph (internal/depgraph) that must never model kustomize itself. It holds no
// state beyond the tree it was given.
type TreeRenderer struct {
	files []manifestedit.FileContent
	kusts map[string]*kustomizationDoc
	dye   *dyePlan
}

// TreeRenderOptions tune what counts as a build.
type TreeRenderOptions struct {
	// NotABuild reports a file named kustomization.yaml that is not a build directive, such as a
	// Flux Kustomization custom resource saved under that name. Nil treats every such file as
	// a build.
	NotABuild func(path string, content []byte) bool
}

// RenderedEvidence is one rendered object with the provenance kustomize reports for it.
type RenderedEvidence struct {
	// Object is the rendered result: what a GitOps controller applies.
	Object *unstructured.Unstructured
	// OriginPath is the source file kustomize names as the object's origin, relative to the
	// tree root. Empty for a generated object.
	OriginPath string
	// GeneratedIn is the kustomization file whose configMapGenerator produced the
	// object. Empty for an object with an OriginPath.
	GeneratedIn string
	// GeneratedBy is the kustomization file and the builtin generator ("ConfigMapGenerator",
	// "SecretGenerator", "HelmChartInflationGenerator") that made the object. Zero for an object
	// read from a file. An object with neither an OriginPath nor a GeneratedBy has lost its
	// provenance, for example to a patch that removed its annotations.
	GeneratedBy Transformation
	// TransformedBy lists, innermost base first, which kustomization file configured which
	// builtin transformer that touched the object.
	TransformedBy []Transformation
	// Overrides says which images: and replicas: entries supply the object's values. Nil when
	// the build has none, or when the dyed render could not attribute them.
	Overrides *RenderedOverrides
}

// Transformation is one entry of kustomize's transformations annotation.
type Transformation struct {
	// ConfiguredIn is the kustomization file that configured the transformer.
	ConfiguredIn string
	// Kind is the builtin transformer, such as "ImageTagTransformer".
	Kind string
}

// NewTreeRenderer prepares the builds of a tree. Nothing renders until Render is called.
func NewTreeRenderer(files []manifestedit.FileContent, opts TreeRenderOptions) *TreeRenderer {
	kusts := parseKustomizations(files)
	if opts.NotABuild != nil {
		content := contentByPath(files)
		for dir, k := range kusts {
			if opts.NotABuild(k.path, content[k.path]) {
				delete(kusts, dir)
			}
		}
	}
	return &TreeRenderer{files: files, kusts: kusts, dye: planDye(files)}
}

// Builds maps every kustomization directory of the tree to its kustomization file.
func (r *TreeRenderer) Builds() map[string]string {
	out := make(map[string]string, len(r.kusts))
	for dir, k := range r.kusts {
		out[dir] = k.path
	}
	return out
}

// Unmodelled lists the features of the build in dir that the analyzer's writer does not model,
// such as "namePrefix" or "remote-base". Empty for an unknown directory.
func (r *TreeRenderer) Unmodelled(dir string) []string {
	if k, ok := r.kusts[dir]; ok {
		return append([]string(nil), k.features...)
	}
	return nil
}

// RenderTargets lists the directories a build is invoked on: every render root, and every
// kustomization no root reaches. Sorted. A Component is never one: kustomize applies it only
// inside the build that includes it.
func (r *TreeRenderer) RenderTargets() []string {
	content := contentByPath(r.files)
	var out []string
	for _, dir := range renderTargets(r.kusts) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(content[r.kusts[dir].path], &head); err == nil && head.Kind == "Component" {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// Render builds dir and attributes the images: and replicas: values of what it produces.
func (r *TreeRenderer) Render(dir string) ([]RenderedEvidence, error) {
	objects, err := renderRoot(r.files, dir)
	if err != nil {
		return nil, err
	}
	var attribution map[chainKey]*RenderedOverrides
	if len(r.dye.replace) > 0 {
		dyed, dyeErr := renderRootWith(r.files, dir, r.dye.replace)
		attribution = attributeRoot(objects, dyed, dyeErr, r.dye)
	}
	out := evidenceOf(objects)
	for i, o := range objects {
		out[i].Overrides = attribution[renderedKey(o)]
	}
	return out, nil
}

// RenderWith builds dir over a counterfactual tree: replace substitutes content for the paths
// it names. It attributes no overrides. A caller dyes the inputs it wants to trace and reads
// the dye off the result.
func (r *TreeRenderer) RenderWith(dir string, replace map[string][]byte) ([]RenderedEvidence, error) {
	objects, err := renderRootWith(r.files, dir, replace)
	if err != nil {
		return nil, err
	}
	return evidenceOf(objects), nil
}

func evidenceOf(objects []renderedObject) []RenderedEvidence {
	out := make([]RenderedEvidence, len(objects))
	for i, o := range objects {
		out[i] = RenderedEvidence{
			Object:      o.Object,
			OriginPath:  o.OriginPath,
			GeneratedIn: o.GeneratedIn,
			GeneratedBy: Transformation(o.GeneratedBy),
		}
		for _, t := range o.TransformedBy {
			out[i].TransformedBy = append(out[i].TransformedBy, Transformation(t))
		}
	}
	return out
}

// KustomizeEntryPath resolves a kustomization entry (a resources item, a patch path) against the
// kustomization's directory into a clean slash path. Empty when the entry escapes the tree.
func KustomizeEntryPath(dir, entry string) string {
	return cleanJoin(dir, entry)
}

// IsRemoteKustomizeEntry reports whether a resources entry names a remote base, which the
// analyzer never fetches.
func IsRemoteKustomizeEntry(entry string) bool {
	return isRemoteResource(entry)
}

// SplitGeneratorFileSource splits a configMapGenerator files entry ("key=path" or "path") into its
// key and file. ok is false for an entry kustomize would reject.
func SplitGeneratorFileSource(source string) (string, string, bool) {
	return parseFileSource(source)
}
