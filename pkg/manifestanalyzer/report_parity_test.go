// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	internalanalyzer "github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/pkg/manifestanalyzer"
)

// The text report printed charts that the JSON and YAML reports dropped: the projection onto this
// package is written by hand, and a field the engine gained was never projected. These tests make a
// new field of the engine's report fail until it is published, and pin the chart projection on a
// fixture that holds a chart.

// publishedAs names where each engine report type is published: its public type, and the public
// field each engine field lands in when the name differs. Every engine field must be published
// under its own name or listed here.
func publishedAs() []struct {
	engine, public reflect.Type
	renamed        map[string]string
} {
	return []struct {
		engine, public reflect.Type
		renamed        map[string]string
	}{
		{
			reflect.TypeFor[internalanalyzer.RepoReport](), reflect.TypeFor[manifestanalyzer.RepoReport](),
			map[string]string{
				"Root": "Spec.Root", "Candidates": "Status.Candidates", "Summary": "Status.Summary",
				"Charts": "Status.Charts",
			},
		},
		{reflect.TypeFor[internalanalyzer.RepoCandidate](), reflect.TypeFor[manifestanalyzer.Candidate](), nil},
		{reflect.TypeFor[internalanalyzer.RepoSummary](), reflect.TypeFor[manifestanalyzer.RepoSummary](), nil},
		{reflect.TypeFor[internalanalyzer.ChartScan](), reflect.TypeFor[manifestanalyzer.Chart](), nil},
		{reflect.TypeFor[internalanalyzer.ChartFile](), reflect.TypeFor[manifestanalyzer.ChartFile](), nil},
	}
}

func TestRepoReport_PublishesEveryEngineField(t *testing.T) {
	t.Parallel()

	for _, pair := range publishedAs() {
		for i := range pair.engine.NumField() {
			name := pair.engine.Field(i).Name
			target := name
			if renamed, ok := pair.renamed[name]; ok {
				target = renamed
			}
			typ := pair.public
			for _, part := range splitPath(target) {
				field, ok := typ.FieldByName(part)
				require.True(t, ok, "engine field %s.%s is not published as %s.%s: project it, or the JSON and "+
					"YAML reports lose what the text report prints", pair.engine.Name(), name, pair.public.Name(), target)
				typ = field.Type
			}
		}
	}
}

func splitPath(p string) []string {
	var out []string
	start := 0
	for i := range len(p) {
		if p[i] == '.' {
			out = append(out, p[start:i])
			start = i + 1
		}
	}
	return append(out, p[start:])
}

// Every chart file role the engine can report has a published constant.
func TestPublicChartRolesCoverEveryEngineRole(t *testing.T) {
	t.Parallel()

	engine := typedConstants(t, "../../internal/manifestanalyzer", "ChartFileRole")
	published := typedConstants(t, ".", "ChartFileRole")
	require.NotEmpty(t, engine, "the source scan is broken, not the code")
	require.ElementsMatch(t, engine, published)
}

// The JSON report of a repository holding a chart carries the chart: its directory, its files and
// their roles, and which templates hold "{{".
func TestScanRepo_JSONCarriesTheCharts(t *testing.T) {
	t.Parallel()

	const helmChartFixture = "../../test/fixtures/gitops-layouts/2-rendered/helm-chart"
	report, err := manifestanalyzer.ScanRepo(context.Background(), helmChartFixture)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, report.WriteJSON(&buf))

	var doc struct {
		Status struct {
			Charts []manifestanalyzer.Chart `json:"charts"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	require.NotEmpty(t, doc.Status.Charts, "the text report lists the fixture's chart; the JSON must too")
	chart := doc.Status.Charts[0]
	require.NotEmpty(t, chart.Dir)
	require.NotEmpty(t, chart.Name)
	roles := make(map[manifestanalyzer.ChartFileRole]bool)
	for _, f := range chart.Files {
		roles[f.Role] = true
	}
	require.True(t, roles[manifestanalyzer.ChartRoleMetadata], "Chart.yaml is listed: %+v", chart.Files)
	require.True(t, roles[manifestanalyzer.ChartRoleTemplate], "the templates are listed: %+v", chart.Files)
}
