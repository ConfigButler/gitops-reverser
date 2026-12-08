// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"errors"
	"fmt"
	"path"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/manifestreport"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// writeGenerated writes a live ConfigMap that a configMapGenerator renders back into the
// generator's input files: a files: source gets the live value as its content, an envs: line is
// edited in place, and a new key of an entry with only files: inputs becomes a file of its own
// (newInputs). manifestanalyzer.PlanGeneratedWrite decides where each key goes; the oracle
// then re-renders the folder and refuses the flush unless the generator produces the live object.
//
// A change with no destination (binaryData, a label, a key with no single input to land in) is
// refused rather than written somewhere else: a new ConfigMap document beside the generator would
// collide with it in the build.
func (wb *writeBatch) writeGenerated(
	ctx context.Context,
	event Event,
	generated []*manifestanalyzer.GeneratedObject,
) (upsertOutcome, error) {
	live := event.Object
	gen := generated[0]
	if len(generated) > 1 {
		return upsertNoChange, generatedRefusal(live, gen.GeneratedIn, fmt.Errorf(
			"%d configMapGenerator entries render an object of this name", len(generated)))
	}
	if wb.writer.isSensitiveIdentifier(event.Identifier) {
		// A generator input is plaintext; a resource the target encrypts must never land in one.
		return upsertNoChange, generatedRefusal(live, gen.GeneratedIn, errors.New(
			"the resource is sensitive, and a generator input is a plaintext file"))
	}

	desired := manifestreport.Project(live)
	// A ConfigMap with no keys left has no data to kustomize, which renders an entry with no inputs
	// without the field: an empty map is the same object (the API server omits it too).
	for _, field := range []string{"data", "binaryData"} {
		if m, found, _ := unstructured.NestedMap(desired.Object, field); found && len(m) == 0 {
			unstructured.RemoveNestedField(desired.Object, field)
		}
	}
	// The same render-fidelity fence a document's edit passes: a ${...} token the input holds that
	// the live object carries expanded was substituted downstream (Flux postBuild), and writing the
	// expansion back into the input is the corruption no re-render can see, since it then matches.
	divergences := manifestanalyzer.RenderTokenDivergences(gen.Rendered.Object, desired.Object)
	if len(divergences) > 0 {
		id := manifestedit.Identity{Kind: desired.GetKind(), Name: desired.GetName()}
		return upsertNoChange, renderFidelityRefusal(
			gen.GeneratedIn, id, &renderFidelityRefusedError{Divergences: divergences})
	}
	writes, err := manifestanalyzer.PlanGeneratedWrite(gen, desired, wb.generatorTree(gen))
	if err != nil {
		return upsertNoChange, generatedRefusal(live, gen.GeneratedIn, err)
	}
	for _, w := range writes {
		wb.buffer(w.Path).current = w.Content
		if w.NewInput {
			if wb.newInputs == nil {
				wb.newInputs = map[string]bool{}
			}
			wb.newInputs[w.Path] = true
		}
		log.FromContext(ctx).Info("Routed live change to configMapGenerator input",
			"kustomization", gen.GeneratedIn, "file", w.Path, "resource", event.Identifier.String(),
			"newFile", w.NewInput, "deleted", w.Content == nil)
	}

	// Declared whether or not this event wrote anything, as for a governed document: an input
	// may be shared with another entry an earlier event already wrote, and only the intent tells
	// the oracle that this object's move is convergence. Governed, because a generated object no
	// render root produces after the write is a contradiction, not a skip.
	wb.intend(manifestanalyzer.WriteIntent{
		SourcePath: gen.GeneratedIn,
		Kind:       desired.GetKind(),
		Name:       desired.GetName(),
		Namespace:  gen.Rendered.GetNamespace(),
		Desired:    desired,
		Governed:   true,
	})
	if len(writes) == 0 {
		return upsertNoChange, nil
	}
	wb.putToKustomize = true
	return upsertUpdated, nil
}

// deleteGenerated mirrors a live delete of an object a configMapGenerator renders; see
// removeGenerated. A delete no generator renders is a no-op.
func (wb *writeBatch) deleteGenerated(ctx context.Context, event Event) error {
	obj := event.Object
	if obj == nil {
		id := event.Identifier
		if id.Group != "" || id.Resource != "configmaps" {
			return nil
		}
		obj = objectNamed(manifestedit.Identity{
			APIVersion: "v1", Kind: "ConfigMap", Namespace: id.Namespace, Name: id.Name,
		})
	}
	_, err := wb.removeGenerated(ctx, event.Identifier, obj, documentDeletedLive)
	return err
}

