// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"bytes"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// A Helm chart in a GitTarget's folder is a directory holding a Chart.yaml that parses with
// apiVersion, name and version set. Its files are chart material: the operator never manages,
// writes or places anything into them, they need no ignore pattern, and they are classified before
// the ignore patterns, so naming a chart in them changes nothing. They are scanned for the report:
// each file's role, which templates hold "{{", the keys values.yaml sets and whether a schema is
// present. A chart file that does not parse is a problem in the report, never a refusal. Chart
// membership decides nothing else: whether anything installs the chart, who owns its objects, and
// whether the folder builds are not the scan's to say.

// chartFileName is the file whose presence, parsed, makes a directory a chart.
const chartFileName = "Chart.yaml"

// ChartFileRole is what one file of a chart is, by its path: Helm is an opinionated layout.
type ChartFileRole string

const (
	// ChartRoleMetadata is Chart.yaml or Chart.lock.
	ChartRoleMetadata ChartFileRole = "metadata"
	// ChartRoleValues is the chart's values.yaml, its defaults.
	ChartRoleValues ChartFileRole = "values"
	// ChartRoleSchema is values.schema.json, the input surface the values are validated against.
	ChartRoleSchema ChartFileRole = "schema"
	// ChartRoleCRD is a file under crds/: objects Helm installs without rendering.
	ChartRoleCRD ChartFileRole = "crd"
	// ChartRoleTemplate is a file under templates/ that Helm renders.
	ChartRoleTemplate ChartFileRole = "template"
	// ChartRoleHelper is a templates/_*.tpl helper or templates/NOTES.txt: no output of its own.
	ChartRoleHelper ChartFileRole = "helper"
	// ChartRolePackagedSubchart is a charts/*.tgz archive.
	ChartRolePackagedSubchart ChartFileRole = "packaged-subchart"
	// ChartRoleOther is any other file of the chart, one a template may read with .Files.
	ChartRoleOther ChartFileRole = "other"
)

// ChartSet is the charts of a scanned folder, by directory relative to the scan root. A chart at
// the root itself is not in the set: it is refused (RootChart), since Argo CD renders such a path as
// Helm and the operator's manifests there would never be applied.
type ChartSet struct {
	// dirs are the chart directories, deepest first, so the first that holds a path is its
	// innermost chart.
	dirs []string
	// meta is each chart's parsed Chart.yaml.
	meta map[string]chartMetadata
	// root is set when the scan root itself holds a Chart.yaml that parses.
	root bool
}

// chartMetadata is the part of a Chart.yaml that decides a chart, and names it.
type chartMetadata struct {
	APIVersion string `json:"apiVersion"`
	Name       string `json:"name"`
	Version    string `json:"version"`
}

// FindCharts finds the charts among files, every path slash-separated and relative to the scan
// root. read returns a file's content; a Chart.yaml it cannot read, or that does not parse with
// apiVersion, name and version, makes no chart, and its directory's files are held to the folder's
// rules as any other.
func FindCharts(files []string, read func(string) ([]byte, bool)) *ChartSet {
	set := &ChartSet{meta: map[string]chartMetadata{}}
	for _, f := range files {
		if path.Base(f) != chartFileName {
			continue
		}
		content, ok := read(f)
		if !ok {
			continue
		}
		var meta chartMetadata
		if err := yaml.Unmarshal(content, &meta); err != nil ||
			meta.APIVersion == "" || meta.Name == "" || meta.Version == "" {
			continue
		}
		dir := path.Dir(f)
		if dir == "." {
			set.root = true
			continue
		}
		set.dirs = append(set.dirs, dir)
		set.meta[dir] = meta
	}
	sort.Slice(set.dirs, func(i, j int) bool {
		if a, b := strings.Count(set.dirs[i], "/"), strings.Count(set.dirs[j], "/"); a != b {
			return a > b
		}
		return set.dirs[i] < set.dirs[j]
	})
	return set
}

// RootChart reports whether the scan root itself is a chart.
func (s *ChartSet) RootChart() bool { return s != nil && s.root }

// ChartOf returns the innermost chart that holds rel, a file or directory relative to the scan root.
func (s *ChartSet) ChartOf(rel string) (string, bool) {
	if s == nil {
		return "", false
	}
	for _, dir := range s.dirs {
		if rel == dir || strings.HasPrefix(rel, dir+"/") {
			return dir, true
		}
	}
	return "", false
}

// ChartContent is a chart's file as its report reads it: its content, or why it could not be read.
type ChartContent struct {
	Content []byte
	Err     error
}

// ContentOf is the content of a chart's file, at rel relative to the scan root, for the chart's report
// (ScanCharts): read only for a file whose content the report uses, and empty for the rest, such as a
// packaged subchart.
func (s *ChartSet) ContentOf(rel string, read func() ([]byte, error)) ChartContent {
	dir, ok := s.ChartOf(rel)
	if !ok {
		return ChartContent{}
	}
	switch chartFileRole(strings.TrimPrefix(rel, dir+"/")) {
	case ChartRoleTemplate, ChartRoleValues, ChartRoleSchema:
		content, err := read()
		return ChartContent{Content: content, Err: err}
	case ChartRoleMetadata, ChartRoleCRD, ChartRoleHelper, ChartRolePackagedSubchart, ChartRoleOther:
	}
	return ChartContent{}
}

// Dirs is the chart directories, sorted.
func (s *ChartSet) Dirs() []string {
	if s == nil {
		return nil
	}
	out := append([]string(nil), s.dirs...)
	sort.Strings(out)
	return out
}

