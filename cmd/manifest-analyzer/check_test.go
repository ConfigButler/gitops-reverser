// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const checkConfig = `apiVersion: configbutler.ai/v1alpha3
kind: GitTarget
metadata: {name: shop, namespace: team-a}
spec:
  gitBranchRef: {name: main, namespace: platform}
  kubeProviderRef: {name: local, namespace: gitops-reverser}
  path: app
---
apiVersion: configbutler.ai/v1alpha3
kind: WatchRule
metadata: {name: shop, namespace: team-a}
spec:
  gitTargetRef: {name: shop}
  rules: [{apiGroups: [apps], resources: [deployments]}]
`

// checkFixture is a repository whose folder app holds one Deployment in team-a and a notes.txt the
// folder checks refuse, and a configuration file for it outside the repository.
func checkFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	app := mkdir(t, root, "app")
	write(t, app, "deploy.yaml", strings.Replace(deployYAML, "namespace: default", "namespace: team-a", 1))
	write(t, app, "notes.txt", "notes")
	config := filepath.Join(t.TempDir(), "onboarding.yaml")
	write(t, filepath.Dir(config), filepath.Base(config), checkConfig)
	return root, config
}

// The text report walks the design's sections in order, and the exit code is the check's.
func TestRun_CheckText(t *testing.T) {
	root, config := checkFixture(t)
	var out, errBuf bytes.Buffer
	code := run([]string{"--mode", "check", "--gittarget", config, root}, &out, &errBuf)
	if code != exitRefused {
		t.Fatalf("exit = %d, want %d (notes.txt is refused)\n%s%s", code, exitRefused, out.String(), errBuf.String())
	}
	text := out.String()
	last := -1
	for _, section := range []string{"1. Files", "2. What the repository says about the folder", "3. Coverage",
		"4. Folder checks", "5. Keeping the folder in sync", "6. What remains", "Result: failed (exit 1)"} {
		at := strings.Index(text, section)
		if at <= last {
			t.Fatalf("section %q missing or out of order:\n%s", section, text)
		}
		last = at
	}
	if !strings.Contains(text, "not performed: an estimate of the first sync") {
		t.Errorf("the cluster checks should be named as not performed:\n%s", text)
	}

	out.Reset()
	if code := run([]string{"--mode", "check", "--gittarget", config, "--ignore", "notes.txt", root},
		&out, &errBuf); code != exitOK {
		t.Fatalf("with --ignore notes.txt: exit = %d, want 0\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), `by "notes.txt" (--ignore)`) {
		t.Errorf("the file should name the line that ignores it:\n%s", out.String())
	}
}

// checkReportView is the part of the check report the CLI tests read.
type checkReportView struct {
	ExitCode     int `json:"exitCode"`
	FolderChecks struct {
		Status string `json:"status"`
	} `json:"folderChecks"`
	Checks []checkEntryView `json:"checks"`
}

// checkEntryView is one check of the report.
type checkEntryView struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// decodeReport reads a check report printed in format.
func decodeReport(t *testing.T, format string, data []byte) checkReportView {
	t.Helper()
	var report checkReportView
	unmarshal := json.Unmarshal
	if format == "yaml" {
		unmarshal = func(b []byte, v any) error { return yaml.Unmarshal(b, v) }
	}
	if err := unmarshal(data, &report); err != nil {
		t.Fatalf("output does not parse: %v\n%s", err, data)
	}
	return report
}

// JSON and YAML are views of one report: both carry the exit code the process returns.
func TestRun_CheckJSONAndYAMLCarryTheExitCode(t *testing.T) {
	root, config := checkFixture(t)
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run([]string{"--mode", "check", "--format", format, "--gittarget", config, root}, &out, &errBuf)
			report := decodeReport(t, format, out.Bytes())
			if report.ExitCode != code || code != exitRefused || report.FolderChecks.Status != "failed" {
				t.Errorf("exitCode %d, process exit %d, folder checks %q",
					report.ExitCode, code, report.FolderChecks.Status)
			}
			notPerformed := slices.ContainsFunc(report.Checks, func(c checkEntryView) bool {
				return c.Status == "not performed"
			})
			if !notPerformed {
				t.Errorf("the cluster checks should be listed as not performed: %+v", report.Checks)
			}
		})
	}
}

// Every check flag is refused outside --mode check, and check refuses what it does not read, so no
// flag is silently ignored.
func TestRun_CheckFlagsBelongToCheck(t *testing.T) {
	root, config := checkFixture(t)
	cases := map[string][]string{
		"--strict on scan-folder":   {"--mode", "scan-folder", "--strict", root},
		"--ignore on scan-repo":     {"--mode", "scan-repo", "--ignore", "x", root},
		"--gittarget on analyze":    {"--gittarget", config, root},
		"--self-url on scan-folder": {"--mode", "scan-folder", "--self-url", "https://x", root},
		"check without --gittarget": {"--mode", "check", root},
		"check with --policy":       {"--mode", "check", "--gittarget", config, "--policy", "refuse", root},
		"check without a repo":      {"--mode", "check", "--gittarget", config},
		"check with a missing file": {"--mode", "check", "--gittarget", filepath.Join(root, "missing.yaml"), root},
		"check with a missing repo": {"--mode", "check", "--gittarget", config, filepath.Join(root, "missing")},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := run(args, &out, &errBuf); code != exitUsage {
				t.Errorf("exit = %d, want %d (stderr=%s)", code, exitUsage, errBuf.String())
			}
		})
	}
}

// --self-url ties a Flux source to the repository: the folder's applier is named, with the transform
// it injects, where without the flag it only may apply the folder.
func TestRun_CheckSelfURLNamesTheApplier(t *testing.T) {
	root, config := checkFixture(t)
	clusters := mkdir(t, root, "clusters")
	write(t, clusters, "sync.yaml", `apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: flux-system, namespace: flux-system}
