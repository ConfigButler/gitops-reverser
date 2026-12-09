// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTarget runs NewTarget for the folder apps/shop of root, as team-a's GitTarget "shop".
func newTarget(t *testing.T, root string, mutate ...func(*NewTargetOptions)) *NewTargetReport {
	t.Helper()
	opts := NewTargetOptions{
		RepoRoot: root, Path: "apps/shop", Name: "shop", Namespace: "team-a",
		Branch: "platform/main", Provider: "gitops-reverser/local",
	}
	for _, m := range mutate {
		m(&opts)
	}
	report, err := NewTarget(context.Background(), opts)
	require.NoError(t, err)
	return report
}

const shopService = `apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: team-a
`

// A plain folder of known types in the GitTarget's namespace: a complete configuration whose rules
// cover every manifest, and which check passes as it is printed.
func TestNewTarget_PlainFolderIsACompleteConfiguration(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/service.yaml":    shopService,
	})
	report := newTarget(t, root)

	assert.Equal(t, OutcomeComplete, report.Outcome, "missing: %v", report.Missing)
	assert.Equal(t, ExitPassed, report.ExitCode)
	assert.Empty(t, report.Missing)
	assert.Contains(t, report.Manifests, "gitBranchRef: {name: main, namespace: platform}")
	assert.Contains(t, report.Manifests, "kubeProviderRef: {name: local, namespace: gitops-reverser}")
	assert.Contains(t, report.Manifests, "- apiGroups: [\"\"]\n      resources: [services]")
	assert.Contains(t, report.Manifests, "- apiGroups: [\"apps\"]\n      resources: [deployments]")
	assert.NotContains(t, report.Manifests, "sourceNamespace", "the GitTarget's own namespace needs none")
	assert.NotContains(t, report.Manifests, "prune:", "without --prune the field is left out")
	assert.NotContains(t, report.Manifests, `"*"`, "a rule names its types exactly")

	again := check(t, root, report.Manifests)
	assert.Equal(t, ExitPassed, again.ExitCode, "check reads the printed file as new-target did: %+v",
		again.ConfigErrors)
	for _, c := range again.Coverage {
		assert.Equal(t, CoverageSelected, c.Answer, "%s %s", c.Kind, c.Name)
	}
}

