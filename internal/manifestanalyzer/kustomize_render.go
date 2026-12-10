// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/resmap"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
)

// This file renders a kustomize render root with kustomize itself, rather than
// re-implementing its transformers. It is the ground truth the projection is
// checked against: what we believe a folder renders to becomes what the library
// Flux renders with says it renders to.

// The provenance kustomize emits when buildMetadata asks for it. These are the
// reason we need not walk the resources graph ourselves:
//
//	config.kubernetes.io/origin:        path: ../base/deployment.yaml
//	alpha.config.kubernetes.io/transformations:
//	  - configuredIn: ../base/kustomization.yaml
//	    configuredBy: {apiVersion: builtin, kind: ImageTagTransformer}
//
// The first says which source file produced the object. The second says which
// kustomization's transformers RAN over it, in build order — the override chain,
// handed to us by the renderer that applies it. (Ran over, not touched: kustomize
// records a transformer against every object in the build, whether or not it changed
// anything. See chainOf.)
const (
	originAnnotation          = "config.kubernetes.io/origin"
	transformationsAnnotation = "alpha.config.kubernetes.io/transformations"
)

// imageTagTransformer and replicaCountTransformer are the builtin transformers
// behind the two edit-through channels, as kustomize names them in the
// transformations annotation.
const (
	imageTagTransformer     = "ImageTagTransformer"
	replicaCountTransformer = "ReplicaCountTransformer"
)

// errRemoteBase refuses a build whose kustomization reaches outside the repository.
//
// The check must run BEFORE krusty, never inside it: kustomize resolves a remote
// base by shelling out to `git fetch`, and it does so under LoadRestrictionsRootOnly
// and under an in-memory filesystem alike (both measured). No build option turns it
// off, so refusing first is the only thing that keeps "the operator never fetches a
// remote base" true.
var errRemoteBase = errors.New("kustomization reaches a remote base; the operator never fetches one")

// errInvalidImageName refuses a build whose images: entry carries a name kustomize
// cannot compile.
//
// An images: entry's name: is a REGULAR EXPRESSION, not a literal. Up to api v0.21.1
// kustomize compiled it while DISCARDING the compile error (api/internal/image/image.go):
//
//	pattern, _ := regexp.Compile("^" + name + "(:[a-zA-Z0-9_.{}-]*)?(@sha256:...)?$")
//
// and then dereferenced the nil *Regexp, so `- name: "ngin["` PANICKED inside the build.
// v0.21.2 treats an uncompilable name as matching nothing instead. We still refuse it,
// for two reasons. Flux's kustomize-controller (v1.9.6) pins api v0.21.1, so the folder
// does not deploy in production; refusing keeps us in step with what deploys. And an
// entry that silently matches nothing is never what its author meant. Like the
// remote-base check, this one runs before krusty.
var errInvalidImageName = errors.New("images: entry name is not a valid regular expression")

// errBuildPanicked is the net under krusty. errInvalidImageName covered the one panic we
// found; this covers the ones we have not. A build runs library code we do not own over
// bytes we do not control, so a panic there has to become a refused folder — never a
// crashed CLI, and never a GitTarget that panics, requeues and panics again for as long
// as the repository stays as it is (controller-runtime recovers reconciler panics by
// default, which turns a crash into a hot loop, not into safety).
var errBuildPanicked = errors.New("kustomize build panicked")

// imageNamePattern is the pattern kustomize compiles for an images: entry name
// (api/internal/image/image.go). We validate the WHOLE pattern, not the name alone, so
// that what we accept is exactly what kustomize can compile.
func imageNamePattern(name string) string {
	return "^" + name + "(:[a-zA-Z0-9_.{}-]*)?(@[a-zA-Z0-9]+([.+_-][a-zA-Z0-9]+)*:[a-zA-Z0-9_.{}-]*)?$"
}

