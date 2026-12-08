// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"context"
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	chartYAML = "apiVersion: v2\nname: frontend\nversion: 1.2.3\n"
	// staticTemplate renders as written: it holds no "{{".
	staticTemplate = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: static\ndata:\n  k: v\n"
	// quotedActionTemplate holds "{{" only inside a quoted value, which Helm still interprets.
	quotedActionTemplate = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: quoted\ndata:\n" +
		"  k: \"{{ .Values.k }}\"\n"
)

// chartFolder is a GitTarget folder holding manifests beside a local chart.
func chartFolder() fstest.MapFS {
	return fstest.MapFS{
		"deploy.yaml":                         {Data: []byte(deployYAML)},
		"chart/Chart.yaml":                    {Data: []byte(chartYAML)},
		"chart/Chart.lock":                    {Data: []byte("dependencies: []\n")},
		"chart/values.yaml":                   {Data: []byte("replicas: 2\nimage:\n  tag: v1\n")},
		"chart/values.schema.json":            {Data: []byte(`{"type":"object"}`)},
		"chart/.helmignore":                   {Data: []byte("*.bak\n")},
		"chart/crds/widgets.yaml":             {Data: []byte(staticTemplate)},
		"chart/templates/static.yaml":         {Data: []byte(staticTemplate)},
		"chart/templates/quoted.yaml":         {Data: []byte(quotedActionTemplate)},
		"chart/templates/_helpers.tpl":        {Data: []byte("{{- define \"x\" -}}{{- end -}}\n")},
		"chart/templates/NOTES.txt":           {Data: []byte("installed {{ .Release.Name }}\n")},
		"chart/charts/redis-1.0.0.tgz":        {Data: []byte{0x1f, 0x8b}},
		"chart/charts/sub/Chart.yaml":         {Data: []byte("apiVersion: v2\nname: sub\nversion: 0.1.0\n")},
		"chart/charts/sub/templates/svc.yaml": {Data: []byte("kind: Service\nname: {{ .Values.n }}\n")},
	}
}

// TestCharts_AFolderHoldingAChartBesideManifestsIsAccepted: a chart's files are neither managed
// manifests nor foreign content, so a folder that holds one needs no ignore pattern. Today each of
// them refused the folder: Chart.yaml and values.yaml as YAML that is no manifest, every template
// with "{{" as invalid YAML, _helpers.tpl as a foreign file.
func TestCharts_AFolderHoldingAChartBesideManifestsIsAccepted(t *testing.T) {
	scan := collectFiles(chartFolder())
	require.Len(t, scan.YAMLFiles, 1, "only the manifest is managed")
	assert.Equal(t, "deploy.yaml", scan.YAMLFiles[0].Path)
	assert.Empty(t, scan.Foreign)

	store := BuildStore(context.Background(), chartFolder(), nil)
	acc := AcceptStructureOnly(store)
	assert.True(t, acc.Accepted, "issues: %+v", acc.Issues)
}

// TestCharts_EachFileHasTheRoleItsPathGives: Helm is an opinionated layout, so a file's role follows
// from its path. A subchart is a chart of its own, and a template is static only without any "{{",
// one in a quoted value included.
func TestCharts_EachFileHasTheRoleItsPathGives(t *testing.T) {
	scan := collectFiles(chartFolder())
	require.Len(t, scan.Charts, 2)
	chart, sub := scan.Charts[0], scan.Charts[1]
	assert.Equal(t, "chart", chart.Dir)
	assert.Equal(t, "frontend", chart.Name)
	assert.Equal(t, "1.2.3", chart.Version)
	assert.Equal(t, "chart/charts/sub", sub.Dir)

	roles := map[string]ChartFile{}
	for _, f := range chart.Files {
		roles[f.Path] = f
	}
	assert.Equal(t, ChartRoleMetadata, roles["chart/Chart.yaml"].Role)
	assert.Equal(t, ChartRoleMetadata, roles["chart/Chart.lock"].Role)
	assert.Equal(t, ChartRoleValues, roles["chart/values.yaml"].Role)
	assert.Equal(t, ChartRoleSchema, roles["chart/values.schema.json"].Role)
	assert.Equal(t, ChartRoleOther, roles["chart/.helmignore"].Role, "a .helmignore is chart material")
	assert.Equal(t, ChartRoleCRD, roles["chart/crds/widgets.yaml"].Role)
	assert.Equal(t, ChartRoleHelper, roles["chart/templates/_helpers.tpl"].Role)
	assert.Equal(t, ChartRoleHelper, roles["chart/templates/NOTES.txt"].Role)
	assert.Equal(t, ChartRolePackagedSubchart, roles["chart/charts/redis-1.0.0.tgz"].Role)
	assert.NotContains(t, roles, "chart/charts/sub/templates/svc.yaml", "the subchart's files are its own")

	static := roles["chart/templates/static.yaml"]
	assert.Equal(t, ChartRoleTemplate, static.Role)
	assert.False(t, static.Templated, "no {{: it renders as written")
	quoted := roles["chart/templates/quoted.yaml"]
	assert.True(t, quoted.Templated, "a {{ in a quoted value is still an action")

	assert.Equal(t, []string{"image", "replicas"}, chart.ValuesKeys)
	assert.True(t, chart.HasSchema)
	assert.Empty(t, chart.Problems)
	require.Len(t, sub.Files, 2)
	assert.True(t, sub.Files[1].Templated)
}