// Lines are suggested only for refused files whose fix is a line and that nothing in the repository
// reads: a folder of scripts gets one line that says it also matches files added later, a file a
// generator elsewhere reads gets none, and a manifest never does.
func TestNewTarget_SuggestsLinesOnlyForRefusedFilesNothingReads(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml":   shopDeployment,
		"apps/shop/scripts/deploy.sh": "#!/bin/sh\n",
		"apps/shop/scripts/seed.sh":   "#!/bin/sh\n",
		"apps/shop/values-dev.yaml":   "replicas: 2\n",
		"apps/shop/banner.txt":        "welcome\n",
		"config/kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
generatorOptions:
  disableNameSuffixHash: true
configMapGenerator:
  - name: banner
    namespace: team-a
    files:
      - ../apps/shop/banner.txt
`,
	})
	report := newTarget(t, root)

	lines := map[string]SuggestedLine{}
	for _, l := range report.SuggestedIgnoredFiles {
		lines[l.Line] = l
	}
	require.Contains(t, lines, "/scripts/")
	assert.True(t, lines["/scripts/"].Folder)
	assert.Equal(t, []string{"scripts/deploy.sh", "scripts/seed.sh"}, lines["/scripts/"].Matches)
	require.Contains(t, lines, "/values-dev.yaml")
	assert.Contains(t, lines["/values-dev.yaml"].Reason, "no reader was found in the analyzed repository")
	assert.NotContains(t, lines, "/banner.txt", "a generator of the repository reads it")
	assert.NotContains(t, lines, "/deployment.yaml", "never a line for a manifest")
	require.Len(t, report.NotSuggested, 1)
	assert.Equal(t, "banner.txt", report.NotSuggested[0].Path)
	assert.Contains(t, report.NotSuggested[0].Reason, "config")

	assert.Contains(t, strings.Join(strings.Fields(report.Manifests), " "), "Also matches files added # later.")
	assert.Equal(t, OutcomeIncomplete, report.Outcome, "the read file's refusal remains")
	assert.Contains(t, strings.Join(report.Missing, "\n"), "banner.txt")
}

// --suggest=false names exactly the team's own lines.
func TestNewTarget_WithoutSuggestionsOnlyTheTeamsLines(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/notes.txt":       "x\n",
	})
	report := newTarget(t, root, func(o *NewTargetOptions) {
		o.NoSuggestions = true
		o.Ignore = []string{"/notes.txt"}
	})
	assert.Empty(t, report.SuggestedIgnoredFiles)
	assert.Contains(t, report.Manifests, "# Named with --ignore.\n    - /notes.txt\n")
	assert.Equal(t, OutcomeComplete, report.Outcome, "missing: %v", report.Missing)
}

// What a WatchRule cannot hold is named: a kind with no resource name, a cluster-scoped type, and a
// manifest with no namespace. Another namespace gets its own item with sourceNamespace, and the
// grant it needs is a next step.
func TestNewTarget_IncompleteDraftNamesWhatItStillNeeds(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/other.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  namespace: team-b
`,
		"apps/shop/role.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: reader
`,
		"apps/shop/widget.yaml": `apiVersion: example.com/v1
kind: Widget
metadata:
  name: w
  namespace: team-a
`,
		"apps/shop/loose.yaml": `apiVersion: v1
kind: Secret
metadata:
  name: loose
`,
	})
	report := newTarget(t, root)

	assert.Equal(t, OutcomeIncomplete, report.Outcome)
	assert.Equal(t, ExitFailed, report.ExitCode)
	missing := strings.Join(report.Missing, "\n")
	assert.Contains(t, missing, "Widget (example.com/v1) has no known resource name")
	assert.Contains(t, missing, "clusterroles.rbac.authorization.k8s.io")
	assert.Contains(t, missing, "it has no namespace")
	assert.Contains(t, report.Manifests, "      resources: [configmaps]\n      sourceNamespace: team-b\n")
	assert.Contains(t, strings.Join(report.NextSteps, "\n"), "sourceNamespaces naming team-b")
	assert.Contains(t, strings.Join(report.NextSteps, "\n"), "ClusterWatchRule")
	assert.Contains(t, report.Manifests, "# An incomplete draft. It still needs:")
}

// A selector narrows every rule; manifests whose labels in Git it does not match leave the draft
// incomplete, since under "Always" their documents may go.
func TestNewTarget_SelectorNarrowsEveryRule(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/service.yaml": `apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: team-a
  labels: {team: a}
`,
	})
	report := newTarget(t, root, func(o *NewTargetOptions) { o.Selector = "team=a" })
	assert.Equal(t, 2, strings.Count(report.Manifests, "objectSelector:\n        matchLabels:\n          team: a"))
	assert.Equal(t, OutcomeIncomplete, report.Outcome)
	assert.Contains(t, strings.Join(report.Missing, "\n"), "do not match --selector")
	assert.Contains(t, strings.Join(report.Missing, "\n"), "(1 object)")
}

// A folder that is not in the checkout, or holds no object a rule can name, gets no WatchRule: the
// API refuses an empty one.
func TestNewTarget_NoRuleToGenerateWritesNoWatchRule(t *testing.T) {
	root := repoWith(t, map[string]string{"README.md": "x\n"})
	report := newTarget(t, root)
	assert.NotContains(t, report.Manifests, "kind: WatchRule")
	assert.Equal(t, OutcomeIncomplete, report.Outcome)
	assert.Contains(t, strings.Join(report.Missing, "\n"), "apps/shop is not in this checkout")
}

// The inputs the platform team and the team supply are required, and invented by nobody.
func TestNewTarget_RefusesAMissingOrMalformedInput(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/deployment.yaml": shopDeployment})
	cases := map[string]func(*NewTargetOptions){
		"branch":   func(o *NewTargetOptions) { o.Branch = "" },
		"provider": func(o *NewTargetOptions) { o.Provider = "a/b/c" },
		"prune":    func(o *NewTargetOptions) { o.Prune = "Sometimes" },
		"selector": func(o *NewTargetOptions) { o.Selector = "team in (" },
		"name":     func(o *NewTargetOptions) { o.Name = " " },
	}
	for flag, mutate := range cases {
		t.Run(flag, func(t *testing.T) {
			opts := NewTargetOptions{
				RepoRoot: root, Path: "apps/shop", Name: "shop", Namespace: "team-a",
				Branch: "main", Provider: "local",
			}
			mutate(&opts)
			_, err := NewTarget(context.Background(), opts)
			require.Error(t, err)
			assert.True(t, IsInputError(err))
			assert.Contains(t, err.Error(), "--"+flag)
		})
	}
}

// A name the API refuses is the check's configuration error: exit 2, never a silent draft.
func TestNewTarget_ANameTheAPIRefusesIsAConfigurationError(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/deployment.yaml": shopDeployment})
	report := newTarget(t, root, func(o *NewTargetOptions) { o.Name = "Shop_1" })
	assert.Equal(t, ExitInvalid, report.ExitCode)
	assert.Contains(t, strings.Join(report.Missing, "\n"), "a configuration error")
}

// "Always" is the team's choice, written as given, and the checklist's missing circumstances become
// a warning.
func TestNewTarget_PruneAlwaysIsWrittenAndWarnedAbout(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/widget.yaml": `apiVersion: example.com/v1
kind: Widget
metadata:
  name: w
  namespace: team-a
`,
	})
	report := newTarget(t, root, func(o *NewTargetOptions) { o.Prune = "Always" })
	assert.Contains(t, report.Manifests, "  prune: {mode: Always}\n")
	assert.Equal(t, "Always", string(report.Check.GitTarget.PruneMode))
}

func TestScalar_QuotesWhatYAMLWouldReadOtherwise(t *testing.T) {
	cases := map[string]string{
		"apps/shop": "apps/shop", ".": `"."`, "yes": `"yes"`, "1": `"1"`, "a b": `"a b"`,
		"/scripts/": "/scripts/", "#x": `"#x"`, "": `""`, "*.sh": `"*.sh"`,
	}
	for in, want := range cases {
		assert.Equal(t, want, scalar(in), "scalar(%q)", in)
	}
}

// A type the operator's watch policy never mirrors (a CronJob) gets no rule: a rule naming it would
// watch nothing. Its manifest is outside every rule, with the reason, and the draft says so.
func TestNewTarget_ATypeTheOperatorNeverMirrorsGetsNoRule(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deployment.yaml": shopDeployment,
		"apps/shop/cron.yaml":       "apiVersion: batch/v1\nkind: CronJob\nmetadata: {name: nightly, namespace: team-a}\n",
	})
	report := newTarget(t, root)
	assert.NotContains(t, report.Manifests, "resources: [cronjobs]")
	assert.NotContains(t, report.Manifests, "apiGroups: [\"batch\"]")
	assert.Equal(t, OutcomeIncomplete, report.Outcome)
	assert.Contains(t, strings.Join(report.Missing, "\n"), "the operator never mirrors cronjobs")
	cron := coverageOf(t, report.Check, "CronJob", "nightly")
	assert.Equal(t, CoverageOutside, cron.Answer)
}

// The check command the next steps print reads what new-target read: the self URLs and the cluster.
func TestCheckCommand_RepeatsTheClusterAndTheSelfURLs(t *testing.T) {
	got := CheckCommand(NewTargetOptions{RepoRoot: "repo", ConfigPath: "shop.yaml",
		SelfURLs: []string{"https://example.com/r.git"}, ClusterArgs: []string{"--context", "staging"}})
	assert.Equal(t, "manifest-analyzer check --gittarget shop.yaml --self-url https://example.com/r.git "+
		"--context staging repo", got)
}