spec: {url: "https://example.org/team-repo.git"}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: app, namespace: flux-system}
spec:
  path: ./app
  targetNamespace: team-a
  sourceRef: {kind: GitRepository, name: flux-system}
`)
	applier := "Kustomization flux-system/app (declared at clusters/sync.yaml)"
	var out, errBuf bytes.Buffer
	run([]string{"--mode", "check", "--gittarget", config, root}, &out, &errBuf)
	if want := applier + ": may apply; path app; sets spec.targetNamespace: team-a"; !strings.Contains(out.String(),
		want) {
		t.Errorf("without --self-url, want %q:\n%s", want, out.String())
	}
	out.Reset()
	run([]string{"--mode", "check", "--self-url", "https://example.org/team-repo.git", "--gittarget", config, root},
		&out, &errBuf)
	if want := applier + ": applies; path app; sets spec.targetNamespace: team-a"; !strings.Contains(out.String(),
		want) {
		t.Errorf("with --self-url, want %q:\n%s", want, out.String())
	}
}

// The operator writes a .sops.yaml into every folder it encrypts, so scan-folder accepts one, in
// text and in JSON, as the writer does.
func TestRun_ScanFolderAcceptsAFolderHoldingSopsConfig(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "deploy.yaml", deployYAML)
	write(t, dir, ".sops.yaml", "creation_rules:\n  - path_regex: .*\\.sops\\.yaml$\n")
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run([]string{"--mode", "scan-folder", "--policy", "refuse", "--format", format, dir}, &out, &errBuf)
			if code != exitOK {
				t.Fatalf("exit = %d, want 0: a .sops.yaml is the operator's own file\n%s", code, out.String())
			}
			if strings.Contains(out.String(), "no recognized role") {
				t.Errorf("the .sops.yaml should not be refused:\n%s", out.String())
			}
		})
	}
}

// The text report names each kind of finding in words: a configuration error, a resource name no
// known type has, a line that matches and ignores nothing, a resource name from a repository CRD, a
// row whose meaning "Always" changes, and the warning for "Always" while a circumstance is missing.
func TestRun_CheckTextNamesEachFinding(t *testing.T) {
	root := t.TempDir()
	app := mkdir(t, root, "app")
	write(t, app, "deploy.yaml", strings.Replace(deployYAML, "namespace: default", "namespace: team-a", 1))
	write(t, app, "gadget.yaml", "apiVersion: example.com/v1\nkind: Gadget\nmetadata: {name: g1, namespace: team-a}\n")
	write(t, app, "widget.yaml", "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w1, namespace: team-a}\n")
	write(t, app, "README.md", "# app")
	write(t, mkdir(t, root, "crds"), "gadget.yaml", `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: gadgets.example.com}
