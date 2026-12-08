// SPDX-License-Identifier: Apache-2.0

package manifestedit

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kustomization override sections the editor accepts. The editor is the mechanism half of the
// images/replicas edit-through: it updates the scalar value of a field that ALREADY EXISTS on an
// entry that ALREADY EXISTS, and nothing else — it never adds or removes entries, keys, or files.
const (
	KustomizationSectionImages   = "images"
	KustomizationSectionReplicas = "replicas"
)

// KustomizationEdit sets one existing scalar field on one existing entry of a
// kustomization.yaml override section. EntryIndex pins the exact entry (two
// entries may share a name and kustomize applies them in order); EntryName is
// re-verified against it so a drifted file is skipped, never mis-edited.
type KustomizationEdit struct {
	// Section is KustomizationSectionImages or KustomizationSectionReplicas.
	Section string
	// EntryIndex is the entry's position within the section sequence.
	EntryIndex int
	// EntryName is the entry's name: value, verified against EntryIndex.
	EntryName string
	// Field is the scalar key to update: newName/newTag/digest, or count.
	Field string
	// Value is the new scalar value; for count it is a decimal integer.
	Value string
}

// locateKustomizationDocument finds and decodes the sole document in a
// single-document kustomization.yaml, ready for an editor to mutate root in place.
// ok is false when the file cannot be safely edited — a multi-document file,
// unparseable YAML, an empty document, or a non-mapping document — in which case
// reason names why, for the caller's skip diagnostic.
func locateKustomizationDocument(
	path string,
	content []byte,
) ([]rawDoc, int, *yaml.Node, string, bool) {
	if DocumentCount(content) != 1 {
		return nil, -1, nil, fmt.Sprintf("kustomization %s is not a single-document file", path), false
	}
	docs := splitDocuments(string(content))
	idx := -1
	for i, d := range docs {
		if !isBlankLine(d.body) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, -1, nil, fmt.Sprintf("kustomization %s holds no document", path), false
	}
	decoded, empty, err := decodeDoc(docs[idx].body)
	if err != nil || empty || decoded.Kind != yaml.MappingNode {
		return nil, -1, nil, fmt.Sprintf("kustomization %s is not an editable mapping document", path), false
	}
	return docs, idx, decoded, "", true
}

// PatchKustomization applies the edits to a single-document kustomization file,
// preserving comments, key order, and framing exactly as the manifest patch path
// does. All-or-nothing: any edit that cannot be applied (multi-document file,
// unparseable YAML, missing section/entry/field, a name mismatch at the pinned
// index) skips the whole call and returns the original content with a
// diagnostic — the writer must never guess inside a build directive.
func PatchKustomization(path string, content []byte, edits []KustomizationEdit) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body
	for _, e := range edits {
		if err := applyKustomizationEdit(root, e); err != nil {
			return skip("kustomization %s: %v", path, err)
		}
	}

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// applyKustomizationEdit updates one scalar in place, or reports why it cannot.
func applyKustomizationEdit(root *yaml.Node, e KustomizationEdit) error {
	section := nodeMapGet(root, e.Section)
	if section == nil || section.Kind != yaml.SequenceNode {
		return fmt.Errorf("no %s sequence", e.Section)
	}
	if e.EntryIndex < 0 || e.EntryIndex >= len(section.Content) {
		return fmt.Errorf("%s entry %d out of range", e.Section, e.EntryIndex)
	}
	item := section.Content[e.EntryIndex]
	if item.Kind != yaml.MappingNode {
		return fmt.Errorf("%s entry %d is not a mapping", e.Section, e.EntryIndex)
	}
	name := nodeMapGet(item, "name")
	if name == nil || name.Value != e.EntryName {
		return fmt.Errorf("%s entry %d is not named %q", e.Section, e.EntryIndex, e.EntryName)
	}
	field := nodeMapGet(item, e.Field)
	if field == nil || field.Kind != yaml.ScalarNode {
		return fmt.Errorf("%s entry %q has no scalar field %s", e.Section, e.EntryName, e.Field)
	}
	setOverrideScalar(field, e)
	return nil
}