// TestCharts_AChartFileThatDoesNotParseIsAProblemNotARefusal: only Chart.yaml decides a chart. A
// values.yaml or values.schema.json that does not parse is reported, and the folder is accepted.
func TestCharts_AChartFileThatDoesNotParseIsAProblemNotARefusal(t *testing.T) {
	fsys := chartFolder()
	fsys["chart/values.yaml"] = &fstest.MapFile{Data: []byte("replicas: [unclosed\n")}
	fsys["chart/values.schema.json"] = &fstest.MapFile{Data: []byte("{not json")}

	scan := collectFiles(fsys)
	require.NotEmpty(t, scan.Charts)
	assert.Len(t, scan.Charts[0].Problems, 2)
	assert.False(t, scan.Charts[0].HasSchema)
	acc := AcceptStructureOnly(BuildStore(context.Background(), fsys, nil))
	assert.True(t, acc.Accepted, "issues: %+v", acc.Issues)
}

// TestCharts_AChartYAMLWithoutVersionMakesNoChart: a Chart.yaml that does not parse with apiVersion,
// name and version makes no chart, and its directory's files are held to the folder's rules.
func TestCharts_AChartYAMLWithoutVersionMakesNoChart(t *testing.T) {
	fsys := fstest.MapFS{
		"deploy.yaml":                  {Data: []byte(deployYAML)},
		"chart/Chart.yaml":             {Data: []byte("apiVersion: v2\nname: frontend\n")},
		"chart/templates/_helpers.tpl": {Data: []byte("{{- define \"x\" -}}{{- end -}}\n")},
	}
	scan := collectFiles(fsys)
	assert.Empty(t, scan.Charts)
	acc := AcceptStructureOnly(BuildStore(context.Background(), fsys, nil))
	assert.False(t, acc.Accepted)
	assert.True(t, accHasIssue(acc, IssueForeignFile, "chart/templates/_helpers.tpl"))
}

// TestCharts_AChartAtTheRootIsRefusedWithItsOwnMessage: Argo CD renders a path holding a Chart.yaml
// as Helm, so manifests the operator wrote there would never be applied.
func TestCharts_AChartAtTheRootIsRefusedWithItsOwnMessage(t *testing.T) {
	fsys := fstest.MapFS{
		"Chart.yaml":            {Data: []byte(chartYAML)},
		"templates/static.yaml": {Data: []byte(staticTemplate)},
	}
	acc := AcceptStructureOnly(BuildStore(context.Background(), fsys, nil))
	assert.False(t, acc.Accepted)
	require.True(t, accHasIssue(acc, IssueChartAtRoot, "Chart.yaml"), "issues: %+v", acc.Issues)
}

// TestCharts_AnIgnorePatternOverAChartChangesNothing: a chart's files are chart material whatever the
// ignore patterns say, so naming the chart in them changes neither what the scan reports nor what
// the operator does with them.
func TestCharts_AnIgnorePatternOverAChartChangesNothing(t *testing.T) {
	fsys := chartFolder()
	fsys[GitTargetIgnoreFileName] = &fstest.MapFile{Data: []byte("chart/\n")}

	ignored := collectFiles(fsys)
	plain := collectFiles(chartFolder())
	assert.Equal(t, plain.Charts, ignored.Charts)
}

// TestCharts_TheCorpusHelmChartFolderIsAccepted is the corpus fixture 2-rendered/helm-chart: a chart
// with CRDs, a schema, helpers, notes and a template that does not parse as YAML.
func TestCharts_TheCorpusHelmChartFolderIsAccepted(t *testing.T) {
	fsys := os.DirFS("../../test/fixtures/gitops-layouts/2-rendered/helm-chart")
	scan := collectFiles(fsys)
	require.Len(t, scan.Charts, 1)
	assert.Equal(t, "charts/frontend", scan.Charts[0].Dir)
	acc := AcceptStructureOnly(BuildStore(context.Background(), fsys, nil))
	assert.True(t, acc.Accepted, "issues: %+v", acc.Issues)
}
