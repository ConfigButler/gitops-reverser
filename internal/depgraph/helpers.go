// SPDX-License-Identifier: Apache-2.0

package depgraph

import (
	"encoding/json"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/fluxcd/pkg/envsubst"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/kyaml/openapi"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// Small path and YAML helpers. They are copies of the analyzer's, kept here so that the graph
// reaches the analyzer only through its exported renderer.

func contentByPath(files []manifestedit.FileContent) map[string][]byte {
	out := make(map[string][]byte, len(files))
	for _, f := range files {
		out[filepathToSlash(f.Path)] = f.Content
	}
	return out
}

func filepathToSlash(p string) string { return strings.ReplaceAll(p, "\\", "/") }

// slashDir is the directory of a slash path, "." at the root.
func slashDir(p string) string {
	dir := path.Dir(filepathToSlash(p))
	if dir == "/" || dir == "" {
		return "."
	}
	return dir
}

func isYAMLPath(p string) bool {
	ext := path.Ext(p)
	return ext == ".yaml" || ext == ".yml"
}

// isManifestPath reports a file the graph reads documents from: YAML, and JSON, which kustomize
// resources and Argo CD directory sources read as well. Each reader still applies its own
// rule: Flux's generated kustomization takes only YAML.
func isManifestPath(p string) bool {
	return manifestanalyzer.MayHoldManifests(p)
}

func isKustomizationFile(p string) bool {
	base := path.Base(filepathToSlash(p))
	return base == "kustomization.yaml" || base == "kustomization.yml"
}

// groupOf is the API group of an apiVersion: "" for the core group ("v1").
func groupOf(apiVersion string) string {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		return ""
	}
	return group
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// copyObject copies an object through JSON: a rendered object can hold Go ints, which the
// unstructured deep copy refuses.
func copyObject(obj map[string]any) map[string]any {
	raw, err := json.Marshal(obj)
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// canonicalJSON is a value as JSON with sorted keys: equal values give equal strings.
func canonicalJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unmarshalable: " + err.Error()
	}
	return string(raw)
}

func yamlOf(obj *unstructured.Unstructured) []byte {
	raw, err := yaml.Marshal(obj.Object)
	if err != nil {
		return nil
	}
	return raw
}

// substitutionText is the text Flux's substitution runs over for one object, or nil when no key or
// string of it holds a "$": such text goes through envsubst unchanged and looks up nothing, so
// the object need not be written out to know that.
func substitutionText(obj *unstructured.Unstructured) []byte {
	if !holdsDollar(obj.Object) {
		return nil
	}
	return yamlOf(obj)
}

// holdsDollar reports whether any key or string in a value holds a "$". Writing a value out as
// YAML adds none, so text without one comes only from a value without one.
func holdsDollar(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.Contains(v, "$")
	case map[string]any:
		for k, item := range v {
			if strings.Contains(k, "$") || holdsDollar(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if holdsDollar(item) {
				return true
			}
		}
	}
	return false
}

// optedOut reports an object that opts out of Flux's post-build substitution.
func optedOut(obj *unstructured.Unstructured) bool {
	const key = "kustomize.toolkit.fluxcd.io/substitute"
	return obj.GetAnnotations()[key] == "disabled" || obj.GetLabels()[key] == "disabled"
}

// namespaced reports whether a namespace transform touches the object: kustomize's own answer,
// which treats a kind its schema does not know as namespaced.
func namespaced(obj *unstructured.Unstructured) bool {
	return !openapi.IsCertainlyClusterScoped(kyaml.TypeMeta{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind()})
}

// substitutionLookups are the variables Flux's substitution looks up in text: Flux's own envsubst
// runs with a mapping that records every name it is asked for. Every argument of an expression is
// evaluated before its variable is looked up, whatever the values, so the set does not depend on
// them: ${a}, ${a:=x}, ${a/b/c}, ${a:1} and ${a:-${b}} are all found, with no pattern of ours to
// fall behind Flux's grammar. ok is false when the text does not parse, and the substitution
// fails.
func substitutionLookups(text []byte) ([]string, bool) {
	if fault(faultTokenPattern) {
		return faultyTokenNames(text), true
	}
	set := map[string]struct{}{}
	_, err := envsubst.Eval(string(text), func(name string) (string, bool) {
		set[name] = struct{}{}
		return "", true
	})
	return sortedKeys(set), err == nil
}