// AppendKustomizationResource adds one entry to an existing kustomization.yaml's
// resources: sequence — the mechanism half of the "add to the right kustomize
// file" (docs/layout/new-file-placement-rules.md): a
// new sibling file placed inside a kustomize-governed directory must also be named
// in that directory's resources: list, or kustomize never renders it.
//
// It is idempotent: if entry already appears in the sequence, the call is a no-op
// (EditNoChange), never a duplicate append. All-or-nothing like PatchKustomization:
// a multi-document file, unparseable YAML, or a document with no existing
// resources: sequence skips the whole call with a diagnostic — the writer never
// invents a resources: key that is not already there, mirroring the edit-through's "never
// creates a kustomization file" boundary one level down (never creates a
// resources: section either).
func AppendKustomizationResource(path string, content []byte, entry string) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body

	section := resourcesSequence(root)
	if section == nil {
		return skip("kustomization %s has no resources sequence", path)
	}
	for _, item := range section.Content {
		if item.Kind == yaml.ScalarNode && strings.TrimSpace(item.Value) == strings.TrimSpace(entry) {
			return EditResult{Content: content, Mode: EditNoChange}, nil
		}
	}
	section.Content = append(section.Content, &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: entry,
	})

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// resourcesSequence is the resources: sequence of a kustomization document, nil when it has none. A
// resources: key with no value, which is what removing its last entry by hand leaves, is the empty
// sequence: it becomes one in place, so an entry can be appended. The key is there; nothing is
// invented.
func resourcesSequence(root *yaml.Node) *yaml.Node {
	section := nodeMapGet(root, "resources")
	switch {
	case isNullNode(section):
		section.Kind, section.Tag, section.Value, section.Style = yaml.SequenceNode, "!!seq", "", 0
		return section
	case section == nil || section.Kind != yaml.SequenceNode:
		return nil
	}
	return section
}

// isNullNode reports whether n is a YAML null: a key with no value, "~" or "null".
func isNullNode(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

// AppendKustomizationOverride AUTHORS a new images:/replicas: override entry in a
// kustomization.yaml — the mechanism half of "edit a specific environment and the override is
// added for you" (docs/design/support-boundary/render-root-scoping.md §4). Unlike
// PatchKustomization, which only updates a scalar on an entry that already exists, this creates
// the entry (and the section sequence, if the kustomization has none yet) so an overlay can
// override a value its base supplies WITHOUT touching the read-only base.
//
// It writes exactly one field beside name:, matching how the writer inverts one changed image
// component or replica count at a time:
//
//	images:   { name: <image name>, newName|newTag|digest: <value> }
//	replicas: { name: <resource name>, count: <value> }
//
// It is idempotent and never duplicates: an entry named name that already sets field to value is
// a no-op (EditNoChange), so a resync re-observing the same live state does not append a second
// entry. All-or-nothing like its siblings: a multi-document file, unparseable YAML, or a
// non-mapping document skips the whole call with a diagnostic. Every proposal it produces is put
// to kustomize by the re-render oracle before it can become a commit, so an entry that would
// over-reach (an images: name shared by another object the overlay did not mean to move) is
// refused there, not written.
func AppendKustomizationOverride(
	path string, content []byte, section, name, field, value string,
) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}
	if section != KustomizationSectionImages && section != KustomizationSectionReplicas {
		return skip("kustomization %s: unknown override section %q", path, section)
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body

	seq := nodeMapGet(root, section)
	if seq != nil && seq.Kind != yaml.SequenceNode {
		return skip("kustomization %s: %s is not a sequence", path, section)
	}
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: section},
			seq)
	}
	if overrideEntryPresent(seq, name, field, value) {
		return EditResult{Content: content, Mode: EditNoChange}, nil // already authored
	}
	seq.Content = append(seq.Content, overrideEntryNode(section, name, field, value))

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// AppendKustomizationPatch adds a path-based `patches:` entry (`{ path: <patchPath> }`) to a
// kustomization.yaml, creating the patches: sequence if it has none — the mechanism half of
// authoring a `$patch: delete` for an object an overlay inherits from its base
// (docs/design/support-boundary/render-root-scoping.md §4). The patch document itself is written
// separately; this only names it so kustomize applies it.
//
// It is idempotent (an entry that already names patchPath is EditNoChange) and all-or-nothing
// like its siblings. The re-render oracle verifies the object actually disappears from the render
// before the flush can commit, so a patch that does not match is refused there, not committed.
func AppendKustomizationPatch(path string, content []byte, patchPath string) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body

	seq := nodeMapGet(root, "patches")
	if seq != nil && seq.Kind != yaml.SequenceNode {
		return skip("kustomization %s: patches is not a sequence", path)
	}
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "patches"}, seq)
	}
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		if p := nodeMapGet(item, "path"); p != nil && strings.TrimSpace(p.Value) == strings.TrimSpace(patchPath) {
			return EditResult{Content: content, Mode: EditNoChange}, nil // already listed
		}
	}
	seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "path"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: patchPath},
	}})

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// RemoveKustomizationPatch removes the path-based `patches:` entry naming patchPath, the inverse of
// AppendKustomizationPatch. It retires an operator-owned `$patch: delete` when the object that
// patch removed from the render comes back.
//
// Idempotent (an entry that is not there is EditNoChange) and all-or-nothing like its siblings. An
// emptied sequence drops the key, since `patches: []` is noise the operator itself introduced.
func RemoveKustomizationPatch(path string, content []byte, patchPath string) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body

	seq := nodeMapGet(root, "patches")
	if seq == nil {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	if seq.Kind != yaml.SequenceNode {
		return skip("kustomization %s: patches is not a sequence", path)
	}
	kept := patchEntriesWithout(seq.Content, patchPath)
	if len(kept) == len(seq.Content) {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	seq.Content = kept
	if len(kept) == 0 {
		nodeMapDelete(root, "patches")
	}

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// patchEntriesWithout returns the patches: items except the path-based entry naming patchPath.
func patchEntriesWithout(items []*yaml.Node, patchPath string) []*yaml.Node {
	kept := make([]*yaml.Node, 0, len(items))
	for _, item := range items {
		if item.Kind == yaml.MappingNode {
			if p := nodeMapGet(item, "path"); p != nil && strings.TrimSpace(p.Value) == strings.TrimSpace(patchPath) {
				continue
			}
		}
		kept = append(kept, item)
	}
	return kept
}

// nodeMapDelete removes key and its value from a mapping node, if present.
func nodeMapDelete(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

// overrideEntryPresent reports whether the sequence already holds an entry named name that sets
// field to value — the idempotency check that keeps a resync from appending a duplicate.
func overrideEntryPresent(seq *yaml.Node, name, field, value string) bool {
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		if n := nodeMapGet(item, "name"); n == nil || n.Value != name {
			continue
		}
		if f := nodeMapGet(item, field); f != nil && f.Value == value {
			return true
		}
	}
	return false
}

// overrideEntryNode builds the `{ name: <name>, <field>: <value> }` mapping for a new override
// entry. count is integer-typed (kustomize's replicas count is an int); image components are
// string-typed and left plain so the encoder can quote a "1.29"-style tag safely.
func overrideEntryNode(section, name, field, value string) *yaml.Node {
	valueNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	if section == KustomizationSectionReplicas && field == "count" {
		valueNode.Tag = "!!int"
	}
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: name},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: field},
		valueNode,
	}}
}

