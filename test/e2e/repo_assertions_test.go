// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"time"

	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const recentCommitDiagnosticLimit = 5

func pullLatestRepoState(g Gomega, checkoutDir string) {
	GinkgoHelper()

	output, err := gitRun(checkoutDir, "fetch", "origin", "main")
	if err != nil {
		g.Expect(err).NotTo(HaveOccurred(),
			fmt.Sprintf("Should successfully fetch latest changes. Output: %s", output))
	}

	output, err = gitRun(checkoutDir, "checkout", "-B", "main", "origin/main")
	if err != nil {
		g.Expect(err).NotTo(HaveOccurred(),
			fmt.Sprintf("Should successfully align local main with origin/main. Output: %s", output))
	}

	output, err = gitRun(checkoutDir, "reset", "--hard", "origin/main")
	if err != nil {
		g.Expect(err).NotTo(HaveOccurred(),
			fmt.Sprintf("Should successfully reset local main to origin/main. Output: %s", output))
	}
}

// remoteBranchHead returns the commit SHA at the tip of origin/main, or "" when main does not
// exist on the remote yet — an empty repo or an unborn branch, which is a valid "nothing has been
// committed" state. Unlike pullLatestRepoState it never requires the branch to exist, so it is the
// right probe for the commit-window behaviour: the controller defers committing for as long as
// possible, so an edit still inside the open window leaves main ABSENT (== "") before the first
// commit, and UNCHANGED (== the prior SHA) for an already-established branch.
func remoteBranchHead(g Gomega, checkoutDir string) string {
	GinkgoHelper()
	return remoteBranchHeadOf(g, checkoutDir, "main")
}

// settledRemoteHead is main's head on the remote once it has stopped moving: the same SHA on two
// reads several seconds apart. A spec that counts the commits after a base reads the base here, so a
// commit still on its way, such as a first resync's, is not counted as the spec's own.
func settledRemoteHead(checkoutDir string) string {
	GinkgoHelper()
	var head string
	Eventually(func(g Gomega) {
		first := remoteBranchHead(g, checkoutDir)
		g.Expect(first).NotTo(BeEmpty(), "main exists")
		time.Sleep(5 * time.Second)
		g.Expect(remoteBranchHead(g, checkoutDir)).To(Equal(first), "the branch is still moving")
		head = first
	}, 90*time.Second, time.Second).Should(Succeed())
	return head
}

// remoteBranchHeadOf is remoteBranchHead for any branch: the SHA at its tip on the remote, or ""
// when the remote does not carry it.
func remoteBranchHeadOf(g Gomega, checkoutDir, branch string) string {
	GinkgoHelper()

	output, err := gitRun(checkoutDir, "ls-remote", "--heads", "origin", branch)
	g.Expect(err).NotTo(HaveOccurred(),
		fmt.Sprintf("git ls-remote must succeed even when the branch is absent. Output: %s", output))

	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) == 0 {
		return "" // branch does not exist yet — nothing committed
	}
	return fields[0] // ls-remote prints "<sha>\trefs/heads/<branch>"
}

func recentCommitDiagnostics(checkoutDir, pathspec string) string {
	GinkgoHelper()

	_, _ = gitRun(checkoutDir, "fetch", "origin", "main")
	if out, err := gitRun(checkoutDir, "rev-parse", "--verify", "origin/main"); err != nil {
		return fmt.Sprintf("recent commits: origin/main is absent or unreadable: %s", strings.TrimSpace(out))
	}

	args := []string{
		"log",
		"--decorate=short",
		"--date=iso-strict",
		"--pretty=format:%h %cI %an <%ae> %s",
		"-n",
		strconv.Itoa(recentCommitDiagnosticLimit),
		"origin/main",
	}
	if strings.TrimSpace(pathspec) != "" {
		args = append(args, "--", pathspec)
	}

	out, err := gitRun(checkoutDir, args...)
	if err != nil {
		return fmt.Sprintf("recent commits: git log failed: %s", strings.TrimSpace(out))
	}
	out = strings.TrimSpace(out)
	if out == "" {
		if strings.TrimSpace(pathspec) != "" {
			return fmt.Sprintf("recent commits: no commits touch %q", pathspec)
		}
		return "recent commits: origin/main has no commits"
	}
	if strings.TrimSpace(pathspec) != "" {
		return fmt.Sprintf("recent commits touching %q:\n%s", pathspec, out)
	}
	return "recent commits:\n" + out
}

// latestCommitMessageForPath returns the FULL message (subject and body) of the most recent
// commit that touched relPath. The live template puts the subject's resource count first and
// one "[OP] apiVersion/resource/namespace/name" line per retained entry in the body, so a spec
// asserting an operation or a resource path must read the body, not just the subject.
func latestCommitMessageForPath(g Gomega, checkoutDir, relPath string) string {
	GinkgoHelper()

	out, err := gitRun(checkoutDir, "log", "-1", "--format=%B", "--", relPath)
	g.Expect(err).NotTo(HaveOccurred(), "git log failed for %q: %s", relPath, out)
	return strings.TrimSpace(out)
}

// commitTrailerKeys are the trailers GitOps Reverser ends a commit's message with.
var commitTrailerKeys = []string{
	"Audit-ID-Strong", "Audit-ID-Weak", "Audit-Strong-Count", "Audit-Weak-Count", "Audit-Unattributed-Count",
	"Change", "Commit-Request", "Co-authored-by",
}