// ChartScan is what the scan found in one chart.
type ChartScan struct {
	// Dir is the chart's directory, relative to the scan root.
	Dir string `json:"dir"`
	// Name and Version are the chart's, from its Chart.yaml.
	Name    string `json:"name"`
	Version string `json:"version"`
	// Files are the chart's files, sorted, a subchart's excluded: it is a chart of its own.
	Files []ChartFile `json:"files"`
	// ValuesKeys are the top-level keys values.yaml sets, sorted.
	ValuesKeys []string `json:"valuesKeys,omitempty"`
	// HasSchema says whether the chart has a values.schema.json that parses.
	HasSchema bool `json:"hasSchema"`
	// Problems are the chart files that could not be read or did not parse, each with why. They are reported, never
	// refused: the operator does not use these files.
	Problems []string `json:"problems,omitempty"`
}

// ChartFile is one file of a chart.
type ChartFile struct {
	// Path is the file's path relative to the scan root.
	Path string        `json:"path"`
	Role ChartFileRole `json:"role"`
	// Templated says whether a template holds "{{". Helm interprets every "{{", one in a quoted
	// string or a comment included, so a template without one renders byte for byte as written: its
	// documents are the chart's known output. Set only for a template, and for one that could not be
	// read (ChartScan.Problems names it), which may hold one.
	Templated bool `json:"templated,omitempty"`
}

// ScanCharts reports the charts of set from their files' contents, by path relative to the scan
// root. A file the contents do not hold is listed with its role and nothing read from it.
func ScanCharts(set *ChartSet, contents map[string]ChartContent) []ChartScan {
	if set == nil || len(set.dirs) == 0 {
		return nil
	}
	scans := make(map[string]*ChartScan, len(set.dirs))
	for _, dir := range set.dirs {
		meta := set.meta[dir]
		scans[dir] = &ChartScan{Dir: dir, Name: meta.Name, Version: meta.Version}
	}
	paths := make([]string, 0, len(contents))
	for p := range contents {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		dir, ok := set.ChartOf(p)
		if !ok {
			continue
		}
		scans[dir].add(p, chartFileRole(strings.TrimPrefix(p, dir+"/")), contents[p])
	}
	out := make([]ChartScan, 0, len(scans))
	for _, dir := range set.Dirs() {
		out = append(out, *scans[dir])
	}
	return out
}

// add records one file of the chart, at p with role, from its content.
func (scan *ChartScan) add(p string, role ChartFileRole, read ChartContent) {
	file := ChartFile{Path: p, Role: role}
	if read.Err != nil {
		// What it holds is not known, so nothing says the template renders as written.
		file.Templated = role == ChartRoleTemplate
		scan.Problems = append(scan.Problems, p+": "+read.Err.Error())
		scan.Files = append(scan.Files, file)
		return
	}
	content := read.Content
	switch role {
	case ChartRoleTemplate:
		file.Templated = bytes.Contains(content, []byte("{{"))
	case ChartRoleValues:
		keys, err := valuesKeys(content)
		if err != nil {
			scan.Problems = append(scan.Problems, p+": "+err.Error())
		}
		scan.ValuesKeys = keys
	case ChartRoleSchema:
		var schema map[string]any
		if err := json.Unmarshal(content, &schema); err != nil {
			scan.Problems = append(scan.Problems, p+": "+err.Error())
		} else {
			scan.HasSchema = true
		}
	case ChartRoleMetadata, ChartRoleCRD, ChartRoleHelper, ChartRolePackagedSubchart, ChartRoleOther:
	}
	scan.Files = append(scan.Files, file)
}

// chartFileRole is the role of a file at rel, relative to its chart's directory.
func chartFileRole(rel string) ChartFileRole {
	base := path.Base(rel)
	switch {
	case rel == chartFileName || rel == "Chart.lock":
		return ChartRoleMetadata
	case rel == "values.yaml":
		return ChartRoleValues
	case rel == "values.schema.json":
		return ChartRoleSchema
	case strings.HasPrefix(rel, "crds/"):
		return ChartRoleCRD
	case strings.HasPrefix(rel, "templates/") && (strings.HasPrefix(base, "_") || base == "NOTES.txt"):
		return ChartRoleHelper
	case strings.HasPrefix(rel, "templates/"):
		return ChartRoleTemplate
	case strings.HasPrefix(rel, "charts/") && strings.HasSuffix(base, ".tgz"):
		return ChartRolePackagedSubchart
	default:
		return ChartRoleOther
	}
}

// valuesKeys are the top-level keys a values file sets, sorted. An empty file sets none.
func valuesKeys(content []byte) ([]string, error) {
	var values map[string]any
	if err := yaml.Unmarshal(content, &values); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

// rootChartRefusals refuses a GitTarget path that is itself a chart.
func rootChartRefusals(store *ManifestStore) []AcceptanceIssue {
	if !store.RootChart {
		return nil
	}
	return []AcceptanceIssue{{
		Kind: IssueChartAtRoot,
		Path: chartFileName,
		Message: "the GitTarget path is a Helm chart, or inside one: Argo CD renders a chart's path as Helm, so " +
			"manifests the operator writes there would never be applied; point spec.path at a folder beside the chart",
		Solvable: true,
		Actor:    ActorPlatformOperator,
	}}
}

// ChartDirOf returns the chart of the store's folder that holds rel, relative to spec.path.
func (s *ManifestStore) ChartDirOf(rel string) (string, bool) {
	for _, chart := range s.Charts {
		if rel == chart.Dir || strings.HasPrefix(rel, chart.Dir+"/") {
			return chart.Dir, true
		}
	}
	return "", false
}
