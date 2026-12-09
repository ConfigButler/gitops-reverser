// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// lineReader hands over one answer per read, as a terminal in line mode does: Huh's accessible mode
// reads each answer with a scanner of its own.
type lineReader struct{ lines []string }

func (r *lineReader) Read(p []byte) (int, error) {
	if len(r.lines) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.lines[0]+"\n")
	r.lines = r.lines[1:]
	return n, nil
}

// initRepo is a repository with one plain folder, apps/shop, a folder of scripts and a values file.
func initRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "apps", "shop")
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "deploy.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: team-a\n")
	write(t, filepath.Join(dir, "scripts"), "deploy.sh", "#!/bin/sh\n")
	write(t, filepath.Join(dir, "scripts"), "seed.sh", "#!/bin/sh\n")
	return root
}

// runInitWith runs init with answers on a terminal, in accessible mode.
func runInitWith(t *testing.T, answers []string, args ...string) (int, string, string) {
	t.Helper()
	t.Chdir(t.TempDir()) // a default destination is relative: never the package's folder
	var out, errBuf bytes.Buffer
	env := &commandEnv{
		stdin: &lineReader{lines: answers}, stdout: &out, stderr: &errBuf, newCluster: newKubeCluster,
		terminal: func() bool { return true },
	}
	code := runCommand(append([]string{"init", "--accessible"}, args...), env)
	return code, out.String(), errBuf.String()
}

// The whole conversation: the folder from scan-repo, the names, the suggested lines kept, every
// object watched, the two confirmations that make "Always" the default, and the destination. It
// writes one file, prints nothing on stdout, and names the command that gives the same answers.
func TestRun_InitAsksEveryQuestionAndWritesOneFile(t *testing.T) {
	root := initRepo(t)
	dest := filepath.Join(t.TempDir(), "shop.yaml")
	answers := []string{
		"1",                     // the folder: apps/shop
		"",                      // name: shop
		"",                      // namespace: team-a, from the folder
		"platform/main",         // GitBranch
		"gitops-reverser/local", // KubeProvider
		"0",                     // keep the suggested lines as selected
		"1",                     // every object
		"y",                     // removals reviewed
		"y",                     // nothing kept by hand
		"",                      // keep in sync: Enter takes the recommended yes
		dest,                    // destination
	}
	code, stdout, stderr := runInitWith(t, answers, root)
	if code != exitOK {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout carries nothing: %q", stdout)
	}
	written, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: shop", "namespace: team-a", "gitBranchRef: {name: main, namespace: platform}",
		"prune: {mode: Always}", "- /scripts/", "resources: [deployments]"} {
		if !strings.Contains(string(written), want) {
			t.Errorf("written file lacks %q:\n%s", want, written)
		}
	}
	for _, want := range []string{"Rescanned with your answers: folder checks pass for this checkout.",
		"manifest-analyzer new-target --path apps/shop --name shop --namespace team-a --branch platform/main " +
			"--provider gitops-reverser/local --prune Always --out " + dest + " " + root,
		"Next: manifest-analyzer check --gittarget " + dest} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

// Declining the confirmations keeps the default: Enter then answers "no", the file leaves
// spec.prune.mode out, and a declined suggestion shows in the equivalent command.
func TestRun_InitKeepsTheDefaultUnlessThePersonConfirms(t *testing.T) {
	root := initRepo(t)
	dest := filepath.Join(t.TempDir(), "shop.yaml")
	answers := []string{"", "", "", "platform/main", "gitops-reverser/local",
		"1", "0", // untick /scripts/, then done
		"1", "n", "n", "", dest}
	code, _, stderr := runInitWith(t, answers, root)
	if code != exitRefused {
		t.Fatalf("exit = %d, want %d: the scripts stay refused\n%s", code, exitRefused, stderr)
	}
	written, _ := os.ReadFile(dest)
	if strings.Contains(string(written), "prune:") {
		t.Errorf("the default leaves spec.prune.mode out:\n%s", written)
	}
	if !strings.Contains(stderr, "--suggest=false") || strings.Contains(stderr, "--ignore /scripts/") {
		t.Errorf("the declined line is not in the command:\n%s", stderr)
	}
}