// renderedObject is one object kustomize produced, with the provenance saying
// where it came from and what shaped it.
type renderedObject struct {
	// Object is the rendered result: what the GitOps controller will apply.
	Object *unstructured.Unstructured
	// OriginPath is the source file that produced it, relative to the scan root.
	// Empty for a generated resource.
	OriginPath string
	// GeneratedIn is the kustomization whose configMapGenerator produced it, relative to the
	// scan root. Empty for every object with an OriginPath, and for one another generator made.
	GeneratedIn string
	// TransformedBy lists the kustomizations whose transformers touched it, in
	// build order (innermost base first) — the override chain, from kustomize.
	TransformedBy []transformation
	// GeneratedBy is the kustomization and the builtin generator that made it, for any
	// generator (configMapGenerator, secretGenerator, helmCharts). Zero for an object read
	// from a file.
	GeneratedBy transformation
	// NamesConfigured says a kustomization of the build declares configurations:
	// (RenderedEvidence.NamesConfigured).
	NamesConfigured bool
}

// transformation is one entry of kustomize's transformations annotation: which
// kustomization configured which builtin transformer.
type transformation struct {
	// ConfiguredIn is the kustomization file, relative to the scan root.
	ConfiguredIn string
	// Kind is the builtin transformer, e.g. "ImageTagTransformer".
	Kind string
}

// renderMountPoint is where the scanned tree is mounted in the in-memory
// filesystem. The whole scan is mounted, not just the render root, so a
// kustomization can read a base beside or below it. This is a READ scope: the
// write jail is enforced in the writer (L1) and is not this function's job.
const renderMountPoint = "/scan"

// renderParsed builds one render root with kustomize and returns every object it produces,
// carrying provenance. rootDir is slash-relative to the tree, which becomes, with replace layered
// over it, an in-memory filesystem, so the build never touches the real disk, never executes a
// plugin, and never reaches the network; kusts are its kustomizations as parseKustomizations reads
// them. It is for a counterfactual tree, one with some files replaced.
func (r *TreeRenderer) renderParsed(
	replace map[string][]byte,
	kusts map[string]*kustomizationDoc,
	rootDir string,
) ([]renderedObject, error) {
	if err := refuseBeforeBuild(kusts, rootDir); err != nil {
		return nil, err
	}
	held, err := renderFilesystem(replacedFiles(r.files(), replace), rootDir)
	if err != nil {
		return nil, err
	}
	fSys := r.filesystem(held, replace)
	if err := fSys.refuseUnreadRoot(rootDir); err != nil {
		return nil, err
	}
	resMap, err := fSys.build(fSys, rootDir)
	if err != nil {
		return nil, err
	}
	objects, err := collectRendered(resMap, rootDir)
	if err == nil {
		markConfiguredFieldSpecs(objects, kusts, rootDir)
	}
	return objects, err
}

// markConfiguredFieldSpecs sets NamesConfigured on every object a build of rootDir produced when a
// kustomization of the build declares configurations:. A configuration can give any builtin a
// metadata/name path (images: at metadata/name renames ConfigMap site to the entry's newName), and
// kustomize merges a base's or a component's configuration into the including build. That includes
// the name reference transformer, which kustomize does not record on the object: a nameReference
// to a Secret at ConfigMap metadata/name renames a ConfigMap with no transformation listed. So the
// mark is on the object, whatever transformations it carries. No other field can write a name: a
// labels: entry's own fields at metadata/name fails the build.
func markConfiguredFieldSpecs(objects []renderedObject, kusts map[string]*kustomizationDoc, rootDir string) {
	if !declaresConfigurations(rootDir, kusts, map[string]bool{}) {
		return
	}
	for i := range objects {
		objects[i].NamesConfigured = true
	}
}

// declaresConfigurations reports a kustomization at dir, or one it includes through resources: or
// components:, that declares configurations:.
func declaresConfigurations(dir string, kusts map[string]*kustomizationDoc, seen map[string]bool) bool {
	doc := kusts[dir]
	if doc == nil || seen[dir] {
		return false
	}
	seen[dir] = true
	if slices.Contains(doc.features, "configurations") {
		return true
	}
	for _, list := range [][]string{doc.resources, doc.components} {
		for _, entry := range list {
			if sub := cleanJoin(dir, entry); sub != "" && declaresConfigurations(sub, kusts, seen) {
				return true
			}
		}
	}
	return false
}