spec:
  group: example.com
  names: {kind: Gadget, plural: gadgets}
  scope: Namespaced
  versions: [{name: v1, served: true, storage: true}]
`)
	config := filepath.Join(t.TempDir(), "onboarding.yaml")
	write(t, filepath.Dir(config), filepath.Base(config), strings.Replace(
		strings.Replace(checkConfig, "  path: app\n", "  path: app\n  prune: {mode: Always}\n", 1),
		"rules: [{apiGroups: [apps], resources: [deployments]}]",
		"rules: [{apiGroups: [apps], resources: [deployments], objectSelector: {matchLabels: {team: shop}}}, "+
			"{resources: [gadgets, widgetz]}]", 1)+
		"---\napiVersion: configbutler.ai/v1alpha3\nkind: WatchRule\nmetadata: {name: x, namespace: team-a}\n"+
		"spec: {gitTargetRef: {name: other}, rules: [{resources: [pods]}]}\n")

	var out, errBuf bytes.Buffer
	code := run([]string{"--mode", "check", "--gittarget", config, "--ignore", "*.md", "--ignore", "*.zip", root},
		&out, &errBuf)
	text := out.String()
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d: a WatchRule names another GitTarget\n%s", code, exitUsage, text)
	}
	for _, want := range []string{
		`Configuration errors (1)`,
		`names GitTarget "other"`,
		"names a resource no known type has: widgetz",
		`"*.md" (--ignore): matches 1 file and ignores none of them: the operator's own file is never ignored`,
		`"*.zip" (--ignore): matches no file in the folder today`,
		"gadgets, namespaced, from the CRD in crds/gadget.yaml",
		"Widget: unknown",
		" * not selected",
		"may be removed, if the live object is not in the selected collection",
		`Warning: spec.prune.mode is "Always"`,
		"Result: failed (exit 2): the configuration has errors",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the report should say %q:\n%s", want, text)
		}
	}
}

// scanRepoAppliersFixture is checkFixture with a leftover .gittargetignore in app, a plain folder no
// object applies, and a cluster folder whose Flux Kustomization applies app with a targetNamespace,
// from a GitRepository at https://example.org/team-repo.git.
func scanRepoAppliersFixture(t *testing.T) string {
	t.Helper()
	root, _ := checkFixture(t)
	write(t, filepath.Join(root, "app"), ".gittargetignore", "notes.txt\n")
	write(t, mkdir(t, root, "plain"), "deploy.yaml", deployYAML)
	write(t, mkdir(t, root, "clusters"), "sync.yaml", `apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: flux-system, namespace: flux-system}
spec: {url: "https://example.org/team-repo.git"}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: app, namespace: flux-system}
spec:
  path: ./app
  targetNamespace: team-a
  sourceRef: {kind: GitRepository, name: flux-system}
`)
	return root
}

// scan-repo says of each candidate who applies it, or may, every refusal by file with its fix,
// whether it can be a full mirror, and a leftover .gittargetignore.
func TestRun_ScanRepoSaysWhoAppliesEachFolder(t *testing.T) {
	root := scanRepoAppliersFixture(t)
	applier := "Kustomization flux-system/app (declared at clusters/sync.yaml), which sets spec.targetNamespace: team-a"
	var out, errBuf bytes.Buffer
	if code := run([]string{"--mode", "scan-repo", root}, &out, &errBuf); code != exitOK {
		t.Fatalf("exit = %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	for _, want := range []string{
		"may be applied by: " + applier + ": its source is not known to be this repository", "pass --self-url",
		"refused [foreign-file]: notes.txt: ", "; remove or move unmanaged content",
		"applied by: nothing in the repository; its applier may be defined elsewhere",
		"mirror: yes (a plain folder of manifests)", "mirror: no (the folder checks fail",
		"no longer read: 1", "app/.gittargetignore: .gittargetignore is no longer used",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("scan-repo text missing %q:\n%s", want, out.String())
		}
	}
}