// A flag is a question not asked; --yes asks nothing, takes every default, and never chooses
// "Always".
func TestRun_InitYesTakesTheDefaults(t *testing.T) {
	root := initRepo(t)
	dest := filepath.Join(t.TempDir(), "shop.yaml")
	code, _, stderr := runInitWith(t, nil, "--yes", "--path", "apps/shop", "--branch", "main", "--provider",
		"local", "--out", dest, root)
	if code != exitOK {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	written, _ := os.ReadFile(dest)
	if strings.Contains(string(written), "prune:") || !strings.Contains(string(written), "name: shop") {
		t.Errorf("--yes takes the defaults and never Always:\n%s", written)
	}

	code, _, stderr = runInitWith(t, nil, "--yes", "--path", "apps/shop", root)
	if code != exitUsage || !strings.Contains(stderr, "required") {
		t.Errorf("--yes without --branch: exit = %d, stderr %s", code, stderr)
	}
}

// Without a terminal nothing is asked: init is new-target, and a missing answer names its flag.
func TestRun_InitWithoutATerminalIsNewTarget(t *testing.T) {
	root := initRepo(t)
	var out, errBuf bytes.Buffer
	env := &commandEnv{stdin: strings.NewReader(""), stdout: &out, stderr: &errBuf, newCluster: newKubeCluster,
		terminal: func() bool { return false }}
	if code := runCommand([]string{"init", "--path", "apps/shop", root}, env); code != exitUsage {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(errBuf.String(), "--name, --namespace, --branch, --provider") {
		t.Errorf("stderr = %s", errBuf.String())
	}
	out.Reset()
	args := []string{"init", "--path", "apps/shop", "--name", "shop", "--namespace", "team-a", "--branch", "main",
		"--provider", "local", root}
	if code := runCommand(args, env); code != exitOK {
		t.Fatalf("exit = %d, want a complete configuration: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "kind: GitTarget") {
		t.Errorf("new-target prints the manifests:\n%s", out.String())
	}
}

// A selector that does not parse is asked again, not carried to the end; an existing destination is
// written over only when the person says so, with the new file.
func TestRun_InitAsksAgainAndOverwritesOnlyWhenTold(t *testing.T) {
	root := initRepo(t)
	dest := filepath.Join(t.TempDir(), "shop.yaml")
	write(t, filepath.Dir(dest), filepath.Base(dest), "old\n")
	answers := []string{"", "", "", "main", "local", "0",
		"2",         // only labelled objects
		"team in (", // does not parse: asked again
		"team=shop", // the selector
		"",          // keep in sync: no (the circumstances do not hold: the selector misses the manifest)
		dest, "y",   // exists: overwrite
	}
	code, _, stderr := runInitWith(t, answers, root)
	if code == exitUsage {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "unable to parse requirement") && !strings.Contains(stderr, "a selector such as") {
		t.Errorf("the bad selector is refused at its question:\n%s", stderr)
	}
	written, _ := os.ReadFile(dest)
	if !strings.Contains(string(written), "matchLabels:") || strings.HasPrefix(string(written), "old") {
		t.Errorf("the file is the new configuration:\n%s", written)
	}
}

// An answer that ends before the last question writes nothing.
func TestRun_InitThatEndsEarlyWritesNothing(t *testing.T) {
	root := initRepo(t)
	dir := t.TempDir()
	code, _, stderr := runInitWith(t, []string{"1", "", ""}, "--out", filepath.Join(dir, "shop.yaml"), root)
	if code != exitUsage {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("nothing is written: %v", entries)
	}
}

// The operator binary links none of the terminal libraries the guided setup brings.
func TestOperatorBinaryLinksNoTerminalLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("lists the operator's dependencies")
	}
	out, err := exec.Command("go", "list", "-deps", "../../cmd").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, "charm.land/") || strings.HasPrefix(dep, "github.com/charmbracelet/") {
			t.Errorf("the operator binary links %s", dep)
		}
	}
}

// Input that ends at the last question cancels the setup: the default destination is never taken
// for an answer, and nothing is written.
func TestRun_InitInputThatEndsAtTheDestinationWritesNothing(t *testing.T) {
	root := initRepo(t)
	answers := []string{"", "", "", "main", "local", "0", "1", "n", "n", ""}
	code, _, stderr := runInitWith(t, answers, root)
	if code != exitUsage || !strings.Contains(stderr, "Canceled: nothing was written.") {
		t.Fatalf("exit = %d\n%s", code, stderr)
	}
	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("nothing is written: %v", entries)
	}
}
