// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/queue"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID pins the seam the commit account
// (docs/design/commit-account.md) works at. The join that names a watch event's author matches it to
// the fact at the event's version, and that fact holds the audit ID the client sent. ResolveAuthor
// hands the match on with the author, attachAuthor makes it the event's record, and the commit's
// account names it.
func TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID(t *testing.T) {
	resolver, index := newIndexResolver(t, 0)
	const clientAuditID = "chg-7f3a.1"
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "101",
		Author: "alice", Verb: "update", AuditID: clientAuditID, StageTimestamp: "2026-11-30T10:00:00Z"})
	// A later write of the same object by someone else: the join must still pick the one at the
	// event's own version, so the ID belongs to the write the event shows.
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "102",
		Author: "bob", Verb: "update", AuditID: "bob-request"})

	query := AuthorQuery{
		AuditRoute: indexTestRoute, GVR: configmapsResolverGVR,
		UID: "uid-1", ResourceVersion: "101", Namespace: "team-a", ExactCapable: true,
	}

	ui, outcome, match := resolver.ResolveAuthor(context.Background(), query)
	require.Equal(t, git.AttributionResolved, outcome)
	assert.Equal(t, "alice", ui.Username)
	assert.Equal(t, queue.AttributionUIDVersion, match.Result, "the resolver hands the tier on")
	assert.Equal(t, clientAuditID, match.Fact.AuditID, "and the matched fact, with the client's audit ID")
	assert.Equal(t, "7f3a", git.ChangeKeyFromAuditID(match.Fact.AuditID), "which carries the change key")
	assert.Equal(t, "update", match.Fact.Verb)
	assert.Equal(t, "2026-11-30T10:00:00Z", match.Fact.StageTimestamp)
}

// An unresolved outcome matched no fact: its result is absent, with no audit ID.
func TestAuthorResolver_AnUnresolvedOutcomeCarriesNoAuditID(t *testing.T) {
	resolver, _ := newIndexResolver(t, 0)
	_, outcome, match := resolver.ResolveAuthor(context.Background(), AuthorQuery{
		AuditRoute: indexTestRoute, GVR: configmapsResolverGVR,
		UID: "uid-missing", ResourceVersion: "1", Namespace: "team-a", ExactCapable: true,
	})
	require.Equal(t, git.AttributionUnresolved, outcome)
	assert.Equal(t, queue.AttributionAbsent, match.Result)
	assert.Empty(t, match.Fact.AuditID)
}

// fixedAuthors answers every query with one outcome and match.
type fixedAuthors struct {
	outcome git.AttributionOutcome
	match   queue.AuthorResolution
}

func (f fixedAuthors) ResolveAuthor(context.Context, AuthorQuery) (
	git.UserInfo, git.AttributionOutcome, queue.AuthorResolution,
) {
	user := git.UserInfo{}
	if f.outcome == git.AttributionResolved {
		user.Username = f.match.Fact.Author
	}
	return user, f.outcome, f.match
}

// attachAuthor makes one record per event: the matched tier and fact, the observed version's UID and
// resourceVersion, and the KubeProvider it was watched through; absent when no fact matched, and
// not_attempted when attribution is off.
func TestAttachAuthor_RecordsTheRequestItLinked(t *testing.T) {
	object := &unstructured.Unstructured{}
	object.SetName("a")
	object.SetNamespace("team-a")
	object.SetUID("uid-1")
	object.SetResourceVersion("101")
	fact := queue.AuthorFact{Author: "alice", Verb: "patch", AuditID: "chg-1", StageTimestamp: "t1"}

	for _, tc := range []struct {
		name     string
		resolver AuthorResolver
		want     git.ObservedRequest
	}{
		{"uid_version", fixedAuthors{git.AttributionResolved, queue.AuthorResolution{Fact: fact, Result: queue.AttributionUIDVersion}},
			git.ObservedRequest{AuditID: "chg-1", Match: git.MatchUIDVersion, Verb: "patch", StageTimestamp: "t1"}},
		{"weak", fixedAuthors{git.AttributionResolved, queue.AuthorResolution{Fact: fact, Result: queue.AttributionNameOnly}},
			git.ObservedRequest{AuditID: "chg-1", Match: git.MatchNameOnly, Verb: "patch", StageTimestamp: "t1"}},
		{"absent", fixedAuthors{git.AttributionUnresolved, queue.AuthorResolution{Result: queue.AttributionAbsent}},
			git.ObservedRequest{Match: git.MatchAbsent}},
		{"attribution off", nil, git.ObservedRequest{Match: git.MatchNotAttempted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{AuthorResolver: tc.resolver}
			event := git.Event{Operation: "UPDATE", SourceCluster: "default/local"}
			m.attachAuthor(context.Background(), &event, configmapsResolverGVR, object, types.ResourceReference{})

			want := tc.want
			want.Retained, want.UID, want.ResourceVersion, want.Source = true, "uid-1", "101", "default/local"
			if tc.resolver != nil && tc.want.Match != git.MatchAbsent {
				want.Username = "alice" // who attribution named
			}
			assert.Equal(t, []git.ObservedRequest{want}, event.Requests)
		})
	}
}