// scanRepoJSON is the part of the scan-repo JSON the --self-url test reads.
type scanRepoJSON struct {
	Spec struct {
		SelfURLs []string `json:"selfURLs"`
	} `json:"spec"`
	Status struct {
		Candidates []scanRepoCandidate `json:"candidates"`
		Summary    struct {
			ObsoleteFiles []string `json:"obsoleteFiles"`
		} `json:"summary"`
	} `json:"status"`
}

// scanRepoCandidate is the part of a candidate the --self-url test reads.
type scanRepoCandidate struct {
	Path      string `json:"path"`
	AppliedBy struct {
		Appliers []struct {
			Applies string `json:"applies"`
		} `json:"appliers"`
		Complete bool `json:"complete"`
	} `json:"appliedBy"`
	RefusalReasons []struct {
		Path string `json:"path"`
	} `json:"refusalReasons"`
}

// With --self-url, the Kustomization applies app, and the JSON says so, with the URL it was given,
// the refusal's file and the leftover .gittargetignore.
func TestRun_ScanRepoSelfURLInJSON(t *testing.T) {
	root := scanRepoAppliersFixture(t)
	var out, errBuf bytes.Buffer
	args := []string{"--mode", "scan-repo", "--format", "json", "--self-url", "https://example.org/team-repo.git", root}
	if code := run(args, &out, &errBuf); code != exitOK {
		t.Fatalf("exit = %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	var parsed scanRepoJSON
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("scan-repo JSON invalid: %v\n%s", err, out.String())
	}
	if !slices.Equal(parsed.Spec.SelfURLs, []string{"https://example.org/team-repo.git"}) {
		t.Errorf("spec.selfURLs = %v", parsed.Spec.SelfURLs)
	}
	if !slices.Equal(parsed.Status.Summary.ObsoleteFiles, []string{"app/.gittargetignore"}) {
		t.Errorf("summary.obsoleteFiles = %v", parsed.Status.Summary.ObsoleteFiles)
	}
	i := slices.IndexFunc(parsed.Status.Candidates, func(c scanRepoCandidate) bool { return c.Path == "app" })
	if i < 0 {
		t.Fatalf("no candidate app:\n%s", out.String())
	}
	app := parsed.Status.Candidates[i]
	if len(app.AppliedBy.Appliers) != 1 || app.AppliedBy.Appliers[0].Applies != "applies" || !app.AppliedBy.Complete {
		t.Errorf("with --self-url the Kustomization applies app: %+v", app.AppliedBy)
	}
	if len(app.RefusalReasons) != 1 || app.RefusalReasons[0].Path != "app/notes.txt" {
		t.Errorf("app is refused for app/notes.txt: %+v", app.RefusalReasons)
	}
}

// A discovery dump answers which types its cluster served when it was taken: check names it, says
// so for each type, and estimates nothing, since a dump holds no object.
func TestRun_CheckReadsADiscoveryDump(t *testing.T) {
	root, config := checkFixture(t)
	dump := discoveryDump{Resources: []*metav1.APIResourceList{{GroupVersion: "apps/v1",
		APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true,
			Verbs: metav1.Verbs{"get", "list", "watch"}}}}}}
	raw, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "api.json")
	write(t, filepath.Dir(file), filepath.Base(file), string(raw))

	var out, errBuf bytes.Buffer
	run([]string{"check", "--gittarget", config, "--api-resources", file, root}, &out, &errBuf)
	for _, want := range []string{"Cluster: the discovery dump " + file, "from the built-in table; served when captured"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "A first sync, estimated") {
		t.Error("a dump holds no object: no estimate")
	}

	var conflict bytes.Buffer
	args := []string{"check", "--gittarget", config, "--api-resources", file, "--context", "x", root}
	if code := run(args, &out, &conflict); code != exitUsage {
		t.Errorf("--api-resources with --context: exit = %d, want %d", code, exitUsage)
	}
}
