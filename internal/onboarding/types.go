// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/git/manifestedit"
	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
)

// builtinTypesJSON is the built-in type table: the types a plain API server serves, each with its
// plural and scope, recorded from a cluster's discovery. It says nothing about the cluster a
// GitTarget will mirror. Regenerate it with hack/builtintypes, from a cluster of the Kubernetes
// version the e2e suite runs:
//
//	go run ./cmd/manifest-analyzer --mode discovery --context k3d-gitops-reverser-test-e2e \
//	  | go run ./hack/builtintypes > internal/onboarding/builtin_types.json
//
//go:embed builtin_types.json
var builtinTypesJSON []byte

// TypeSource says where a resource name came from. Each source establishes something different,
// so every answer keeps its own.
type TypeSource string

const (
	// SourceBuiltinTable is the built-in table of the standard types: the plural and the scope,
	// nothing about the connected cluster.
	SourceBuiltinTable TypeSource = "built-in-table"
	// SourceRepositoryCRD is a CustomResourceDefinition the repository holds: its spec.names.plural
	// and spec.scope, nothing about whether a cluster serves it.
	SourceRepositoryCRD TypeSource = "repository-crd"
)

// TypeAnswer is the resource name of one kind the folder holds, or why there is none.
type TypeAnswer struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// Known says a source named the kind. An unknown kind is reported, never guessed.
	Known bool `json:"known"`
	// Resource is the plural a WatchRule names the type by. Empty when not Known.
	Resource   string `json:"resource,omitempty"`
	Namespaced bool   `json:"namespaced,omitempty"`
	// Source names where the answer came from; SourcePath is the CRD's file for a repository CRD,
	// relative to the repository root.
	Source     TypeSource `json:"source,omitempty"`
	SourcePath string     `json:"sourcePath,omitempty"`
	// Reason says why the kind is unknown.
	Reason string `json:"reason,omitempty"`
	// Documents is how many documents of the folder are of this kind.
	Documents int `json:"documents"`
	// Served is what the cluster says of the kind, when the check read one; ServedDetail says more.
	Served       ServedAnswer `json:"served,omitempty"`
	ServedDetail string       `json:"servedDetail,omitempty"`
}

// typeEntry is one row of the built-in table, or one CRD of the repository.
type typeEntry struct {
	Group      string   `json:"group"`
	Kind       string   `json:"kind"`
	Resource   string   `json:"resource"`
	Namespaced bool     `json:"namespaced"`
	Versions   []string `json:"versions"`
	// path is the CRD's file, for a repository CRD.
	path string
}

// typeResolver resolves kinds from the built-in table and the repository's CRDs. It never
// pluralizes a kind it was not told about.
type typeResolver struct {
	builtin map[schema.GroupKind]typeEntry
	crds    map[schema.GroupKind][]typeEntry
	// cluster is the cluster the check read, nil offline: it says what is served, and names a kind
	// no offline source does.
	cluster *clusterView
}

// newTypeResolver reads the built-in table and every CRD under the repository root repo.
func newTypeResolver(repo fs.FS) (*typeResolver, error) {
	var table []typeEntry
	if err := json.Unmarshal(builtinTypesJSON, &table); err != nil {
		return nil, fmt.Errorf("read the built-in type table: %w", err)
	}
	r := &typeResolver{builtin: map[schema.GroupKind]typeEntry{}, crds: map[schema.GroupKind][]typeEntry{}}
	for _, e := range table {
		r.builtin[schema.GroupKind{Group: e.Group, Kind: e.Kind}] = e
	}
	if repo != nil {
		for _, e := range repositoryCRDs(repo) {
			gk := schema.GroupKind{Group: e.Group, Kind: e.Kind}
			r.crds[gk] = append(r.crds[gk], e)
		}
	}
	return r, nil
}

// resolve answers one apiVersion and kind: offline, then what the cluster says of it.
func (r *typeResolver) resolve(apiVersion, kind string) TypeAnswer {
	answer := r.resolveOffline(apiVersion, kind)
	if r.cluster != nil {
		r.cluster.annotate(&answer)
	}
	return answer
}

