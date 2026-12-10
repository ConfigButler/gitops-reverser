// SPDX-License-Identifier: Apache-2.0

package git

import (
	"fmt"
	"strings"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// maxCommitSubject is how many characters of a commit's first line a status carries.
const maxCommitSubject = 256

// describeCommit is the commit hash names in repo, as a status reports it: read from the commit itself,
// so it says what Git holds rather than what a writer meant to put there.
func describeCommit(repo *gogit.Repository, hash plumbing.Hash) (*configv1alpha3.LastCommit, error) {
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", hash, err)
	}
	described := lastCommitOf(commit)
	return &described, nil
}

// lastCommitOf is a commit as a status reports it.
func lastCommitOf(commit *object.Commit) configv1alpha3.LastCommit {
	return configv1alpha3.LastCommit{
		Hash:    commit.Hash.String(),
		Message: configv1alpha3.LastCommitMessage{Subject: commitSubject(commit.Message)},
		Author: configv1alpha3.LastCommitAuthor{
			Name:  strings.ToValidUTF8(commit.Author.Name, "�"),
			Email: strings.ToValidUTF8(commit.Author.Email, "�"),
		},
		CommittedAt: metav1.NewTime(commit.Committer.When),
	}
}

// commitSubject is the first line of a commit message, cut at maxCommitSubject characters. Git does not
// promise UTF-8, and a status must be it.
func commitSubject(message string) string {
	line, _, _ := strings.Cut(strings.TrimLeft(message, "\r\n"), "\n")
	line = strings.TrimSpace(strings.ToValidUTF8(line, "�"))
	if runes := []rune(line); len(runes) > maxCommitSubject {
		return string(runes[:maxCommitSubject])
	}
	return line
}

// CommitHash is the hash of the commit the request made, empty when it made none.
func (r FinalizeResult) CommitHash() string {
	if r.LastCommit == nil {
		return ""
	}
	return r.LastCommit.Hash
}