// replacedFiles returns a copy of files with replace layered over it, keyed by slash path.
//
// A replacement for a path the scan does not hold is ignored rather than appended: a
// counterfactual may only perturb files that are actually in the tree kustomize is about
// to build, and inventing one would be a way to render something the repository does not
// contain.
func replacedFiles(files []manifestedit.FileContent, replace map[string][]byte) []manifestedit.FileContent {
	if len(replace) == 0 {
		return files
	}
	out := append([]manifestedit.FileContent(nil), files...)
	for i := range out {
		if content, ok := replace[filepathToSlash(out[i].Path)]; ok {
			out[i].Content = content
		}
	}
	return out
}

// build runs krusty, converting a panic into an error (errBuildPanicked).
//
// LoadRestrictionsNone is what Flux itself builds with, and it is safe here for the same
// reason it is safe there: THE FILESYSTEM IS THE JAIL. The in-memory filesystem contains
// only the scanned tree, so "unrestricted" loading cannot reach the real disk, and a
// remote base is refused before we get here.
//
// RootOnly would be the wrong kind of strict. It forbids loading a FILE from outside the
// render root — `resources: [../shared.yaml]` — which Flux renders happily. We would then
// fail to build a root that deploys in production, see no chain for it, and quietly stop
// enforcing write-fan-in on the file it shares. Refusing to look is not a safety property.
func build(fSys filesys.FileSystem, target string) (_ resmap.ResMap, err error) {
	// On a panic the result is the zero ResMap (nil) and err is what the deferred
	// function leaves here, so only the error needs naming.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errBuildPanicked, r)
		}
	}()
	k := krusty.MakeKustomizer(&krusty.Options{
		LoadRestrictions: kustypes.LoadRestrictionsNone,
		PluginConfig:     kustypes.DisabledPluginConfig(), // no exec, no Go plugins
	})
	return k.Run(fSys, target)
}

