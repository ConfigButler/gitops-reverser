// SPDX-License-Identifier: Apache-2.0

package onboarding

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// repoWith writes files, by slash path relative to a new repository root, and returns the root.
func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, content := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	return root
}

// check runs Check over root with the configuration config.
func check(t *testing.T, root, config string, mutate ...func(*CheckOptions)) *CheckReport {
	t.Helper()
	opts := CheckOptions{RepoRoot: root, ConfigPath: "onboarding.yaml", Config: []byte(config)}
	for _, m := range mutate {
		m(&opts)
	}
	report, err := Check(context.Background(), opts)
	require.NoError(t, err)
	return report
}

func strict(o *CheckOptions) { o.Strict = true }

func ignoring(lines ...string) func(*CheckOptions) {
	return func(o *CheckOptions) { o.ExtraIgnore = append(o.ExtraIgnore, lines...) }
}

// gitTarget is a GitTarget for apps/shop in team-a, with extra spec lines indented under spec.
func gitTarget(extraSpec string) string {
	return `apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata:
  name: shop
  namespace: team-a
spec:
  gitBranchRef: {name: main, namespace: platform}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: apps/shop
` + extraSpec
}

// watchRuleYAML is a WatchRule for the shop GitTarget with the given rules, one YAML list.
func watchRuleYAML(rules string) string {
	return `---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata:
  name: shop
  namespace: team-a
spec:
  gitTargetRef: {name: shop}
  rules:
` + rules
}

const shopDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: team-a
  labels:
    team: billing
`

const shopConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  namespace: team-a
  labels:
    team: shop
`

func coverageOf(t *testing.T, r *CheckReport, kind, name string) ManifestCoverage {
	t.Helper()
	for _, c := range r.Coverage {
		if c.Kind == kind && c.Name == name {
			return c
		}
	}
	t.Fatalf("no coverage for %s %s in %+v", kind, name, r.Coverage)
	return ManifestCoverage{}
}

func fileOf(t *testing.T, r *CheckReport, path string) FileAnswer {
	t.Helper()
	for _, f := range r.Files {
		if f.Path == path {
			return f
		}
	}
	t.Fatalf("no answer for %s in %+v", path, r.Files)
	return FileAnswer{}
}

func lineOf(t *testing.T, r *CheckReport, pattern string) LineAnswer {
	t.Helper()
	for _, l := range r.IgnoreLines {
		if l.Pattern == pattern {
			return l
		}
	}
	t.Fatalf("no line %q in %+v", pattern, r.IgnoreLines)
	return LineAnswer{}
}

func errorsMention(r *CheckReport, text string) bool {
	return slices.ContainsFunc(r.ConfigErrors, func(e ConfigError) bool { return strings.Contains(e.Message, text) })
}

// A selector that does not parse refuses the whole rule in the cluster: a configuration error,
// never an open question, so the check fails with exit 2 whether or not --strict is set.
func TestCheck_SelectorThatDoesNotParseFailsWithOrWithoutStrict(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap})
	config := gitTarget("") + watchRuleYAML(`    - apiGroups: [""]
      resources: [configmaps]
      objectSelector:
        matchExpressions: [{key: team, operator: Equals, values: [shop]}]
`)
	for name, opts := range map[string][]func(*CheckOptions){"default": nil, "strict": {strict}} {
		t.Run(name, func(t *testing.T) {
			r := check(t, root, config, opts...)
			assert.Equal(t, ExitInvalid, r.ExitCode)
			assert.True(t, errorsMention(r, "objectSelector"), "errors: %+v", r.ConfigErrors)
			require.Len(t, r.WatchRules, 1)
			assert.True(t, r.WatchRules[0].Refused, "the operator refuses the whole rule")
			// A refused rule watches nothing, so the ConfigMap is outside every rule.
			assert.Equal(t, CoverageOutside, coverageOf(t, r, "ConfigMap", "settings").Answer)
		})
	}
}

