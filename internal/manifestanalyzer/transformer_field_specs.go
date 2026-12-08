// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"encoding/json"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/kustomize/kyaml/resid"
	"sigs.k8s.io/yaml"
)

// This file says when a builtin transformer that never renames on its own renamed an object all
// the same. kustomize gives each builtin a list of field specs, the paths it writes, and a
// kustomization's configurations: files add to that list. A configuration that lists metadata/name
// under images: makes every images: entry rewrite a name that matches its image name: entry site
// with newName prod-site renames the ConfigMap site to prod-site.
//
// The field specs a transformer uses are those of the kustomization that configures it and of every
// kustomization it builds on: kustomize merges a base's or a component's configuration into the
// including build's (ResAccumulator.MergeAccumulator), never the other way.

// configuredFieldsOf maps each builtin transformer that keeps names with kustomize's own field
// specs, and takes more from a configurations: file, to the fields of that file (kustomize's
// TransformerConfig) it takes them from.
func configuredFieldsOf() map[string][]string {
	return map[string][]string{
		"AnnotationsTransformer":  {"commonAnnotations"},
		"ImageTagTransformer":     {"images"},
		"LabelTransformer":        {"commonLabels", "templateLabels"},
		"NamespaceTransformer":    {"namespace"},
		"ReplicaCountTransformer": {"replicas"},
	}
}

// nameSpecs is, per builtin transformer kind, the configured field specs that write metadata/name.
type nameSpecs map[string]kustypes.FsSlice

// add puts every spec of other into s.
func (s nameSpecs) add(other nameSpecs) {
	for kind, specs := range other {
		s[kind] = append(s[kind], specs...)
	}
}

// selects reports a field spec of kind that writes obj's name, matched the way kustomize's
// fieldspec filter matches a resource: by kind, group and version, each when the spec names it.
func (s nameSpecs) selects(kind string, obj *unstructured.Unstructured) bool {
	group, version := resid.ParseGroupVersion(obj.GetAPIVersion())
	for _, fs := range s[kind] {
		if (fs.Kind == "" || fs.Kind == obj.GetKind()) && (fs.Group == "" || fs.Group == group) &&
			(fs.Version == "" || fs.Version == version) {
			return true
		}
	}
	return false
}

// configuredNameSpecs reads the configurations: of a tree's kustomizations from the filesystem a
// build ran over, each directory once.
type configuredNameSpecs struct {
	kusts map[string]*kustomizationDoc
	fSys  filesys.FileSystem
	byDir map[string]nameSpecs
}

// of is the name-writing field specs the build of the kustomization in dir gives its transformers:
// its own configurations: and those of the directories its resources: and components: include.
func (c *configuredNameSpecs) of(dir string) nameSpecs {
	if specs, done := c.byDir[dir]; done {
		return specs
	}
	specs := nameSpecs{}
	c.byDir[dir] = specs // a cycle reads what is gathered so far; kustomize refuses the build anyway
	doc := c.kusts[dir]
	if doc == nil {
		return specs
	}
	for _, p := range doc.configurations {
		if content, err := c.fSys.ReadFile(path.Join(renderMountPoint, p)); err == nil {
			specs.add(nameSpecsOfConfiguration(content))
		}
	}
	for _, entry := range append(append([]string(nil), doc.resources...), doc.components...) {
		if isRemoteResource(entry) {
			continue
		}
		if sub := cleanJoin(dir, entry); sub != "" && c.kusts[sub] != nil {
			specs.add(c.of(sub))
		}
	}
	return specs
}

// nameSpecsOfConfiguration is the field specs one configurations: file gives the builtins of
// configuredFieldsOf at metadata/name. A file that does not parse gives none: kustomize fails the
// build on it.
func nameSpecsOfConfiguration(content []byte) nameSpecs {
	var fields map[string]json.RawMessage
	if err := yaml.Unmarshal(content, &fields); err != nil {
		return nil
	}
	out := nameSpecs{}
	for kind, keys := range configuredFieldsOf() {
		for _, key := range keys {
			var specs kustypes.FsSlice
			if raw, ok := fields[key]; !ok || json.Unmarshal(raw, &specs) != nil {
				continue
			}
			for _, fs := range specs {
				if strings.Trim(fs.Path, "/") == "metadata/name" {
					out[kind] = append(out[kind], fs)
				}
			}
		}
	}
	return out
}

// markNameWriters sets WritesName on every transformation of the objects a build of rootDir
// produced whose builtin the build's configurations let write the object's name. A transformation
// configured in a component runs over the including build, so the whole build's specs count for it.
func markNameWriters(objects []renderedObject, kusts map[string]*kustomizationDoc, fSys filesys.FileSystem,
	rootDir string,
) {
	specs := &configuredNameSpecs{kusts: kusts, fSys: fSys, byDir: map[string]nameSpecs{}}
	configurable := configuredFieldsOf()
	for i := range objects {
		for j, t := range objects[i].TransformedBy {
			if _, ok := configurable[t.Kind]; !ok {
				continue
			}
			dir := slashDir(t.ConfiguredIn)
			if doc := kusts[dir]; doc != nil && doc.component {
				dir = rootDir
			}
			objects[i].TransformedBy[j].WritesName = specs.of(dir).selects(t.Kind, objects[i].Object)
		}
	}
}