// removeGenerated takes an object a configMapGenerator renders out of the folder: the entry leaves
// configMapGenerator:, and the input files only it reads are deleted, so the next render does not
// bring the object back. The oracle proves the object left the render and nothing else moved. It
// is the one removal the live delete and the resync sweep share, as removeDocument is for a
// document, and it reports whether it removed anything: an object no generator renders, or one
// this batch already removed, is a no-op.
func (wb *writeBatch) removeGenerated(
	ctx context.Context,
	identifier types.ResourceIdentifier,
	obj *unstructured.Unstructured,
	outcome string,
) (bool, error) {
	generated := wb.store.GeneratedObjectsFor(obj)
	switch {
	case len(generated) == 0:
		return false, nil
	case len(generated) > 1:
		return false, generatedRefusal(obj, generated[0].GeneratedIn, fmt.Errorf(
			"%d configMapGenerator entries render an object of this name", len(generated)))
	}
	gen := generated[0]
	if wb.removedGenerated[gen] {
		return false, nil
	}
	writes, err := manifestanalyzer.PlanGeneratedDelete(gen, wb.generatorTree(gen))
	if err != nil {
		return false, generatedRefusal(obj, gen.GeneratedIn, err)
	}
	for _, w := range writes {
		buf := wb.buffer(w.Path)
		buf.current = w.Content
		if w.Path == gen.GeneratedIn {
			wb.recordDocumentRemoval(buf)
		}
	}
	if wb.removedGenerated == nil {
		wb.removedGenerated = map[*manifestanalyzer.GeneratedObject]bool{}
	}
	wb.removedGenerated[gen] = true
	wb.intend(manifestanalyzer.WriteIntent{
		SourcePath: gen.GeneratedIn,
		Kind:       obj.GetKind(),
		Name:       obj.GetName(),
		Namespace:  gen.Rendered.GetNamespace(),
		Removed:    true,
	})
	wb.putToKustomize = true
	wb.tallyDocument(identifier, outcome)
	log.FromContext(ctx).Info("Removed configMapGenerator entry for a deleted ConfigMap",
		"kustomization", gen.GeneratedIn, "files", len(writes)-1, "resource", identifier.String())
	return true, nil
}

// ignoredFile names what leaves a file of the tree out of the folder's scan, as the scan decided
// (renderScopeResult.ignored), and "" for a file the scan reads or one this batch adds to a
// generator's files:, which is an input from the moment it is planned: the render after the write
// reads it.
func (wb *writeBatch) ignoredFile(file string) string {
	if wb.scanIgnored == nil {
		return ""
	}
	if rel := relUnder(wb.renderBase, file); wb.newInputs[rel] && pathWithin(file, wb.renderBase) {
		return ""
	}
	return wb.scanIgnored(file)
}

// generatorTree is what a write of gen's entry reads of the tree: the batch's bytes, what else reads an
// input, and which paths the tree holds.
func (wb *writeBatch) generatorTree(gen *manifestanalyzer.GeneratedObject) manifestanalyzer.GeneratorTree {
	return manifestanalyzer.GeneratorTree{
		WriteScope: wb.writeSubdir,
		Read:       wb.currentContent,
		Shared:     wb.inputSharedBeyond(gen),
		Occupied:   wb.occupied,
	}
}

// occupied reports a path, keyed relative to the render anchor, that the batch has written or the
// tree holds: a file the scan reads or ignores, one the graph cannot hold, a link, or a folder. Nil
// view: every path, so no new file is planned blind.
func (wb *writeBatch) occupied(rel string) bool {
	if b, ok := wb.buffers[rel]; ok && b.current != nil {
		return true
	}
	if _, ok := wb.contentByPath[rel]; ok {
		return true
	}
	if wb.view == nil {
		return true
	}
	return wb.view.holds(cleanSlash(path.Join(wb.renderBase, rel)))
}

// inputSharedBeyond reports, for an input of gen's entry keyed relative to the render anchor, a file
// something else in the tree reads (depgraph.Graph.ReadersOf): another generator entry, a build
// under a field of its own, a release. A delete of gen keeps such a file.
func (wb *writeBatch) inputSharedBeyond(gen *manifestanalyzer.GeneratedObject) func(string) bool {
	if gen.Entry == nil || wb.view == nil {
		return func(string) bool { return true } // nothing proves the file is the entry's alone
	}
	own := depgraph.GeneratorNode(path.Join(wb.renderBase, path.Dir(gen.Entry.KustomizationPath)), "ConfigMap",
		gen.Entry.Namespace, gen.Entry.Name)
	return func(rel string) bool {
		for _, r := range wb.view.graph.ReadersOf(cleanSlash(path.Join(wb.renderBase, rel))) {
			if r.Node != own {
				return true
			}
		}
		return false
	}
}

// objectNamed is a bodiless object with the given identity, enough to look a generated object up.
func objectNamed(id manifestedit.Identity) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(id.APIVersion)
	obj.SetKind(id.Kind)
	obj.SetNamespace(id.Namespace)
	obj.SetName(id.Name)
	return obj
}

// generatedRefusal reports a generated object the writer cannot write back, as the write-boundary
// refusal every unplaceable edit surfaces as, naming the object and the kustomization.
func generatedRefusal(obj *unstructured.Unstructured, kustomization string, err error) error {
	return &manifestanalyzer.AcceptanceRefusedError{
		Issues: []manifestanalyzer.AcceptanceIssue{{
			Kind: manifestanalyzer.IssueUnplaceableEdit,
			Path: kustomization,
			// Not solvable from either side: the change itself has nowhere to land.
			Solvable: false,
			Message: fmt.Sprintf("%s/%s generated in %s: %v",
				obj.GetKind(), obj.GetName(), kustomization, err),
		}},
	}
}

// currentContent is a file's bytes as the batch has left them so far, without hydrating a buffer
// for it.
func (wb *writeBatch) currentContent(rel string) ([]byte, bool) {
	if b, ok := wb.buffers[rel]; ok {
		return b.current, b.current != nil
	}
	content, ok := wb.contentByPath[rel]
	return content, ok
}