// RemoveKustomizationResource drops one entry from an existing kustomization.yaml's
// resources: sequence. It is AppendKustomizationResource's counterpart, and it exists for
// exactly the reason that one does, read backwards: a file named in resources: that no
// longer exists is a file kustomize refuses to build over —
//
//	accumulating resources ... '/scan/apps/api.yaml' doesn't exist
//
// so deleting a managed document without removing its entry leaves a repository no GitOps
// controller can deploy. Deleting the manifest is only half the delete.
//
// It is idempotent (an entry that is not there is EditNoChange) and all-or-nothing in the
// same way as its sibling: a multi-document file, unparseable YAML, or a document with no
// resources: sequence skips the whole call with a diagnostic rather than inventing structure.
// An emptied sequence is left as an empty sequence — removing the key is not this function's
// call to make.
func RemoveKustomizationResource(path string, content []byte, entry string) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}

	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body

	section := nodeMapGet(root, "resources")
	if isNullNode(section) {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	if section == nil || section.Kind != yaml.SequenceNode {
		return skip("kustomization %s has no resources sequence", path)
	}

	kept := make([]*yaml.Node, 0, len(section.Content))
	removed := false
	for _, item := range section.Content {
		if item.Kind == yaml.ScalarNode && strings.TrimSpace(item.Value) == strings.TrimSpace(entry) {
			removed = true
			continue
		}
		kept = append(kept, item)
	}
	if !removed {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	section.Content = kept

	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// setOverrideScalar writes the new value, keeping the value string-typed for the
// image fields (the encoder quotes "1.29"-style values when the tag is !!str) and
// integer-typed for count. An existing quoting style is kept; other styles reset
// to plain so the encoder can choose safely.
func setOverrideScalar(n *yaml.Node, e KustomizationEdit) {
	n.Value = e.Value
	if e.Field == "count" {
		n.Tag = "!!int"
		n.Style = 0
		return
	}
	n.Tag = "!!str"
	if n.Style != yaml.SingleQuotedStyle && n.Style != yaml.DoubleQuotedStyle {
		n.Style = 0
	}
}

// LiteralEdit is one change to a configMapGenerator entry's literals: list. Remove drops the
// KEY=... item; otherwise the item is set to Value, appended when the entry has none for Key.
type LiteralEdit struct {
	Key    string
	Value  string
	Remove bool
}

// GeneratorEntryID names a configMapGenerator entry by its own name and namespace fields, as
// kustomize names what it generates: two entries may share a name in different namespaces.
type GeneratorEntryID struct {
	Name, Namespace string
}

// EditConfigMapGeneratorLiterals applies literal edits to the configMapGenerator entry id names,
// preserving comments and key order. An item is edited in place, so its position in the list and
// every other item keep their bytes. All-or-nothing like its siblings: an entry the file does not
// hold exactly once skips the whole call with a diagnostic.
func EditConfigMapGeneratorLiterals(
	path string,
	content []byte,
	id GeneratorEntryID,
	edits []LiteralEdit,
) (EditResult, []Diagnostic) {
	return editGeneratorEntry(path, content, id, func(_, seq *yaml.Node, index int) error {
		return applyLiteralEdits(seq.Content[index], edits)
	})
}

// FileSourceEdit is one change to a configMapGenerator entry's files: list. Source is an item as
// the list holds it ("guide.txt", or "key=path"): Remove drops the item that is exactly Source,
// and otherwise Source is appended when the list does not hold it yet.
type FileSourceEdit struct {
	Source string
	Remove bool
}

// EditConfigMapGeneratorFiles applies files: edits to the configMapGenerator entry id names,
// preserving comments and the order of the other items, as EditConfigMapGeneratorLiterals does. An
// emptied files: list drops the key; an entry with none gains one.
func EditConfigMapGeneratorFiles(
	path string,
	content []byte,
	id GeneratorEntryID,
	edits []FileSourceEdit,
) (EditResult, []Diagnostic) {
	return editGeneratorEntry(path, content, id, func(_, seq *yaml.Node, index int) error {
		return applyFileSourceEdits(seq.Content[index], edits)
	})
}

// applyFileSourceEdits applies edits to one entry's files: list.
func applyFileSourceEdits(entry *yaml.Node, edits []FileSourceEdit) error {
	seq := nodeMapGet(entry, "files")
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		entry.Content = append(entry.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "files"}, seq)
	}
	if seq.Kind != yaml.SequenceNode {
		return errors.New("files is not a sequence")
	}
	for _, e := range edits {
		i := slices.IndexFunc(seq.Content, func(n *yaml.Node) bool {
			return n.Kind == yaml.ScalarNode && n.Value == e.Source
		})
		switch {
		case e.Remove && i >= 0:
			removeSequenceItem(seq, i)
		case e.Remove, i >= 0:
		default:
			appendSequenceItem(seq, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Source})
		}
	}
	if len(seq.Content) == 0 {
		nodeMapDelete(entry, "files")
	}
	return nil
}