// resolveOffline answers one apiVersion and kind from the built-in table and the repository's CRDs.
func (r *typeResolver) resolveOffline(apiVersion, kind string) TypeAnswer {
	answer := TypeAnswer{APIVersion: apiVersion, Kind: kind}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		answer.Reason = fmt.Sprintf("apiVersion %q does not parse", apiVersion)
		return answer
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: kind}
	if e, ok := r.builtin[gk]; ok {
		answer.Known, answer.Resource, answer.Namespaced, answer.Source = true, e.Resource, e.Namespaced, SourceBuiltinTable
		return answer
	}
	defs := r.crds[gk]
	if len(defs) == 0 {
		answer.Reason = "neither the built-in table nor a CRD in the repository names this kind"
		return answer
	}
	for _, d := range defs[1:] {
		if d.Resource != defs[0].Resource || d.Namespaced != defs[0].Namespaced {
			answer.Reason = fmt.Sprintf(
				"the CRDs in %s and %s disagree on its resource name or scope",
				defs[0].path,
				d.path,
			)
			return answer
		}
	}
	answer.Known, answer.Resource, answer.Namespaced = true, defs[0].Resource, defs[0].Namespaced
	answer.Source, answer.SourcePath = SourceRepositoryCRD, defs[0].path
	return answer
}

// knowsResource reports whether some known type, in one of groups (nil or "*" for any), has the
// plural resource.
func (r *typeResolver) knowsResource(resource string, groups []string) bool {
	matches := func(e typeEntry) bool {
		return strings.EqualFold(e.Resource, resource) && groupAllowed(groups, e.Group)
	}
	if r.cluster != nil && r.cluster.knowsResource(resource, groups) {
		return true
	}
	for _, e := range r.builtin {
		if matches(e) {
			return true
		}
	}
	for _, defs := range r.crds {
		for _, e := range defs {
			if matches(e) {
				return true
			}
		}
	}
	return false
}

// groupAllowed reports whether a rule item's apiGroups admit group: omitted admits every group (the
// cluster then requires one group to serve the name), and "*" admits every group.
func groupAllowed(groups []string, group string) bool {
	if len(groups) == 0 {
		return true
	}
	for _, g := range groups {
		if g == "*" || g == group {
			return true
		}
	}
	return false
}

// crdDocument is the part of a CustomResourceDefinition the resolver reads.
type crdDocument struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Group string `json:"group"`
		Names struct {
			Kind   string `json:"kind"`
			Plural string `json:"plural"`
		} `json:"names"`
		Scope    string `json:"scope"`
		Versions []struct {
			Name string `json:"name"`
		} `json:"versions"`
	} `json:"spec"`
}

// repositoryCRDs reads every CustomResourceDefinition in the YAML files of repo, sorted by path. The
// walk follows no link and skips Git metadata; a file that does not parse is skipped, since another
// check reports it where it matters.
func repositoryCRDs(repo fs.FS) []typeEntry {
	var out []typeEntry
	_ = fs.WalkDir(repo, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable entry names no CRD; the walk goes on
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || (path.Ext(p) != ".yaml" && path.Ext(p) != ".yml") {
			return nil
		}
		content, readErr := manifestanalyzer.ReadFileFS(repo, p)
		if readErr != nil || !bytes.Contains(content, []byte("CustomResourceDefinition")) {
			return nil //nolint:nilerr // an unreadable file names no CRD
		}
		for _, body := range manifestedit.DocumentBodies(content) {
			if e, ok := crdEntry(body); ok {
				e.path = p
				out = append(out, e)
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// crdEntry reads one document as a CRD, false when it is not one or names no plural.
func crdEntry(body []byte) (typeEntry, bool) {
	var doc crdDocument
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return typeEntry{}, false
	}
	gv, err := schema.ParseGroupVersion(doc.APIVersion)
	if err != nil || gv.Group != "apiextensions.k8s.io" || doc.Kind != "CustomResourceDefinition" {
		return typeEntry{}, false
	}
	if doc.Spec.Group == "" || doc.Spec.Names.Kind == "" || doc.Spec.Names.Plural == "" {
		return typeEntry{}, false
	}
	e := typeEntry{
		Group:      doc.Spec.Group,
		Kind:       doc.Spec.Names.Kind,
		Resource:   doc.Spec.Names.Plural,
		Namespaced: doc.Spec.Scope != "Cluster",
	}
	for _, v := range doc.Spec.Versions {
		e.Versions = append(e.Versions, v.Name)
	}
	return e, true
}