// The operator selects by the live object's labels, which can differ from the manifest's. Offline,
// a manifest whose labels in Git do not match is at risk of removal under "Always", never removed.
func TestCheck_GitLabelsThatDifferFromTheLiveObjectMayBeRemoved(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/deploy.yaml": shopDeployment,
		"apps/shop/cm.yaml":     shopConfigMap,
	})
	rules := watchRuleYAML(`    - apiGroups: ["", apps]
      resources: [configmaps, deployments]
      objectSelector: {matchLabels: {team: shop}}
`)

	always := check(t, root, gitTarget("  prune: {mode: Always}\n")+rules)
	deploy := coverageOf(t, always, "Deployment", "web")
	assert.Equal(t, CoverageNotSelected, deploy.Answer)
	assert.Equal(t, map[string]string{"team": "billing"}, deploy.Labels)
	assert.True(t, strings.HasPrefix(deploy.Effect, "may be removed"), "effect %q", deploy.Effect)
	assert.True(t, deploy.PruneSensitive)
	assert.Contains(t, deploy.Reason, "the live object's labels decide")
	assert.Equal(t, CoverageSelected, coverageOf(t, always, "ConfigMap", "settings").Answer)
	assert.Equal(t, ExitPassed, always.ExitCode, "a narrowing is the team's choice, not a failure")
	assert.NotEmpty(t, always.KeepingInSync.Warning, "Always while a manifest is not selected")

	onEvent := check(t, root, gitTarget("")+rules)
	deploy = coverageOf(t, onEvent, "Deployment", "web")
	assert.Equal(t, CoverageNotSelected, deploy.Answer)
	assert.Equal(t, "kept", deploy.Effect)
	assert.False(t, deploy.PruneSensitive)
	assert.Empty(t, onEvent.KeepingInSync.Warning)
}

// What a line matches and what it ignores differ: a later "!" line, a default, a generator input
// and a file that is never ignorable each win over a line that matches them.
func TestCheck_IgnorePrecedence(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/cm.yaml":       shopConfigMap,
		"apps/shop/notes.txt":     "notes",
		"apps/shop/keep.txt":      "keep",
		"apps/shop/guide.md":      "# guide",
		"apps/shop/README.md":     "# shop",
		"apps/shop/.sops.yaml":    "creation_rules: []\n",
		"apps/shop/scripts/a.sh":  "a",
		"apps/shop/scripts/b.sh":  "b",
		"apps/shop/config/a.prop": "a=b",
		"apps/shop/kustomization.yaml": `resources: [cm.yaml]
configMapGenerator:
  - name: props
    files: [config/a.prop]
`,
	})
	config := gitTarget(`  ignoredFiles:
    - "*.txt"
    - "!keep.txt"
    - /scripts/
    - "!scripts/b.sh"
    - /config/
    - .sops.yaml
    - "*.zip"
`) + watchRuleYAML("    - resources: [configmaps]\n")
	r := check(t, root, config)

	t.Run("a later \"!\" line takes a file back", func(t *testing.T) {
		assert.Equal(t, FileIgnored, fileOf(t, r, "notes.txt").Answer)
		assert.Equal(t, "*.txt", fileOf(t, r, "notes.txt").Line.Pattern)
		assert.Equal(t, FileRefused, fileOf(t, r, "keep.txt").Answer, "taken back, it is a foreign file again")
		txt := lineOf(t, r, "*.txt")
		assert.Equal(t, []string{"notes.txt"}, txt.Decides)
		require.Len(t, txt.NotDecided, 1)
		assert.Contains(t, txt.NotDecided[0].Reason, `"!keep.txt", takes it back`)
		assert.Equal(t, []string{"keep.txt"}, lineOf(t, r, "!keep.txt").Decides)
	})
	t.Run("a default line ignores, with its source", func(t *testing.T) {
		f := fileOf(t, r, "guide.md")
		assert.Equal(t, FileIgnored, f.Answer)
		assert.Equal(t, "default", f.Line.Source)
	})
	t.Run("the operator's own files are never ignored", func(t *testing.T) {
		assert.Equal(t, FileOperatorFile, fileOf(t, r, "README.md").Answer)
		assert.Equal(t, FileOperatorFile, fileOf(t, r, ".sops.yaml").Answer)
		sops := lineOf(t, r, ".sops.yaml")
		assert.Equal(t, "matches 1 file and ignores none of them", sops.Note)
		assert.Contains(t, sops.NotDecided[0].Reason, "never ignored")
		assert.Equal(t, "spec.ignoredFiles[5]", sops.Source)
	})
	t.Run("a generator input wins over a line", func(t *testing.T) {
		assert.Equal(t, FileGeneratorInput, fileOf(t, r, "config/a.prop").Answer)
		cfg := lineOf(t, r, "/config/")
		assert.Empty(t, cfg.Decides)
		assert.Contains(t, cfg.NotDecided[0].Reason, "generator input")
	})
	t.Run("a \"!\" line cannot take back a file in an ignored folder", func(t *testing.T) {
		f := fileOf(t, r, "scripts/b.sh")
		assert.Equal(t, FileIgnored, f.Answer)
		assert.Equal(t, "scripts", f.ViaFolder)
		assert.Equal(t, "/scripts/", f.Line.Pattern)
		back := lineOf(t, r, "!scripts/b.sh")
		assert.Equal(t, "matches 1 file and takes back none of them", back.Note)
		assert.Contains(t, back.NotDecided[0].Reason, "cannot take back")
	})
	t.Run("a line that matches nothing says so", func(t *testing.T) {
		assert.Equal(t, "matches no file in the folder today", lineOf(t, r, "*.zip").Note)
	})
	t.Run("--ignore lines come after the file's", func(t *testing.T) {
		withCLI := check(t, root, config, ignoring("keep.txt"))
		f := fileOf(t, withCLI, "keep.txt")
		assert.Equal(t, FileIgnored, f.Answer)
		assert.Equal(t, "--ignore", f.Line.Source)
	})
}

