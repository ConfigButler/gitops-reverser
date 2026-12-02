// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/queue"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

func carrierObject() *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetName("a")
	object.SetNamespace("team-a")
	object.SetUID("uid-1")
	object.SetResourceVersion("101")
	return object
}

// managerWithGitTarget is a Manager whose cache holds one GitTarget, team-a/shop, reading change keys
// with pattern.
func managerWithGitTarget(t *testing.T, pattern string, resolver AuthorResolver) *Manager {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, configv1alpha3.AddToScheme(scheme))
	target := &configv1alpha3.GitTarget{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "team-a"}}
	if pattern != "" {
		target.Spec.Commit = &configv1alpha3.GitTargetCommitSpec{
			ChangeKey: &configv1alpha3.ChangeKeySpec{FromAuditID: pattern},
		}
	}
	return &Manager{
		Client:         fake.NewClientBuilder().WithScheme(scheme).WithObjects(target).Build(),
		AuthorResolver: resolver,
	}
}

// The key is the Audit-ID's, by the GitTarget's pattern, and else the annotation's; a message rides
// along only from a fact of this very version.
func TestAttachAuthor_ChangeCarriers(t *testing.T) {
	shop := types.NewResourceReference("shop", "team-a")
	strong := func(fact queue.AuthorFact) AuthorResolver {
		fact.Author = "alice"
		return fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: fact, Result: queue.AttributionUIDVersion}}
	}
	weak := func(fact queue.AuthorFact) AuthorResolver {
		fact.Author = "alice"
		return fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: fact, Result: queue.AttributionNameOnly}}
	}
	for _, tc := range []struct {
		name        string
		pattern     string
		resolver    AuthorResolver
		key         string
		message     string
		messageFrom git.MessageSource
	}{
		{"built-in header key", "", strong(queue.AuthorFact{AuditID: "chg-edit-1.7"}), "edit-1", "", ""},
		{"custom pattern", `edit/([a-z0-9-]+)/.+`, strong(queue.AuthorFact{AuditID: "edit/checkout/9f2e"}),
			"checkout", "", ""},
		{"a custom pattern does not read the built-in shape", `edit/([a-z0-9-]+)/.+`,
			strong(queue.AuthorFact{AuditID: "chg-edit-1.7"}), "", "", ""},
		{"annotation key when the ID names none", "",
			strong(queue.AuthorFact{AuditID: "uuid", ChangeKey: "checkout-limits"}), "checkout-limits", "", ""},
		{"the header key wins over the annotation", "",
			strong(queue.AuthorFact{AuditID: "chg-edit-1.7", ChangeKey: "checkout-limits"}), "edit-1", "", ""},
		{"an invalid annotation key is no key", "",
			strong(queue.AuthorFact{AuditID: "uuid", ChangeKey: "Not_A_Label"}), "", "", ""},
		{"commit message", "", strong(queue.AuthorFact{AuditID: "uuid", CommitMessage: "scale for the peak"}),
			"", "scale for the peak", git.MessageFromCommitMessage},
		{"commit message wins over change-cause", "", strong(queue.AuthorFact{AuditID: "uuid",
			CommitMessage: "ours", ChangeCause: "kubectl's"}), "", "ours", git.MessageFromCommitMessage},
		{"a sentence in change-cause", "", strong(queue.AuthorFact{AuditID: "uuid",
			ChangeCause: "scale for the peak"}), "", "scale for the peak", git.MessageFromChangeCause},
		{"a command line --record wrote is read as written", "", strong(queue.AuthorFact{AuditID: "uuid",
			ChangeCause: "kubectl scale deploy/x --replicas=6 --record=true"}), "",
			"kubectl scale deploy/x --replicas=6 --record=true", git.MessageFromChangeCause},
		{"a weak match carries no annotation", "", weak(queue.AuthorFact{AuditID: "uuid",
			ChangeKey: "checkout-limits", CommitMessage: "an earlier request's"}), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := managerWithGitTarget(t, tc.pattern, tc.resolver)
			event := git.Event{Operation: "UPDATE"}
			m.attachAuthor(context.Background(), &event, configmapsResolverGVR, carrierObject(), shop)
			assert.Equal(t, tc.key, event.ChangeKey, "key")
			assert.Equal(t, tc.message, event.Message, "message")
			assert.Equal(t, tc.messageFrom, event.MessageFrom, "message source")
		})
	}
}

// A pattern is compiled once, and compiled again when the GitTarget changes it.
func TestChangeKeyMatcher_FollowsTheGitTarget(t *testing.T) {
	m := managerWithGitTarget(t, `a/([a-z]+)`, nil)
	shop := types.NewResourceReference("shop", "team-a")
	first := m.changeKeyMatcher(context.Background(), shop)
	require.NotNil(t, first)
	assert.Same(t, first, m.changeKeyMatcher(context.Background(), shop), "compiled once")
	assert.Equal(t, "x", first.KeyFrom("a/x"))

	var target configv1alpha3.GitTarget
	require.NoError(t, m.Client.Get(context.Background(), shopKey(), &target))
	target.Spec.Commit.ChangeKey.FromAuditID = `b/([a-z]+)`
	require.NoError(t, m.Client.Update(context.Background(), &target))
	assert.Equal(t, "y", m.changeKeyMatcher(context.Background(), shop).KeyFrom("b/y"))

	target.Spec.Commit.ChangeKey.FromAuditID = `(unclosed`
	require.NoError(t, m.Client.Update(context.Background(), &target))
	assert.Nil(t, m.changeKeyMatcher(context.Background(), shop),
		"a pattern that does not compile is the built-in rule")
}

func shopKey() client.ObjectKey {
	return client.ObjectKey{Namespace: "team-a", Name: "shop"}
}