// RemoveConfigMapGeneratorEntry drops the configMapGenerator entry id names. An emptied
// configMapGenerator: drops the key, as an emptied patches: does.
func RemoveConfigMapGeneratorEntry(path string, content []byte, id GeneratorEntryID) (EditResult, []Diagnostic) {
	return editGeneratorEntry(path, content, id, func(root, seq *yaml.Node, index int) error {
		seq.Content = append(seq.Content[:index], seq.Content[index+1:]...)
		if len(seq.Content) == 0 {
			nodeMapDelete(root, configMapGeneratorKey)
		}
		return nil
	})
}

const configMapGeneratorKey = "configMapGenerator"

// editGeneratorEntry finds the one configMapGenerator entry id names in content as it stands, runs
// edit on it, and re-encodes the kustomization. The entry is found by identity, not by position, so
// an earlier edit of the same file, such as a removed entry before it, cannot point it elsewhere.
func editGeneratorEntry(
	path string,
	content []byte,
	id GeneratorEntryID,
	edit func(root, seq *yaml.Node, index int) error,
) (EditResult, []Diagnostic) {
	skip := func(format string, args ...interface{}) (EditResult, []Diagnostic) {
		return EditResult{Content: content, Mode: EditSkipped},
			[]Diagnostic{diag(DiagWarning, Location{Path: path}, format, args...)}
	}
	docs, idx, root, reason, ok := locateKustomizationDocument(path, content)
	if !ok {
		return skip("%s", reason)
	}
	target := docs[idx].body
	seq := nodeMapGet(root, configMapGeneratorKey)
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return skip("kustomization %s has no configMapGenerator", path)
	}
	index := -1
	for i, entry := range seq.Content {
		if entry.Kind != yaml.MappingNode || scalarField(entry, "name") != id.Name ||
			scalarField(entry, "namespace") != id.Namespace {
			continue
		}
		if index >= 0 {
			return skip("kustomization %s holds more than one configMapGenerator entry %s", path, id)
		}
		index = i
	}
	if index < 0 {
		return skip("kustomization %s holds no configMapGenerator entry %s", path, id)
	}
	if err := edit(root, seq, index); err != nil {
		return skip("kustomization %s: %v", path, err)
	}
	encoded, err := encodeNode(root)
	if err != nil {
		return skip("kustomization %s: re-encode failed: %v", path, err)
	}
	body := reskinDocument(target, string(encoded))
	if body == target {
		return EditResult{Content: content, Mode: EditNoChange}, nil
	}
	docs[idx].body = body
	return EditResult{Content: []byte(joinDocuments(docs)), Mode: EditPatched}, nil
}

