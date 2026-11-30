// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ConfigButler/gitops-reverser/internal/git"
	"github.com/ConfigButler/gitops-reverser/internal/queue"
)

// TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID pins the seam step 0 of
// docs/design/commit-trailers-and-watched-saves.md works at. The join that names a watch event's
// author matches it to the fact of the very write that produced its version, and that fact holds
// the audit ID the client sent. ResolveAuthor hands it on with the author, attachAuthor stamps it
// on the event, and the commit's trailers name it.
func TestAuthorResolver_TheMatchedFactCarriesTheClientsAuditID(t *testing.T) {
	resolver, index := newIndexResolver(t, 0)
	const clientAuditID = "chg-7f3a.1"
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "101",
		Author: "alice", Verb: "update", AuditID: clientAuditID})
	// A later write of the same object by someone else: the join must still pick the one at the
	// event's own version, so the ID belongs to the write the event shows.
	applyFact(index, queue.AuthorFact{Namespace: "team-a", UID: "uid-1", ResourceVersion: "102",
		Author: "bob", Verb: "update", AuditID: "bob-request"})

	query := AuthorQuery{
		AuditRoute: indexTestRoute, GVR: configmapsResolverGVR,
		UID: "uid-1", ResourceVersion: "101", Namespace: "team-a", ExactCapable: true,
	}

	resolution := index.Await(context.Background(), query.factQuery(), 0)
	require.Equal(t, queue.AttributionExact, resolution.Result)
	assert.Equal(t, clientAuditID, resolution.Fact.AuditID,
		"the fact the join matched is the write at the event's version, with the client's audit ID")

	ui, outcome, auditID := resolver.ResolveAuthor(context.Background(), query)
	require.Equal(t, git.AttributionResolved, outcome)
	assert.Equal(t, "alice", ui.Username)
	assert.Equal(t, clientAuditID, auditID, "the resolver hands the audit ID on with the author")
}

// An unresolved outcome names no write, so it carries no audit ID either.
func TestAuthorResolver_AnUnresolvedOutcomeCarriesNoAuditID(t *testing.T) {
	resolver, _ := newIndexResolver(t, 0)
	_, outcome, auditID := resolver.ResolveAuthor(context.Background(), AuthorQuery{
		AuditRoute: indexTestRoute, GVR: configmapsResolverGVR,
		UID: "uid-missing", ResourceVersion: "1", Namespace: "team-a", ExactCapable: true,
	})
	require.Equal(t, git.AttributionUnresolved, outcome)
	assert.Empty(t, auditID)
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