// faultyTokenNames is the pattern the graph once matched variables with: ${name} and its
// defaults, blind to every other expression. Only faultTokenPattern uses it.
func faultyTokenNames(text []byte) []string {
	set := map[string]struct{}{}
	for _, m := range regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:?[-=][^}]*)?\}`).FindAllSubmatch(text, -1) {
		set[string(m[1])] = struct{}{}
	}
	return sortedKeys(set)
}

// substituteVars runs Flux's variable substitution over an object, with Flux's own envsubst. A
// variable vars does not hold becomes empty when complete, as Flux leaves it; otherwise the
// cluster may supply it, and its token is kept.
func substituteVars(
	obj *unstructured.Unstructured,
	vars map[string]string,
	complete bool,
) (*unstructured.Unstructured, bool) {
	raw := yamlOf(obj)
	if raw == nil {
		return nil, false
	}
	out, err := envsubst.Eval(string(raw), func(name string) (string, bool) {
		if v, ok := vars[name]; ok || complete {
			return v, true
		}
		return "${" + name + "}", true
	})
	if err != nil {
		return nil, false
	}
	result := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(out), &result.Object); err != nil {
		return nil, false
	}
	return result, true
}

// Faults are deliberate mistakes the fault test switches on one at a time
// (TestFaultsAreCaught): each must make some test fail, or the tests do not guard the rule the
// fault breaks. Nothing but that test sets them.
const (
	// faultNoConfigurations forgets the kustomization fields a hand-written list once forgot.
	faultNoConfigurations = "no-configurations"
	// faultNoRecordedReads ignores what kustomize recorded reading.
	faultNoRecordedReads = "no-recorded-reads"
	// faultShallowComponents looks for cross-object features one component deep.
	faultShallowComponents = "shallow-components"
	// faultSourceDeclarations never follows a deployer that another deployer applies.
	faultSourceDeclarations = "source-declarations"
	// faultTransformsOnRendered draws a deployer's transforms onto the rendered objects.
	faultTransformsOnRendered = "transforms-on-rendered"
	// faultNoOpaqueGap leaves opaque output without its gap.
	faultNoOpaqueGap = "no-opaque-gap"
	// faultNoDirectoryProbes ignores the directories a build probed.
	faultNoDirectoryProbes = "no-directory-probes"
	// faultNoForcedSettle lets Settle settle a node whose existence changed.
	faultNoForcedSettle = "no-forced-settle"
	// faultNoEntryPromotion forgets that a deployer's parent decides whether it is an entry.
	faultNoEntryPromotion = "no-entry-promotion"
	// faultNoEntryReads forgets that a build decides whether a deployer document is an entry.
	faultNoEntryReads = "no-entry-reads"
	// faultNoGeneratedSet treats a generated kustomization's members as unrelated objects.
	faultNoGeneratedSet = "no-generated-set"
	// faultNoRenderTargetStatus forgets that an included build's outputs exist only as a root.
	faultNoRenderTargetStatus = "no-render-target-status"
	// faultNoWholeFileRouting draws a whole-file read from the file alone, not its documents.
	faultNoWholeFileRouting = "no-whole-file-routing"
	// faultTokenPattern finds substitution variables with a pattern instead of Flux's evaluator.
	faultTokenPattern = "token-pattern"
	// faultNoSubstitutionActivation forgets that substitution runs only when some variable is set.
	faultNoSubstitutionActivation = "no-substitution-activation"
	// faultYAMLOnlyDirectories reads only YAML from an Argo CD directory source.
	faultYAMLOnlyDirectories = "yaml-only-directories"
	// faultPluginPathOnly leaves a plugin's or Jsonnet's possible inputs undrawn.
	faultPluginPathOnly = "plugin-path-only"
	// faultNoComponentBuild forgets what a build with appended components reads.
	faultNoComponentBuild = "no-component-build"
	// faultTransformKeyWithoutVars takes over what a transform made of an object without comparing the
	// variables it substitutes.
	faultTransformKeyWithoutVars = "transform-key-without-vars"
	// faultDetectedTypeFirst lets what a folder holds win over a source's explicit directory type.
	faultDetectedTypeFirst = "detected-type-first"
	// faultNoTypeFiles forgets that the files whose presence decides a detected type reach the
	// Application's manifest generation.
	faultNoTypeFiles = "no-type-files"
	// faultNoGenerationFailure forgets that a directory file that fails or is skipped decides the
	// whole manifest generation.
	faultNoGenerationFailure = "no-generation-failure"
	// faultBaseNameGlob matches a directory include or exclude against the file name, with "*"
	// stopping at "/".
	faultBaseNameGlob = "base-name-glob"
	// faultNoSkipMarker applies an Argo CD directory file that holds the skip-rendering marker.
	faultNoSkipMarker = "no-skip-marker"
	// faultNoMemberFiles reaches a generated kustomization from its members' documents only.
	faultNoMemberFiles = "no-member-files"
	// faultNoForcedChildren lets Settle settle what a deployer deploys when whether the deployer
	// exists changed.
	faultNoForcedChildren = "no-forced-children"
	// faultNoSourceBinding forgets that the source a Flux Kustomization applies from decides
	// whether each object it applies exists.
	faultNoSourceBinding = "no-source-binding"
	// faultNamespaceObjectKept leaves a Namespace object's name alone under a targetNamespace.
	faultNamespaceObjectKept = "namespace-object-kept"
	// faultNoBootstrapEdges forgets that a bootstrap decides how the other deployers of its
	// render target run.
	faultNoBootstrapEdges = "no-bootstrap-edges"
	// faultParsedByPath lets Apply reuse a file's documents by path, without comparing its bytes.
	faultParsedByPath = "parsed-by-path"
	// faultKeepsRemovedFiles lets Apply keep a file the change removed.
	faultKeepsRemovedFiles = "keeps-removed-files"
	// faultFailedReadsComplete treats what a failed build read before its error as all it reads.
	faultFailedReadsComplete = "failed-reads-complete"
	// faultFailedReadsAnywhere lets a failed build count as possibly reading any file of the tree,
	// whatever its kustomizations name.
	faultFailedReadsAnywhere = "failed-reads-anywhere"
	// faultUnparseableDeclaresNothing takes a kustomization that cannot be read or parsed as one
	// that names nothing.
	faultUnparseableDeclaresNothing = "unparseable-declares-nothing"
	// faultEveryGapUnknown makes every gap of the tree an answer's unknown, wherever it is.
	faultEveryGapUnknown = "every-gap-unknown"
	// faultRootsIgnoreGaps answers RootsReached as complete whatever gap the change reaches.
	faultRootsIgnoreGaps = "roots-ignore-gaps"
	// faultSettledRootsIgnoreGaps answers RootsSettled as complete whatever gap the change reaches.
	faultSettledRootsIgnoreGaps = "settled-roots-ignore-gaps"
	// faultUnrecordedLookup records a lookup by kind and name only when it finds something.
	faultUnrecordedLookup = "unrecorded-lookup"
	// faultUnrecordedListing forgets that listing a directory reads which files it holds.
	faultUnrecordedListing = "unrecorded-listing"
	// faultSharedEdgeDropped takes a node or an edge out of the graph when any one of the pieces
	// that draw it goes.
	faultSharedEdgeDropped = "shared-edge-dropped"
	// faultOtherInputsReadNothing takes a generator, transformer or validator configuration, or a
	// Helm chart, a failed build names as reading nothing of its own.
	faultOtherInputsReadNothing = "other-inputs-read-nothing"
	// faultOwnKustomizationUnread forgets that a failed build reads the kustomization file of every
	// build it names, not only the files those kustomizations name.
	faultOwnKustomizationUnread = "own-kustomization-unread"
	// faultMissingNamesNothing takes an entry a failed build names that the tree does not hold as
	// naming nothing.
	faultMissingNamesNothing = "missing-names-nothing"
	// faultEdgeListsInPlace inserts and drops edges in place in every edge list, the ones a graph
	// before the update still holds included.
	faultEdgeListsInPlace = "edge-lists-in-place"
	// faultValueBlind takes a piece over when an input it read changed value, as long as the input
	// has one.
	faultValueBlind = "value-blind"
	// faultAmbiguousReferenceResolved takes the first of several candidates for a reference as the
	// answer, with no gap, even when they differ.
	faultAmbiguousReferenceResolved = "ambiguous-reference-resolved"
	// faultReadScopeRootsOnly reads a GitTarget's read scope from the roots of the tree within its
	// folder alone, missing the folder's own build when a higher root includes it.
	faultReadScopeRootsOnly = "read-scope-roots-only"
	// faultTargetBuildsNotDrawn draws no build of a GitTarget's folder that is not a root of the
	// tree: what its writer renders there is not in the graph.
	faultTargetBuildsNotDrawn = "target-builds-not-drawn"
	// faultBindingIgnoresPath binds every declaration of an applier's name, whatever path the
	// cluster was observed to apply.
	faultBindingIgnoresPath = "binding-ignores-path"
	// faultApplierNodeIgnoresPath draws every observed applier of one name as one node, whatever
	// path each was observed applying, so each binds what the others bind.
	faultApplierNodeIgnoresPath = "applier-node-ignores-path"
	// faultBindingKeepsURL decides whether a bound deployer reads this tree from its source's URL,
	// as an unbound one is decided.
	faultBindingKeepsURL = "binding-keeps-url"
	// faultUnboundComplete answers an applier the tree declares no deployer for as one that
	// applies nothing.
	faultUnboundComplete = "unbound-complete"
	// faultObservedNotDrawn draws nothing for an applier the tree does not declare, whatever its claim
	// read of it.
	faultObservedNotDrawn = "observed-not-drawn"
	// faultBindIgnoresFeedingGaps counts only a bound deployer's own gaps, not those of the builds it
	// applies.
	faultBindIgnoresFeedingGaps = "bind-ignores-feeding-gaps"
	// faultFolderContentByAnyFile takes a folder holding only a kustomization or bootstrap files as
	// one with something to apply.
	faultFolderContentByAnyFile = "folder-content-by-any-file"
	// faultFolderByDeclaration counts a folder that holds a deployer's declaration, or what it
	// reads, as a folder it applies.
	faultFolderByDeclaration = "folder-by-declaration"
	// faultSourcesPredicted predicts a variable a substituteFrom source supplies from the object of
	// that name the tree holds.
	faultSourcesPredicted = "sources-predicted"
	// faultPredictionIgnoresSets predicts an object a deployer applies in a set that fails.
	faultPredictionIgnoresSets = "prediction-ignores-sets"
	// faultTargetIgnoresKustomizations leaves the kustomizations under a GitTarget's folder out of
	// what decides how the writer reads it.
	faultTargetIgnoresKustomizations = "target-ignores-kustomizations"
	// faultNodesUnderSkipsDocuments leaves the documents out of what a change under a folder
	// changes.
	faultNodesUnderSkipsDocuments = "nodes-under-skips-documents"
	// faultScopeWithoutProducers leaves the documents and rendered objects that become what an
	// applier applies out of its apply scope.
	faultScopeWithoutProducers = "scope-without-producers"
	// faultIncomingBeforeOnly binds an applier an incoming change affects in the tree before the
	// change alone.
	faultIncomingBeforeOnly = "incoming-before-only"
	// faultUnheldOnlyWhenReached affects an applier no claim holds only when the change reaches a
	// deployer it binds.
	faultUnheldOnlyWhenReached = "unheld-only-when-reached"
	// faultGeneratorByRenderedName credits a generated object to the entry whose name is the
	// rendered name, whatever renamed it.
	faultGeneratorByRenderedName = "generator-by-rendered-name"
	// faultGeneratorOwnBuildOnly draws a generator's objects only where its own kustomization is the
	// build, missing every overlay that renders them.
	faultGeneratorOwnBuildOnly = "generator-own-build-only"
	// faultSubstituteValuesUnchecked takes a postBuild.substitute value that is not a string as no
	// variable, where Flux fails every object.
	faultSubstituteValuesUnchecked = "substitute-values-unchecked"
)

// The reasons of the gaps that say a kustomization's declaration is not known.
const (
	unparseableKustomization = "unparseable kustomization"
	unreadableContent        = "its content could not be read"
)

//nolint:gochecknoglobals // a test hook: only TestFaultsAreCaught sets it, one fault at a time
var faults = map[string]bool{}

func fault(name string) bool { return faults[name] }