// refuseBeforeBuild refuses the build when any kustomization THIS ROOT REACHES is one we
// must not hand to krusty: it declares a remote base (kustomize would fetch it), or an
// images: entry name that is not a valid regular expression (see errInvalidImageName).
//
// Scoping it to the reachable graph is deliberate, and it is both safer and more
// accurate than a scan-wide check: kustomize only loads what it actually reaches,
// so a remote base in an unrelated sibling folder cannot make this build reach the
// network — and refusing on its account would refuse a folder that is perfectly
// renderable.
func refuseBeforeBuild(kusts map[string]*kustomizationDoc, rootDir string) error {
	visited := map[string]struct{}{}
	var walk func(dir string) error
	walk = func(dir string) error {
		if _, seen := visited[dir]; seen {
			return nil
		}
		visited[dir] = struct{}{}
		cur := kusts[dir]
		if cur == nil {
			return nil
		}
		if err := unbuildable(cur); err != nil {
			return err
		}
		for _, entry := range cur.resources {
			target := cleanJoin(dir, entry)
			if target == "" {
				continue
			}
			if _, isKust := kusts[target]; isKust {
				if err := walk(target); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(rootDir)
}

// unbuildable reports why one kustomization must not be handed to krusty, or nil when
// it may be. Both reasons are properties of the BUILD, not of what we can model: a
// kustomization we refuse here is one kustomize would fetch the network for, or crash on.
func unbuildable(k *kustomizationDoc) error {
	if hasRemoteResource(k.resources) {
		return fmt.Errorf("%s: %w", k.path, errRemoteBase)
	}
	for _, img := range k.images {
		if _, err := regexp.Compile(imageNamePattern(img.Name)); err != nil {
			return fmt.Errorf("%s: images[%d].name %q: %w", k.path, img.Index, img.Name, errInvalidImageName)
		}
	}
	return nil
}

// renderFilesystem materialises the scan's files in memory and asks the render root
// for provenance.
func renderFilesystem(files []manifestedit.FileContent, rootDir string) (filesys.FileSystem, error) {
	return treeFilesystem(files, rootDir)
}

// rootWithBuildMetadata is a root kustomization's content asking kustomize for provenance.
func rootWithBuildMetadata(rel string, content []byte) ([]byte, error) {
	var k kustypes.Kustomization
	if err := k.Unmarshal(content); err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	k.FixKustomization()
	out, err := withBuildMetadata(k)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	return out, nil
}

// treeFilesystem writes files into an in-memory filesystem under the render mount point. The
// kustomization files of rootDir ask for provenance; rootDir "" leaves every file as it is.
func treeFilesystem(files []manifestedit.FileContent, rootDir string) (filesys.FileSystem, error) {
	fSys := filesys.MakeFsInMemory()

	for _, f := range files {
		rel := filepathToSlash(f.Path)
		content := f.Content

		// Only the root needs to ask for provenance: the annotations describe the
		// whole build, bases included.
		//
		// The root is matched the way the rest of the analyzer matches one —
		// isKustomizationFile, which accepts kustomization.yml as well. Comparing
		// against the literal "kustomization.yaml" instead left a .yml root building
		// happily with NO buildMetadata: no origin, no transformations, so every
		// object came back with an empty OriginPath and an empty override chain, and
		// a governed image was written into the source manifest for the overlay to
		// shadow straight back.
		if slashDir(rel) == rootDir && isKustomizationFile(rel) {
			var err error
			if content, err = rootWithBuildMetadata(rel, content); err != nil {
				return nil, err
			}
		}
		if err := fSys.WriteFile(path.Join(renderMountPoint, rel), content); err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
	}
	return fSys, nil
}

// withBuildMetadata re-serialises a kustomization with the provenance build
// metadata added. It rewrites only our in-memory render copy; the user's file is
// never touched, so losing their comments here costs nothing.
func withBuildMetadata(k kustypes.Kustomization) ([]byte, error) {
	k.BuildMetadata = []string{kustypes.OriginAnnotations, kustypes.TransformerAnnotations}
	out, err := yaml.Marshal(&k)
	if err != nil {
		return nil, fmt.Errorf("re-serialising kustomization for render: %w", err)
	}
	return out, nil
}

// collectRendered turns kustomize's ResMap into rendered objects, lifting the
// provenance off each one and then stripping it: the annotations are our
// scaffolding, not part of what the folder renders to, and an object carrying them
// would compare unequal to the live object it describes.
func collectRendered(resMap resmap.ResMap, rootDir string) ([]renderedObject, error) {
	out := make([]renderedObject, 0, resMap.Size())
	for _, res := range resMap.Resources() {
		m, err := res.Map()
		if err != nil {
			return nil, fmt.Errorf("reading rendered resource: %w", err)
		}
		jsonNumbers(m)
		obj := &unstructured.Unstructured{Object: m}
		ro := renderedObject{
			Object:        obj,
			OriginPath:    originOf(obj, rootDir),
			GeneratedIn:   configMapGeneratedIn(obj, rootDir),
			TransformedBy: transformationsOf(obj, rootDir),
			GeneratedBy:   generatedBy(obj, rootDir),
		}
		unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", originAnnotation)
		unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", transformationsAnnotation)
		if len(obj.GetAnnotations()) == 0 {
			unstructured.RemoveNestedField(obj.Object, "metadata", "annotations")
		}
		out = append(out, ro)
	}
	return out, nil
}

// jsonNumbers puts the numbers of a map decoded from YAML in the types an unstructured object
// holds, in place: kustomize decodes an integer as a Go int, which DeepCopy and the Nested*Int64
// helpers refuse.
func jsonNumbers(m map[string]interface{}) {
	for k, e := range m {
		m[k] = jsonValue(e)
	}
}

// jsonValue is one decoded value with its numbers as jsonNumbers puts them.
func jsonValue(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		jsonNumbers(t)
		return t
	case []interface{}:
		for i, e := range t {
			t[i] = jsonValue(e)
		}
		return t
	case int:
		return int64(t)
	case int32:
		return int64(t)
	case uint64:
		return float64(t)
	case float32:
		return float64(t)
	default:
		return v
	}
}

// originOf reads the source file an object was rendered from, normalised from
// render-root-relative ("../base/deployment.yaml") to scan-root-relative.
func originOf(obj *unstructured.Unstructured, rootDir string) string {
	raw := obj.GetAnnotations()[originAnnotation]
	if raw == "" {
		return ""
	}
	var origin struct {
		Path string `json:"path"`
	}
	if err := yaml.Unmarshal([]byte(raw), &origin); err != nil || origin.Path == "" {
		return ""
	}
	return path.Clean(path.Join(rootDir, origin.Path))
}

// configMapGeneratedIn reads the kustomization a ConfigMapGenerator ran in, normalised to
// scan-root-relative. kustomize records a generated object's origin as the kustomization and the
// builtin that produced it, not as a file:
//
//	config.kubernetes.io/origin: |
//	  configuredIn: ../base/kustomization.yaml
//	  configuredBy: {apiVersion: builtin, kind: ConfigMapGenerator}
func configMapGeneratedIn(obj *unstructured.Unstructured, rootDir string) string {
	raw := obj.GetAnnotations()[originAnnotation]
	if raw == "" {
		return ""
	}
	var origin struct {
		ConfiguredIn string `json:"configuredIn"`
		ConfiguredBy struct {
			Kind string `json:"kind"`
		} `json:"configuredBy"`
	}
	if err := yaml.Unmarshal([]byte(raw), &origin); err != nil ||
		origin.ConfiguredIn == "" || origin.ConfiguredBy.Kind != configMapGeneratorKind {
		return ""
	}
	return path.Clean(path.Join(rootDir, origin.ConfiguredIn))
}

// generatedBy reads which kustomization and which builtin generator made an object, for any
// generator. Zero when the object was read from a file.
//
// Only a builtin named "...Generator" counts. Measured: when a patch removes an object's
// annotations, kustomize writes a new origin naming the kustomization and "PatchTransformer";
// that object was read from a file and has lost its provenance, it was not generated.
func generatedBy(obj *unstructured.Unstructured, rootDir string) transformation {
	raw := obj.GetAnnotations()[originAnnotation]
	if raw == "" {
		return transformation{}
	}
	var origin struct {
		ConfiguredIn string `json:"configuredIn"`
		ConfiguredBy struct {
			Kind string `json:"kind"`
		} `json:"configuredBy"`
	}
	if err := yaml.Unmarshal([]byte(raw), &origin); err != nil || origin.ConfiguredIn == "" ||
		!strings.HasSuffix(origin.ConfiguredBy.Kind, "Generator") {
		return transformation{}
	}
	return transformation{
		ConfiguredIn: path.Clean(path.Join(rootDir, origin.ConfiguredIn)),
		Kind:         origin.ConfiguredBy.Kind,
	}
}

// configMapGeneratorKind is the builtin behind configMapGenerator:, as kustomize names it in a
// generated object's origin.
const configMapGeneratorKind = "ConfigMapGenerator"

// sourceKey is the file the object is attributed to: its origin file, or the kustomization whose
// generator produced it. A kustomization is never a resource's origin, so the two cannot collide.
func (ro renderedObject) sourceKey() string {
	if ro.OriginPath != "" {
		return ro.OriginPath
	}
	return ro.GeneratedIn
}

// transformationsOf reads the ordered transformer chain kustomize applied, so the
// writer knows which kustomizations govern this object and in what order.
func transformationsOf(obj *unstructured.Unstructured, rootDir string) []transformation {
	raw := obj.GetAnnotations()[transformationsAnnotation]
	if raw == "" {
		return nil
	}
	var entries []struct {
		ConfiguredIn string `json:"configuredIn"`
		ConfiguredBy struct {
			Kind string `json:"kind"`
		} `json:"configuredBy"`
	}
	if err := yaml.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	out := make([]transformation, 0, len(entries))
	for _, e := range entries {
		if e.ConfiguredIn == "" {
			continue
		}
		out = append(out, transformation{
			ConfiguredIn: path.Clean(path.Join(rootDir, e.ConfiguredIn)),
			Kind:         e.ConfiguredBy.Kind,
		})
	}
	return out
}
