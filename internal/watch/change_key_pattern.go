// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// changeKeyMatchers holds each GitTarget's compiled spec.commit.changeKey.fromAuditID, compiled
// once per pattern rather than on every write. The GitTarget is read from the manager's cache, so a
// change to the pattern applies from the next write on.
type changeKeyMatchers struct {
	mu          sync.Mutex
	byGitTarget map[string]compiledChangeKey
}

type compiledChangeKey struct {
	pattern string
	matcher *git.ChangeKeyMatcher
}

// changeKeyMatcher is the matcher of gitDest's pattern. It is the built-in rule (a nil matcher) when
// the GitTarget sets none, cannot be read, or sets one that does not compile: the GitTarget
// reconciler refuses that one with Validated=False, so no watch of it is running for long.
func (m *Manager) changeKeyMatcher(ctx context.Context, gitDest types.ResourceReference) *git.ChangeKeyMatcher {
	if m.Client == nil || gitDest.Name == "" {
		return nil
	}
	var target configv1alpha3.GitTarget
	key := client.ObjectKey{Namespace: gitDest.Namespace, Name: gitDest.Name}
	err := m.Client.Get(ctx, key, &target)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil
	}
	pattern := ""
	if err == nil && target.Spec.Commit != nil && target.Spec.Commit.ChangeKey != nil {
		pattern = target.Spec.Commit.ChangeKey.FromAuditID
	}
	m.changeKeys.mu.Lock()
	defer m.changeKeys.mu.Unlock()
	if pattern == "" {
		// Gone, or no pattern any more: forget what was compiled for it.
		delete(m.changeKeys.byGitTarget, gitDest.Key())
		return nil
	}
	if cached, ok := m.changeKeys.byGitTarget[gitDest.Key()]; ok && cached.pattern == pattern {
		return cached.matcher
	}
	matcher, err := git.CompileChangeKeyPattern(pattern)
	if err != nil {
		return nil
	}
	if m.changeKeys.byGitTarget == nil {
		m.changeKeys.byGitTarget = map[string]compiledChangeKey{}
	}
	m.changeKeys.byGitTarget[gitDest.Key()] = compiledChangeKey{pattern: pattern, matcher: matcher}
	return matcher
}