// attachAuthor puts the change key the matched request's Audit-ID carries on the event, whatever the
// match's strength, a removal's included; no match, a keyless ID and attribution off give no key.
func TestAttachAuthor_TheMatchedAuditIDGivesTheChangeKey(t *testing.T) {
	object := &unstructured.Unstructured{}
	object.SetName("a")
	object.SetNamespace("team-a")
	object.SetUID("uid-1")
	object.SetResourceVersion("101")
	keyed := queue.AuthorFact{Author: "alice", Verb: "patch", AuditID: "chg-edit-1.7"}
	keyless := queue.AuthorFact{Author: "alice", Verb: "patch", AuditID: "2f1c6c6e-6b5e-4c8e-9f0a-1b2c3d4e5f60"}

	for _, tc := range []struct {
		name      string
		resolver  AuthorResolver
		operation string
		want      string
	}{
		{"strong", fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: keyed, Result: queue.AttributionUIDVersion}}, "UPDATE", "edit-1"},
		{"weak", fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: keyed, Result: queue.AttributionNameOnly}}, "UPDATE", "edit-1"},
		{"removal", fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: keyed, Result: queue.AttributionDeleteUID}}, "DELETE", "edit-1"},
		{"keyless audit ID", fixedAuthors{git.AttributionResolved,
			queue.AuthorResolution{Fact: keyless, Result: queue.AttributionUIDVersion}}, "UPDATE", ""},
		{"no match", fixedAuthors{git.AttributionUnresolved,
			queue.AuthorResolution{Result: queue.AttributionAbsent}}, "UPDATE", ""},
		{"attribution off", nil, "UPDATE", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{AuthorResolver: tc.resolver}
			event := git.Event{Operation: tc.operation, SourceCluster: "default/local"}
			m.attachAuthor(context.Background(), &event, configmapsResolverGVR, object, types.ResourceReference{})
			assert.Equal(t, tc.want, event.ChangeKey)
		})
	}
}

// TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery pins the ordering risk step 1 of
// docs/design/commit-trailers-and-watched-saves.md closes. Each watched type runs its own stream
// (runTargetWatch), and the audit wait blocks only the query that waits. So a write still waiting for
// its fact does not hold back a CommitRequest whose fact is already there: the save is attributed
// first. Within one type a wait does keep order, because the stream handles its events one at a
// time; across types, the save barrier (SaveBarrier) holds the save until the stream has handled
// the write.
func TestAuthorResolver_AWaitHoldsOnlyItsOwnQuery(t *testing.T) {
	resolver, index := newIndexResolver(t, 2*time.Second)
	commitRequests := schema.GroupVersionResource{
		Group: "configbutler.ai", Version: "v1alpha3", Resource: "commitrequests",
	}
	index.Apply(context.Background(), queue.FactEntry{
		Key: queue.FactStreamKeyFor(indexTestRoute, commitRequests.GroupResource()),
		Facts: []queue.AuthorFact{{Namespace: "team-a", UID: "uid-save", ResourceVersion: "201",
			Author: "alice", Verb: "create", Created: true, AuditID: "chg-7f3a.save"}},
	})

	done := make(chan string, 2)
	go func() { // the write, made first; its audit fact is late
		_, _, _ = resolver.ResolveAuthor(context.Background(), AuthorQuery{
			AuditRoute: indexTestRoute, GVR: configmapsResolverGVR,
			UID: "uid-1", ResourceVersion: "101", Namespace: "team-a", ExactCapable: true,
		})
		done <- "write"
	}()
	time.Sleep(20 * time.Millisecond) // the write's wait has begun

	_, outcome, _ := resolver.ResolveAuthor(context.Background(), AuthorQuery{
		AuditRoute: indexTestRoute, GVR: commitRequests,
		UID: "uid-save", ResourceVersion: "201", Namespace: "team-a", ExactCapable: true,
	})
	require.Equal(t, git.AttributionResolved, outcome)
	done <- "save"

	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "101",
		Author: "alice", Verb: "update", AuditID: "chg-7f3a.1"})

	assert.Equal(t, "save", <-done, "the save is attributed while the earlier write still waits")
	assert.Equal(t, "write", <-done)
}

// Finding 5 of docs/design/commit-account.md: Alice creates version 101, and a bot then reapplies it
// unchanged. The no-op PATCH returns the same UID and version, so its fact is the one the lookup finds
// at that version. Its record links precisely, to the version, and still names the bot's PATCH, not
// the create: a precise link says which request was observed with the version, not which one made it.
func TestAttachAuthor_ANoOpPatchLinksPreciselyWithoutMakingTheVersion(t *testing.T) {
	resolver, index := newIndexResolver(t, 0)
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "101",
		Author: "alice", Verb: "create", Created: true, AuditID: "alice-create"})
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "101",
		Author: "system:serviceaccount:ops:bot", Verb: "patch", AuditID: "bot-noop"})

	object := &unstructured.Unstructured{}
	object.SetName("a")
	object.SetNamespace("team-a")
	object.SetUID("uid-1")
	object.SetResourceVersion("101")
	m := &Manager{AuthorResolver: onRoute{resolver, indexTestRoute}}
	event := git.Event{Operation: "UPDATE"}
	m.attachAuthor(context.Background(), &event, configmapsResolverGVR, object, types.ResourceReference{})

	require.Len(t, event.Requests, 1)
	record := event.Requests[0]
	assert.Equal(t, git.MatchUIDVersion, record.Match)
	assert.Equal(t, git.StrengthStrong, record.Strength(), "linked to the version strongly")
	assert.Equal(t, "bot-noop", record.AuditID, "the request observed with the version")
	assert.Equal(t, "patch", record.Verb, "which the record names as a patch, not as the create")
}

// onRoute is resolver asked on route, whatever the event's source cluster maps to.
type onRoute struct {
	resolver AuthorResolver
	route    string
}

func (r onRoute) ResolveAuthor(ctx context.Context, query AuthorQuery) (
	git.UserInfo, git.AttributionOutcome, queue.AuthorResolution,
) {
	query.AuditRoute = r.route
	return r.resolver.ResolveAuthor(ctx, query)
}
