// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
)

// This file is the one rule that says which generator entry rendered an object. The writer asks it
// to route a live edit into the entry's inputs, and the dependency graph asks it to draw which
// entry fills which object.
//
// kustomize names the kustomization and the builtin that generated an object (its origin), never
// the entry, so the entry is found by the object's name, and the name proves the entry only when
// it allows no other. Under namePrefix: prod-, entries site and prod-site render prod-site and
// prod-prod-site: the object prod-site comes from site, and a match by rendered name alone credits
// prod-site.

// GeneratorCandidate is one entry of a kustomization's configMapGenerator or secretGenerator, as
// GeneratorEntryOf matches it.
type GeneratorCandidate struct {
	// Name and Namespace are the entry's own fields.
	Name, Namespace string
	// Hashed says kustomize appends the content hash to the name: neither the entry's options nor
	// the kustomization's generatorOptions disable it.
	Hashed bool
	// Creates says the entry makes an object of its own (behavior create, or none).
	Creates bool
	// Replaces says the entry has behavior replace: its object takes the place of one a base made,
	// under the base object's name, and carries this kustomization as its origin, as a created one
	// does. An entry with behavior merge keeps the base object's origin
	// (kustomize's resWrangler.appendReplaceOrMerge), so the base's entry stays the one that made it.
	Replaces bool
}

// makes reports an entry whose object carries its kustomization as the origin: one it creates, or
// one it replaces.
func (c GeneratorCandidate) makes() bool { return c.Creates || c.Replaces }

// GeneratorCandidateOf is an entry of a generator field as GeneratorEntryOf matches it. global is
// the kustomization's generatorOptions, nil when it has none.
func GeneratorCandidateOf(args kustypes.GeneratorArgs, global *kustypes.GeneratorOptions) GeneratorCandidate {
	// kustomize ORs the two (types.MergeGlobalOptionsIntoLocal): either one disables the hash.
	hashOff := (global != nil && global.DisableNameSuffixHash) ||
		(args.Options != nil && args.Options.DisableNameSuffixHash)
	return GeneratorCandidate{
		Name:      args.Name,
		Namespace: args.Namespace,
		Hashed:    !hashOff,
		Creates:   args.Behavior == "" || args.Behavior == "create",
		Replaces:  args.Behavior == "replace",
	}
}

// GeneratorEntryOf finds the entry of candidates, the entries of the generator field its origin
// names (configMapGenerator for "ConfigMapGenerator", secretGenerator for "SecretGenerator") in
// the kustomization its origin names, that rendered an object, with the transformations kustomize
// recorded on it. ok is false when the render does not prove one entry.
//
// An entry makes the objects whose origin names its kustomization when it creates or replaces one
// (GeneratorCandidate.Replaces). Two rules prove which. The kustomization holds one entry that
// makes an object: it is that one. Or no transformation that may rename touched the object, and
// exactly one making entry's name, with its hash suffix when its hash is on, is the rendered name;
// two such entries of one name are told apart by their own namespace when no transformation set one.
func GeneratorEntryOf(
	candidates []GeneratorCandidate,
	rendered *unstructured.Unstructured,
	transformedBy []Transformation,
) (int, bool) {
	var making []int
	for i, c := range candidates {
		if c.makes() {
			making = append(making, i)
		}
	}
	switch {
	case len(making) == 1:
		return making[0], true
	case len(making) == 0 || mayRename(transformedBy):
		return 0, false
	}
	named := keep(making, func(i int) bool { return renderedNameOf(candidates[i], rendered.GetName()) })
	if len(named) > 1 && !setsNamespace(transformedBy) {
		named = keep(named, func(i int) bool { return candidates[i].Namespace == rendered.GetNamespace() })
	}
	if len(named) == 1 {
		return named[0], true
	}
	return 0, false
}

// keep is the indices of list for which ok holds, in order.
func keep(list []int, ok func(int) bool) []int {
	var out []int
	for _, i := range list {
		if ok(i) {
			out = append(out, i)
		}
	}
	return out
}

// renderedNameOf reports a rendered name the entry gives when nothing renames it: its own name,
// with "-" and kustomize's ten-character content hash after it when its hash is on.
func renderedNameOf(c GeneratorCandidate, name string) bool {
	if !c.Hashed {
		return name == c.Name
	}
	suffix, ok := strings.CutPrefix(name, c.Name+"-")
	return ok && isContentHash(suffix)
}

// contentHashLength is the length of the hash kustomize appends to a generated name.
const contentHashLength = 10

// isContentHash reports a string that can be kustomize's name hash: ten lowercase letters or digits.
func isContentHash(s string) bool {
	if len(s) != contentHashLength {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// mayRename reports a transformation that may have changed an object's name: a builtin that
// renames on its own (a prefix or suffix, a patch, a replacement, a ValueAdd, a plugin), or one
// that does not but whose configured field specs write the name (Transformation.WritesName).
func mayRename(transformedBy []Transformation) bool {
	for _, t := range transformedBy {
		if t.WritesName || !keepsNames(t.Kind) {
			return true
		}
	}
	return false
}

// keepsNames reports a builtin transformer that, with kustomize's own field specs, never writes
// metadata/name.
func keepsNames(kind string) bool {
	switch kind {
	case "AnnotationsTransformer", "ImageTagTransformer", "LabelTransformer", "NamespaceTransformer",
		"ReplicaCountTransformer", "SortOrderTransformer":
		return true
	}
	return false
}

// setsNamespace reports a namespace: transformation, which gives every object one namespace.
func setsNamespace(transformedBy []Transformation) bool {
	for _, t := range transformedBy {
		if t.Kind == "NamespaceTransformer" {
			return true
		}
	}
	return false
}