// messageBeforeTrailers is a commit message without its trailer block: what the template, or a
// save's message, put before it. A save's words must reach the commit verbatim, and they do, as
// the commit's first part.
func messageBeforeTrailers(message string) string {
	message = strings.TrimRight(message, "\n")
	cut := strings.LastIndex(message, "\n\n")
	if cut < 0 {
		return message
	}
	for line := range strings.SplitSeq(message[cut+2:], "\n") {
		key, _, ok := strings.Cut(line, ": ")
		if !ok || !slices.Contains(commitTrailerKeys, key) {
			return message
		}
	}
	return message[:cut]
}

// expectEveryRecordStrong fails unless the commit at rev linked every write it observed by a strong
// match: at least one strong record, and no weak or unattributed one.
func expectEveryRecordStrong(g Gomega, checkoutDir, rev string) {
	GinkgoHelper()

	g.Expect(commitTrailerValues(g, checkoutDir, rev, "Audit-Strong-Count")).To(HaveExactElements(Not(Equal("0"))),
		"commit %s counts its strong records", rev)
	g.Expect(commitTrailerValues(g, checkoutDir, rev, "Audit-Weak-Count")).To(Equal([]string{"0"}),
		"commit %s has no weak record", rev)
	g.Expect(commitTrailerValues(g, checkoutDir, rev, "Audit-Unattributed-Count")).To(Equal([]string{"0"}),
		"commit %s has no unattributed record", rev)
}

// commitTrailerValues is every value of the trailer key on rev, as git itself parses the trailers:
// a trailer block git cannot read yields nothing.
func commitTrailerValues(g Gomega, checkoutDir, rev, key string) []string {
	GinkgoHelper()

	out, err := gitRun(checkoutDir, "log", "-1", "--format=%(trailers:key="+key+",valueonly)", rev)
	g.Expect(err).NotTo(HaveOccurred(), "git log failed for the trailers of %s: %s", rev, out)
	return nonEmptyTrimmedLines(out)
}

// commitSubjectsForPath returns up to limit commit subjects (newest first) that touched relPath.
// Used to assert an exact, ordered operation history for a path whose only writers are the
// operations the spec performed.
func commitSubjectsForPath(g Gomega, checkoutDir, relPath string, limit int) []string {
	GinkgoHelper()

	out, err := gitRun(checkoutDir, "log", "--format=%s", "-n", strconv.Itoa(limit), "--", relPath)
	g.Expect(err).NotTo(HaveOccurred(), "git log failed for %q: %s", relPath, out)
	return nonEmptyTrimmedLines(out)
}

func assertLatestCommitForPathTouchesOnlyWithOptional(
	g Gomega,
	checkoutDir string,
	anchorPath string,
	requiredPaths []string,
	optionalPaths []string,
) {
	GinkgoHelper()

	commitHash, err := latestCommitHashForPath(checkoutDir, anchorPath)
	g.Expect(err).NotTo(HaveOccurred(), "Should resolve latest commit for expected path")
	g.Expect(commitHash).NotTo(BeEmpty(), "Should find a commit touching %q", anchorPath)

	actualPaths := commitTouchedPaths(g, checkoutDir, commitHash)

	required := append([]string(nil), requiredPaths...)
	sort.Strings(required)
	g.Expect(actualPaths).To(ContainElements(required),
		fmt.Sprintf("Latest commit should include required paths. Actual: %v", actualPaths))

	allowed := make(map[string]struct{}, len(requiredPaths)+len(optionalPaths))
	for _, path := range requiredPaths {
		allowed[path] = struct{}{}
	}
	for _, path := range optionalPaths {
		allowed[path] = struct{}{}
	}

	for _, actualPath := range actualPaths {
		_, ok := allowed[actualPath]
		g.Expect(ok).To(BeTrue(),
			fmt.Sprintf("Latest commit touched unexpected path %q. Actual: %v", actualPath, actualPaths))
	}
}

func commitTouchedPaths(g Gomega, checkoutDir, revision string) []string {
	GinkgoHelper()

	output, err := gitRun(checkoutDir, "diff-tree", "--no-commit-id", "--name-only", "-r", revision)
	g.Expect(err).NotTo(HaveOccurred(), "Should read changed paths for latest commit")

	actualPaths := nonEmptyTrimmedLines(output)
	sort.Strings(actualPaths)
	return actualPaths
}

func assertLatestCommitTouchesNoNamespaces(
	g Gomega,
	checkoutDir string,
	basePath string,
	forbiddenNamespaces []string,
) {
	GinkgoHelper()

	output, err := gitRun(checkoutDir, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")
	g.Expect(err).NotTo(HaveOccurred(), "Should read changed paths for latest commit")

	actualPaths := nonEmptyTrimmedLines(output)
	for _, changedPath := range actualPaths {
		for _, namespace := range forbiddenNamespaces {
			forbiddenPrefix := path.Join(basePath, namespace) + "/"
			g.Expect(changedPath).NotTo(HavePrefix(forbiddenPrefix),
				fmt.Sprintf("Latest commit should not touch forbidden namespace path %q", forbiddenPrefix))
		}
	}
}

func nonEmptyTrimmedLines(input string) []string {
	lines := strings.Split(input, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}
