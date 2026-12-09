// SPDX-License-Identifier: Apache-2.0

// builtintypes records the built-in type table manifest-analyzer resolves kinds with offline
// (internal/onboarding/builtin_types.json) from a cluster's discovery. It reads the JSON that
// `manifest-analyzer --mode discovery` prints on stdin and writes the table to stdout:
//
//	go run ./cmd/manifest-analyzer --mode discovery --context k3d-gitops-reverser-test-e2e \
//	  | go run ./hack/builtintypes > internal/onboarding/builtin_types.json
//
// It keeps the types of the groups a plain API server serves: the groups client-go's scheme
// registers, plus apiextensions.k8s.io and apiregistration.k8s.io, which kube-apiserver serves too.
// That drops what a distribution or an add-on adds (k3s's helm.cattle.io, metrics.k8s.io, every
// CRD). It keeps only resources a WatchRule can name: no subresource, and list and watch served.
// Each entry records the group, the kind, the plural, the scope and the versions served, nothing
// about any cluster.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// discoveryDump is the part of `manifest-analyzer --mode discovery` output this reads.
type discoveryDump struct {
	Resources           []*metav1.APIResourceList `json:"resources"`
	FailedGroupVersions map[string]string         `json:"failedGroupVersions,omitempty"`
}

// entry is one row of the table; internal/onboarding reads the same shape.
type entry struct {
	Group      string   `json:"group"`
	Kind       string   `json:"kind"`
	Resource   string   `json:"resource"`
	Namespaced bool     `json:"namespaced"`
	Versions   []string `json:"versions"`
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(in io.Reader, out io.Writer) error {
	var dump discoveryDump
	if err := json.NewDecoder(in).Decode(&dump); err != nil {
		return fmt.Errorf("read discovery: %w", err)
	}
	if len(dump.FailedGroupVersions) > 0 {
		return fmt.Errorf("discovery failed for %d group versions; record from a complete discovery",
			len(dump.FailedGroupVersions))
	}
	rows, err := collect(dump.Resources)
	if err != nil {
		return err
	}
	table := make([]entry, 0, len(rows))
	for _, row := range rows {
		sort.Strings(row.Versions)
		table = append(table, *row)
	}
	sort.Slice(table, func(i, j int) bool {
		if table[i].Group != table[j].Group {
			return table[i].Group < table[j].Group
		}
		return table[i].Kind < table[j].Kind
	})
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(table)
}

// collect keeps one row per group and kind a WatchRule can name, of the built-in groups.
func collect(lists []*metav1.APIResourceList) (map[schema.GroupKind]*entry, error) {
	builtin := builtinGroups()
	rows := map[schema.GroupKind]*entry{}
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			return nil, err
		}
		if !builtin[gv.Group] {
			continue
		}
		for _, r := range list.APIResources {
			if !watchable(r) {
				continue
			}
			key := schema.GroupKind{Group: gv.Group, Kind: r.Kind}
			row, seen := rows[key]
			if !seen {
				row = &entry{Group: gv.Group, Kind: r.Kind, Resource: r.Name, Namespaced: r.Namespaced}
				rows[key] = row
			}
			if row.Resource != r.Name || row.Namespaced != r.Namespaced {
				return nil, fmt.Errorf("%s is served as %q and %q", key, row.Resource, r.Name)
			}
			row.Versions = append(row.Versions, gv.Version)
		}
	}
	return rows, nil
}

// watchable reports a resource a WatchRule can name: not a subresource, with list and watch.
func watchable(r metav1.APIResource) bool {
	return !strings.Contains(r.Name, "/") && slices.Contains(r.Verbs, "list") && slices.Contains(r.Verbs, "watch")
}

// builtinGroups are the groups a plain API server serves.
func builtinGroups() map[string]bool {
	groups := map[string]bool{"apiextensions.k8s.io": true, "apiregistration.k8s.io": true}
	for _, gv := range clientgoscheme.Scheme.PrioritizedVersionsAllGroups() {
		groups[gv.Group] = true
	}
	return groups
}