// String names the entry in a diagnostic, with its namespace when it has one.
func (id GeneratorEntryID) String() string {
	if id.Namespace == "" {
		return fmt.Sprintf("named %q", id.Name)
	}
	return fmt.Sprintf("named %q in namespace %q", id.Name, id.Namespace)
}

// scalarField is the value of a mapping's scalar field, "" when it has none.
func scalarField(mapping *yaml.Node, key string) string {
	if v := nodeMapGet(mapping, key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

// applyLiteralEdits edits an entry's literals: items, creating the list for a first literal.
func applyLiteralEdits(entry *yaml.Node, edits []LiteralEdit) error {
	seq := nodeMapGet(entry, "literals")
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		entry.Content = append(entry.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "literals"}, seq)
	}
	if seq.Kind != yaml.SequenceNode {
		return errors.New("literals is not a sequence")
	}
	for _, e := range edits {
		i := literalIndex(seq, e.Key)
		switch {
		case e.Remove && i >= 0:
			removeSequenceItem(seq, i)
		case e.Remove:
		case i >= 0:
			item := seq.Content[i]
			item.Value = e.Key + "=" + LiteralValue(e.Value)
			item.Tag = "!!str"
			if item.Style != yaml.SingleQuotedStyle && item.Style != yaml.DoubleQuotedStyle {
				item.Style = 0
			}
		default:
			appendSequenceItem(seq,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Key + "=" + LiteralValue(e.Value)})
		}
	}
	if len(seq.Content) == 0 {
		nodeMapDelete(entry, "literals")
	}
	return nil
}

// appendSequenceItem appends item to seq. A comment below the list belongs to its last item as
// the decoder reads it (a foot comment), so the comment moves to the new last item: otherwise the
// item would land after it, past a blank line.
func appendSequenceItem(seq, item *yaml.Node) {
	if n := len(seq.Content); n > 0 {
		last := seq.Content[n-1]
		item.FootComment, last.FootComment = last.FootComment, ""
	}
	seq.Content = append(seq.Content, item)
}

// removeSequenceItem removes seq.Content[i]. Its own head and line comments go with it; a foot
// comment, which describes what follows the item rather than the item itself, moves to the item
// before it so a comment below the list survives the removal of its last item.
func removeSequenceItem(seq *yaml.Node, i int) {
	removed := seq.Content[i]
	if removed.FootComment != "" && i > 0 {
		prev := seq.Content[i-1]
		prev.FootComment = joinComments(prev.FootComment, removed.FootComment)
	}
	seq.Content = append(seq.Content[:i], seq.Content[i+1:]...)
}

func joinComments(a, b string) string {
	if a == "" {
		return b
	}
	return a + "\n" + b
}

// literalIndex is the position of the KEY=... item for key, or -1.
func literalIndex(seq *yaml.Node, key string) int {
	for i, item := range seq.Content {
		if item.Kind != yaml.ScalarNode {
			continue
		}
		if k, _, found := strings.Cut(item.Value, "="); found && k == key {
			return i
		}
	}
	return -1
}

// LiteralValue is the text after "KEY=" that kustomize reads back as value. kustomize removes one
// pair of matching surrounding quotes from a literal (kv.removeQuotes), so a value that is itself
// quoted is wrapped in the other quote to survive that.
func LiteralValue(value string) string {
	if len(value) < 2 || value[0] != value[len(value)-1] {
		return value
	}
	switch value[0] {
	case '"':
		return "'" + value + "'"
	case '\'':
		return `"` + value + `"`
	default:
		return value
	}
}
