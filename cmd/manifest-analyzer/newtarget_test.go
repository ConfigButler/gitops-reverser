// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTargetRepo is a repository with one plain folder, apps/shop.
func newTargetRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "apps", "shop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "deploy.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: team-a\n")
	return root
}

func newTargetArgsFor(root string, extra ...string) []string {
	args := []string{"new-target", "--path", "apps/shop", "--name", "shop", "--namespace", "team-a",
		"--branch", "platform/main", "--provider", "gitops-reverser/local"}
	return append(append(args, extra...), root)
}

// stdout carries the manifests and nothing else; the outcome goes to stderr.
func TestRun_NewTargetPrintsTheManifestsOnStdout(t *testing.T) {
	root := newTargetRepo(t)
	var out, errBuf bytes.Buffer
	if code := run(newTargetArgsFor(root), &out, &errBuf); code != exitOK {
		t.Fatalf("exit = %d, stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"kind: GitTarget", "kind: WatchRule", "resources: [deployments]", "# Next steps:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "A complete configuration.\n") {
		t.Errorf("the outcome line belongs on stderr")
	}
	if !strings.Contains(errBuf.String(), "A complete configuration.") {
		t.Errorf("stderr = %q", errBuf.String())
	}
}

// --out writes the file once, never inside spec.path and never over an existing file; the check
// command the next steps print names it.
func TestRun_NewTargetOutIsValidated(t *testing.T) {
	root := newTargetRepo(t)
	dest := filepath.Join(t.TempDir(), "shop.yaml")
	var out, errBuf bytes.Buffer
	if code := run(newTargetArgsFor(root, "--out", dest), &out, &errBuf); code != exitOK {
		t.Fatalf("exit = %d, stderr=%s", code, errBuf.String())
	}
	if out.Len() != 0 {
		t.Errorf("with --out, stdout stays empty: %q", out.String())
	}
	written, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), "check --gittarget "+dest) {
		t.Errorf("the next steps name the written file:\n%s", written)
	}
	cases := map[string]string{
		"an existing file":    dest,
		"inside spec.path":    filepath.Join(root, "apps", "shop", "onboarding.yaml"),
		"the folder's subdir": filepath.Join(root, "apps", "shop", "sub", "x.yaml"),
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := run(newTargetArgsFor(root, "--out", target), &out, &errBuf); code != exitUsage {
				t.Errorf("exit = %d, want %d (stderr=%s)", code, exitUsage, errBuf.String())
			}
		})
	}
}

// The JSON report carries the outcome, the suggestions and the check, and the legacy --mode form
// reaches the same subcommand.
func TestRun_NewTargetJSONThroughTheModeFlag(t *testing.T) {
	root := newTargetRepo(t)
	write(t, filepath.Join(root, "apps", "shop"), "notes.txt", "x\n")
	args := append([]string{"--mode"}, newTargetArgsFor(root, "--format", "json")...)
	var out, errBuf bytes.Buffer
	if code := run(args, &out, &errBuf); code != exitOK {
		t.Fatalf("exit = %d, stderr=%s", code, errBuf.String())
	}
	var report struct {
		Outcome               string `json:"outcome"`
		SuggestedIgnoredFiles []struct {
			Line    string   `json:"line"`
			Matches []string `json:"matches"`
		} `json:"suggestedIgnoredFiles"`
		Check struct {
			ExitCode int `json:"exitCode"`
		} `json:"check"`
		ExitCode int `json:"exitCode"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if report.Outcome != "complete" || len(report.SuggestedIgnoredFiles) != 1 ||
		report.SuggestedIgnoredFiles[0].Line != "/notes.txt" {
		t.Errorf("report = %+v", report)
	}
}

// A missing input is a usage error that names its flag.
func TestRun_NewTargetNeedsEveryInput(t *testing.T) {
	root := newTargetRepo(t)
	var out, errBuf bytes.Buffer
	args := []string{"new-target", "--path", "apps/shop", "--name", "shop", "--namespace", "team-a", root}
	if code := run(args, &out, &errBuf); code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errBuf.String(), "branch") || !strings.Contains(errBuf.String(), "provider") {
		t.Errorf("stderr should name the missing flags: %s", errBuf.String())
	}
}

// The earlier form maps onto the subcommands: single-dash Go flags, --mode=X, and --version.
func TestSubcommandArgs_MapsTheEarlierForm(t *testing.T) {
	cases := map[string]struct{ in, want []string }{
		"default analyze": {[]string{"dir"}, []string{"analyze", "dir"}},
		"mode": {
			[]string{"--mode", "scan-repo", "--format", "json", "r"},
			[]string{"scan-repo", "--format", "json", "r"},
		},
		"mode=": {[]string{"--mode=check", "r"}, []string{"check", "r"}},
		"single dash": {
			[]string{"-mode", "scan-folder", "-format", "json", "d"},
			[]string{"scan-folder", "--format", "json", "d"},
		},
		"version":    {[]string{"--version"}, []string{"version"}},
		"subcommand": {[]string{"check", "--gittarget", "f", "r"}, []string{"check", "--gittarget", "f", "r"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := subcommandArgs(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
	if _, err := subcommandArgs([]string{"--mode"}); err == nil {
		t.Error("--mode without a value is an error")
	}
}

// A link into the folder is inside it: --out through it is refused, as the operator would manage the
// file it writes there.
func TestRun_NewTargetOutThroughALinkIntoTheFolderIsRefused(t *testing.T) {
	root := newTargetRepo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "apps", "shop"), link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	var out, errBuf bytes.Buffer
	if code := run(newTargetArgsFor(root, "--out", filepath.Join(link, "gt.yaml")), &out, &errBuf); code != exitUsage {
		t.Fatalf("exit = %d, want %d: %s", code, exitUsage, errBuf.String())
	}
	if _, err := os.Stat(filepath.Join(root, "apps", "shop", "gt.yaml")); err == nil {
		t.Error("the file was written inside the folder")
	}
}

// A destination with ".." is refused: through a link it can lead elsewhere than it reads.
func TestRun_NewTargetOutWithDotDotIsRefused(t *testing.T) {
	root := newTargetRepo(t)
	var out, errBuf bytes.Buffer
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := dir + "/a/../gt.yaml"
	if code := run(newTargetArgsFor(root, "--out", dest), &out, &errBuf); code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
}