// A kind neither the built-in table nor a CRD in the repository names is unknown, and is never
// pluralized by guess. Adding the CRD to the repository resolves it, with its source.
func TestCheck_UnresolvedKindIsUnknownUntilARepositoryCRDNamesIt(t *testing.T) {
	widget := `apiVersion: example.com/v1
kind: Widget
metadata:
  name: w1
  namespace: team-a
`
	config := gitTarget("") + watchRuleYAML("    - resources: [widgets]\n")

	without := check(t, repoWith(t, map[string]string{"apps/shop/widget.yaml": widget}), config)
	c := coverageOf(t, without, "Widget", "w1")
	assert.Equal(t, CoverageUnknown, c.Answer)
	require.Len(t, without.Types, 1)
	assert.False(t, without.Types[0].Known)
	assert.Empty(t, without.Types[0].Resource, "never a guessed plural")
	assert.Equal(t, []string{"widgets"}, without.WatchRules[0].Items[0].UnknownResources)
	assert.Equal(t, ExitPassed, without.ExitCode, "unknown is advice without --strict")
	assert.Equal(t, ExitFailed, check(t, repoWith(t, map[string]string{"apps/shop/widget.yaml": widget}),
		config, strict).ExitCode)

	with := check(t, repoWith(t, map[string]string{
		"apps/shop/widget.yaml": widget,
		"crds/widget.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: widgets.example.com}
spec:
  group: example.com
  names: {kind: Widget, plural: widgets}
  scope: Namespaced
  versions: [{name: v1, served: true, storage: true}]
`,
	}), config)
	require.Len(t, with.Types, 1)
	assert.True(t, with.Types[0].Known)
	assert.Equal(t, "widgets", with.Types[0].Resource)
	assert.Equal(t, SourceRepositoryCRD, with.Types[0].Source)
	assert.Equal(t, "crds/widget.yaml", with.Types[0].SourcePath)
	assert.Equal(t, CoverageSelected, coverageOf(t, with, "Widget", "w1").Answer)
	assert.Empty(t, with.WatchRules[0].Items[0].UnknownResources)
}

// When findings combine, the highest exit code wins: a configuration error (2) over a folder
// refusal (1), and a folder refusal or a --strict finding (1) over advice (0).
func TestCheck_ExitCodeWhenFindingsCombine(t *testing.T) {
	widget := "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w1, namespace: team-a}\n"
	refused := map[string]string{"apps/shop/cm.yaml": shopConfigMap, "apps/shop/notes.txt": "notes"}
	unknown := map[string]string{"apps/shop/widget.yaml": widget}
	both := map[string]string{"apps/shop/widget.yaml": widget, "apps/shop/notes.txt": "notes"}
	rules := watchRuleYAML("    - resources: [configmaps]\n")
	badRule := watchRuleYAML("    - resources: [configmaps]\n      objectSelector: {matchLabels: {\"bad key!\": x}}\n")

	cases := []struct {
		name   string
		files  map[string]string
		config string
		strict bool
		want   int
	}{
		{
			name:   "nothing wrong",
			files:  map[string]string{"apps/shop/cm.yaml": shopConfigMap},
			config: gitTarget("") + rules,
		},
		{name: "an unknown kind is advice", files: unknown, config: gitTarget("") + rules},
		{name: "an unknown kind under strict", files: unknown, config: gitTarget("") + rules, strict: true, want: 1},
		{name: "a folder refusal", files: refused, config: gitTarget("") + rules, want: 1},
		{name: "a refusal and a strict finding", files: both, config: gitTarget("") + rules, strict: true, want: 1},
		{name: "a configuration error", files: map[string]string{"apps/shop/cm.yaml": shopConfigMap},
			config: gitTarget("") + badRule, want: 2},
		{name: "a configuration error over a refusal", files: refused, config: gitTarget("") + badRule, want: 2},
		{name: "a configuration error over everything", files: both, config: gitTarget("") + badRule,
			strict: true, want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []func(*CheckOptions)
			if tc.strict {
				opts = append(opts, strict)
			}
			assert.Equal(t, tc.want, check(t, repoWith(t, tc.files), tc.config, opts...).ExitCode)
		})
	}
}

// Every refusal the API server makes on a create is a configuration error: an unknown field, a
// value the schema rejects, a CEL rule, and an ignore line the denylist refuses.
func TestCheck_SchemaRefusalsAreConfigurationErrors(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap})
	config := gitTarget(`  bogus: 1
  onRefusal: Reapply
  prune: {mode: Sometimes}
  ignoredFiles: ["*.yaml"]
`) + watchRuleYAML("    - resources: [configmaps]\n")
	r := check(t, root, config)
	assert.Equal(t, ExitInvalid, r.ExitCode)
	for _, want := range []string{"spec.bogus: unknown field", "Sometimes", "applierClaimRef", "spec.ignoredFiles"} {
		assert.True(t, errorsMention(r, want), "no error mentions %q: %+v", want, r.ConfigErrors)
	}

	cli := check(t, root, gitTarget("")+watchRuleYAML("    - resources: [configmaps]\n"), ignoring("**"))
	assert.Equal(t, ExitInvalid, cli.ExitCode)
	assert.True(t, errorsMention(cli, `"**" matches every file`))
	assert.Equal(t, CheckPassed, cli.FolderChecks.Status, "the denylist's refusal is a configuration error, once")
}

// The file holds one GitTarget, and only WatchRules that name it.
func TestCheck_FileMustHoldOneGitTargetAndItsWatchRules(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap})
	cases := map[string]struct {
		config string
		want   string
	}{
		"no GitTarget": {config: strings.TrimPrefix(watchRuleYAML("    - resources: [pods]\n"), "---\n"),
			want: "holds no GitTarget"},
		"two GitTargets": {
			config: gitTarget("") + "---\n" + strings.Replace(gitTarget(""), "name: shop", "name: web", 1),
			want:   "2 GitTargets",
		},
		"a WatchRule naming another GitTarget": {
			config: gitTarget(
				"",
			) + strings.Replace(
				watchRuleYAML("    - resources: [pods]\n"),
				"{name: shop}",
				"{name: web}",
				1,
			),
			want: `names GitTarget "web"`,
		},
		"a WatchRule in another namespace": {
			config: gitTarget(
				"",
			) + strings.Replace(
				watchRuleYAML("    - resources: [pods]\n"),
				"namespace: team-a",
				"namespace: b",
				1,
			),
			want: `own namespace "b"`,
		},
		"a file that does not parse": {config: "kind: [\n", want: "does not parse"},
		"a path outside the repository": {config: strings.Replace(gitTarget(""), "path: apps/shop", "path: ../x", 1),
			want: "not a relative path"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := check(t, root, tc.config)
			assert.Equal(t, ExitInvalid, r.ExitCode)
			assert.True(t, errorsMention(r, tc.want), "no error mentions %q: %+v", tc.want, r.ConfigErrors)
		})
	}

	other := check(t, root, gitTarget("")+watchRuleYAML("    - resources: [configmaps]\n")+
		"---\napiVersion: v1\nkind: Namespace\nmetadata: {name: team-a}\n")
	assert.Equal(t, []string{"Namespace team-a"}, other.NotChecked)
	assert.Equal(t, ExitPassed, other.ExitCode)
}

// The check's path rule is the writer's.
func TestValidTargetPath_MatchesTheWriter(t *testing.T) {
	for _, p := range []string{"", ".", " ", "apps/shop", "apps/shop/", "/apps", "a\\b", "../x", "a/../b",
		"a/./b", "a//b", "./a", "...", "a..b"} {
		assert.Equal(t, git.IsValidTargetPath(p), validTargetPath(p), "path %q", p)
	}
}

// What a WatchRule cannot hold, and what has no namespace, are reported, not guessed.
func TestCheck_CoverageOutsideAndUnknown(t *testing.T) {
	root := repoWith(t, map[string]string{
		"apps/shop/ns.yaml":     "apiVersion: v1\nkind: Namespace\nmetadata: {name: team-a}\n",
		"apps/shop/nons.yaml":   "apiVersion: v1\nkind: Secret\nmetadata: {name: creds}\n",
		"apps/shop/svc.yaml":    "apiVersion: v1\nkind: Service\nmetadata: {name: web, namespace: team-a}\n",
		"apps/shop/other.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x, namespace: team-b}\n",
		"apps/shop/cm.yaml":     shopConfigMap,
		"apps/shop/deploy.yaml": shopDeployment,
	})
	config := gitTarget("") + watchRuleYAML("    - apiGroups: [\"\"]\n      resources: [configmaps, secrets]\n")
	r := check(t, root, config)
	assert.Equal(t, CoverageOutside, coverageOf(t, r, "Namespace", "team-a").Answer)
	assert.Contains(t, coverageOf(t, r, "Namespace", "team-a").Reason, "cluster-scoped")
	assert.Equal(t, CoverageUnknown, coverageOf(t, r, "Secret", "creds").Answer)
	assert.Equal(t, CoverageOutside, coverageOf(t, r, "Service", "web").Answer)
	assert.Equal(t, "kept, never updated", coverageOf(t, r, "Service", "web").Effect)
	assert.Equal(t, CoverageOutside, coverageOf(t, r, "ConfigMap", "x").Answer, "another namespace")
	assert.Equal(t, CoverageOutside, coverageOf(t, r, "Deployment", "web").Answer, "a group the rule omits")
	assert.Equal(t, ExitPassed, r.ExitCode)
	assert.Equal(t, ExitFailed, check(t, root, config, strict).ExitCode)

	declared := check(t, root, gitTarget("  serializeNamespace: false\n")+
		watchRuleYAML("    - apiGroups: [\"\"]\n      resources: [secrets]\n"))
	assert.Equal(t, CoverageSelected, coverageOf(t, declared, "Secret", "creds").Answer,
		"a folder declared namespace-free takes its one source namespace")
}

// A folder declared namespace-free admits one source namespace, as the writer counts them: those
// its rules watch. A second, or "*", is a configuration the operator refuses.
func TestCheck_ANamespaceFreeFolderAdmitsOneSourceNamespace(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap})
	from := func(ns string) string {
		return "    - resources: [configmaps]\n      sourceNamespace: \"" + ns + "\"\n"
	}
	free := gitTarget("  serializeNamespace: false\n")
	cases := map[string]struct{ config, want string }{
		"its own namespace":            {free + watchRuleYAML(from("team-a")), ""},
		"two its rule names":           {free + watchRuleYAML(from("team-a")+from("team-b")), "[team-a team-b]"},
		"every namespace":              {free + watchRuleYAML(from("*")), "cannot be shown to be one namespace"},
		"two, with namespaces written": {gitTarget("") + watchRuleYAML(from("team-a")+from("team-b")), ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := check(t, root, c.config)
			if c.want == "" {
				assert.Empty(t, r.ConfigErrors)
				assert.Equal(t, ExitPassed, r.ExitCode)
				return
			}
			require.Len(t, r.ConfigErrors, 1)
			assert.Equal(t, "GitTarget team-a/shop", r.ConfigErrors[0].Object)
			assert.Contains(t, r.ConfigErrors[0].Message, c.want)
			assert.Equal(t, ExitInvalid, r.ExitCode)
		})
	}
}

// A namespace-free folder holds the documents of one namespace and names none. A rule watching
// another namespace than the one a document names is accepted as configuration, but the document is
// refused as the writer refuses it: its edit would write a second file. A folder of the watched
// namespace passes.
func TestCheck_ANamespaceFreeFolderRefusesADocumentOfAnotherNamespace(t *testing.T) {
	root := repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap})
	from := func(ns string) string {
		return "    - resources: [configmaps]\n      sourceNamespace: \"" + ns + "\"\n"
	}
	free := gitTarget("  serializeNamespace: false\n")

	r := check(t, root, free+watchRuleYAML(from("team-b")))
	assert.Empty(t, r.ConfigErrors, "one namespace reaches the folder, so the configuration is fine")
	require.Len(t, r.FolderChecks.Refusals, 1)
	assert.Equal(t, "document-in-other-namespace", r.FolderChecks.Refusals[0].Kind)
	assert.Equal(t, "cm.yaml", r.FolderChecks.Refusals[0].Path)
	assert.Equal(t, ExitFailed, r.ExitCode)

	assert.Equal(t, ExitPassed, check(t, root, free+watchRuleYAML(from("team-a"))).ExitCode)
}

// A folder not yet in the checkout is one the operator creates: nothing to refuse.
func TestCheck_FolderNotInTheCheckoutYet(t *testing.T) {
	r := check(
		t,
		repoWith(t, map[string]string{"README.md": "x"}),
		gitTarget("")+watchRuleYAML("    - resources: [pods]\n"),
	)
	assert.Equal(t, ExitPassed, r.ExitCode)
	assert.False(t, r.GitTarget.FolderExists)
	assert.Contains(t, r.Remaining[0], "creates it")
}

// The cluster checks are listed as not performed, and keeping in sync has two circumstances only the
// team confirms; running offline is not a failure in itself.
func TestCheck_OfflineNamesWhatRemains(t *testing.T) {
	r := check(t, repoWith(t, map[string]string{"apps/shop/cm.yaml": shopConfigMap}),
		gitTarget("")+watchRuleYAML("    - resources: [configmaps]\n"))
	assert.Equal(t, ExitPassed, r.ExitCode)
	notPerformed := 0
	for _, c := range r.Checks {
		if c.Status == CheckNotPerformed {
			notPerformed++
		}
	}
	assert.Equal(t, 6, notPerformed, "every cluster check")
	confirm := 0
	for _, c := range r.KeepingInSync.Circumstances {
		if c.Status == CircumstanceConfirm {
			confirm++
		}
	}
	assert.Equal(t, 2, confirm)
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[0].Status)
	assert.Equal(t, CircumstanceMet, r.KeepingInSync.Circumstances[1].Status)
}

// The built-in table holds the standard types with their plurals, and nothing a distribution or an
// add-on serves.
func TestBuiltinTable_HoldsTheStandardTypesOnly(t *testing.T) {
	resolver, err := newTypeResolver(nil)
	require.NoError(t, err)
	for _, tc := range []struct{ apiVersion, kind, resource string }{
		{"apps/v1", "Deployment", "deployments"},
		{"v1", "ConfigMap", "configmaps"},
		{"networking.k8s.io/v1", "Ingress", "ingresses"},
		{"autoscaling/v2", "HorizontalPodAutoscaler", "horizontalpodautoscalers"},
	} {
		a := resolver.resolve(tc.apiVersion, tc.kind)
		assert.True(t, a.Known, tc.kind)
		assert.Equal(t, tc.resource, a.Resource)
		assert.Equal(t, SourceBuiltinTable, a.Source)
	}
	for gk := range resolver.builtin {
		assert.NotContains(t, gk.Group, "cattle.io", "a k3s type in the table")
		assert.NotEqual(t, "metrics.k8s.io", gk.Group, "an aggregated add-on in the table")
	}
	assert.False(t, resolver.resolve("helm.cattle.io/v1", "HelmChart").Known)
}
