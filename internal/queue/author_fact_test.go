// SPDX-License-Identifier: Apache-2.0

package queue

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
)

// mutationEvent builds an apps/deployments event for team-a/web authored by username,
// whose objectRef + responseObject carry uid and resourceVersion rv.
func mutationEvent(verb, uid, rv, username string) auditv1.Event {
	const namespace, name = "team-a", "web"
	body := fmt.Sprintf(`{"apiVersion":"apps/v1","kind":"Deployment",`+
		`"metadata":{"name":%q,"namespace":%q,"uid":%q,"resourceVersion":%q}}`, name, namespace, uid, rv)
	return auditv1.Event{
		AuditID:        "audit-1",
		Verb:           verb,
		Stage:          auditv1.StageResponseComplete,
		StageTimestamp: metav1.MicroTime{Time: time.Now()},
		User:           authnv1.UserInfo{Username: username},
		ObjectRef: &auditv1.ObjectReference{
			APIGroup:   "apps",
			APIVersion: "v1",
			Resource:   "deployments",
			Namespace:  namespace,
			Name:       name,
			UID:        k8stypes.UID(uid),
		},
		ResponseObject: &runtime.Unknown{Raw: []byte(body)},
	}
}

func appsDeploymentGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
}

// collectionDeleteEvent is one name-less collection delete over count objects.
func collectionDeleteEvent(selector string, count int) auditv1.Event {
	items := make([]string, 0, count)
	for i := range count {
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"cm-%d","namespace":"team-a","uid":"uid-%d"}}`, i, i))
	}
	uri := "/api/v1/namespaces/team-a/configmaps"
	if selector != "" {
		uri += "?labelSelector=" + selector
	}
	return auditv1.Event{
		AuditID:    "dc-1",
		Verb:       "deletecollection",
		Stage:      auditv1.StageResponseComplete,
		User:       authnv1.UserInfo{Username: "alice"},
		RequestURI: uri,
		ObjectRef: &auditv1.ObjectReference{
			Resource: "configmaps", Namespace: "team-a", APIVersion: "v1",
		},
		ResponseObject: &runtime.Unknown{
			Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMapList","items":[` + strings.Join(items, ",") + `]}`),
		},
	}
}

func TestAuthorFactFromEvent_CollectionCarriesScopeSelectorAndUIDs(t *testing.T) {
	fact, groupResource, ok := AuthorFactFromEvent(t.Context(), collectionDeleteEvent("app%3Dweb", 2), 0)
	require.True(t, ok, "a name-less deletecollection is the case that DOES produce a fact")
	require.Equal(t, "configmaps", groupResource.Resource)
	require.Equal(t, "team-a", fact.Namespace)
	require.Equal(t, "app=web", fact.LabelSelector)
	require.Equal(t, []string{"uid-0", "uid-1"}, fact.UIDs)
	require.Empty(t, fact.UID, "a collection request names no object")
}

func TestAuthorFactFromEvent_UIDSetIsDroppedPastTheCapAndCounted(t *testing.T) {
	reader, err := telemetry.InitTestExporter()
	require.NoError(t, err)

	fact, _, ok := AuthorFactFromEvent(t.Context(), collectionDeleteEvent("", DefaultCollectionUIDCap+1), 0)
	require.True(t, ok)
	// The fact degrades to scope matching, which is already correct — and says so in the metrics,
	// so "we fell back to scope" is visible rather than inferred.
	require.Nil(t, fact.UIDs)
	require.Empty(t, fact.LabelSelector)

	degraded, found := telemetry.CollectInt64Sum(reader,
		"gitopsreverser_attribution_collection_without_uidset_total",
		map[string]string{"reason": "uid_cap"})
	require.True(t, found)
	require.Equal(t, int64(1), degraded)
}

func TestAuthorFactFromEvent_BodylessCollectionStillProducesAFact(t *testing.T) {
	event := collectionDeleteEvent("", 0)
	event.ResponseObject = nil

	// The shape a production cluster with --audit-webhook-truncate-enabled actually sends, and the
	// one the old expander gave up on entirely.
	fact, _, ok := AuthorFactFromEvent(t.Context(), event, 0)
	require.True(t, ok)
	require.Nil(t, fact.UIDs)
	require.Equal(t, "alice", fact.Author)
}

func TestAuthorFactFromEvent_EventsThatCanNameNobody(t *testing.T) {
	cases := map[string]auditv1.Event{
		"no objectRef": {Verb: "create", User: authnv1.UserInfo{Username: "alice"}},
		"no resource": {
			Verb: "create", User: authnv1.UserInfo{Username: "alice"},
			ObjectRef: &auditv1.ObjectReference{APIGroup: "apps"},
		},
		"no user": {
			Verb:      "create",
			ObjectRef: &auditv1.ObjectReference{Resource: "configmaps", Name: "cm"},
		},
		"no resolvable name on an object verb": {
			Verb: "create", User: authnv1.UserInfo{Username: "alice"},
			ObjectRef: &auditv1.ObjectReference{Resource: "configmaps"},
		},
	}
	for name, event := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, ok := AuthorFactFromEvent(t.Context(), event, 0)
			require.False(t, ok)
		})
	}
}

func TestAuthorFactFromEvent_ObjectWriteCarriesTheIdentityTheJoinNeeds(t *testing.T) {
	fact, groupResource, ok := AuthorFactFromEvent(t.Context(), mutationEvent("update", "uid-1", "101", "alice"), 0)
	require.True(t, ok)
	require.Equal(t, "apps", groupResource.Group)
	require.Equal(t, "deployments", groupResource.Resource)
	require.Equal(t, "uid-1", fact.UID)
	require.Equal(t, "101", fact.ResourceVersion)
	require.Equal(t, "alice", fact.Author)
	require.NotEmpty(t, fact.StageTimestamp)
	// An ordinary write is about one object, so it carries no collection fields.
	require.Empty(t, fact.LabelSelector)
	require.Nil(t, fact.UIDs)
}

// TestAuthorFactFromEvent_MarksTheWriteThatCreatedTheObject: a create, or a patch answered 201
// Created (server-side apply making the object), is marked Created; any other write is not.
func TestAuthorFactFromEvent_MarksTheWriteThatCreatedTheObject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verb    string
		code    int32
		created bool
	}{
		{name: "create", verb: "create", code: 201, created: true},
		{name: "server-side apply of a new object", verb: "patch", code: 201, created: true},
		{name: "patch", verb: "patch", code: 200},
		{name: "update", verb: "update", code: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := mutationEvent(tc.verb, "uid-1", "101", "alice")
			event.ResponseStatus = &metav1.Status{Code: tc.code}
			fact, _, ok := AuthorFactFromEvent(t.Context(), event, 0)
			require.True(t, ok)
			require.Equal(t, tc.created, fact.Created)
		})
	}
}

// TestAuthorFact_UnmarshalRefusesAFactThatNamesNobody pins the wire contract. A fact exists to name
// somebody, so `author` is the one required field, and missing, null, and empty are one violation
// rather than three. Go cannot state that as a type — every type has a constructible zero value, and
// encoding/json writes exported fields past any constructor — so the boundary holds it instead.
func TestAuthorFact_UnmarshalRefusesAFactThatNamesNobody(t *testing.T) {
	refused := map[string]string{
		"author missing": `{"uid":"uid-1","verb":"update"}`,
		"author null":    `{"uid":"uid-1","author":null,"verb":"update"}`,
		"author empty":   `{"uid":"uid-1","author":"","verb":"update"}`,
	}
	for name, payload := range refused {
		t.Run(name, func(t *testing.T) {
			var fact AuthorFact
			err := json.Unmarshal([]byte(payload), &fact)
			require.ErrorIs(t, err, errFactWithoutAuthor)
		})
	}

	// A named actor decodes intact, fields and all — the check refuses a fact, it does not filter one.
	var fact AuthorFact
	require.NoError(t, json.Unmarshal(
		[]byte(`{"uid":"uid-1","author":"alice","email":"a@x.io","verb":"update","uids":["a","b"]}`), &fact))
	require.Equal(t, "alice", fact.Author)
	require.Equal(t, "a@x.io", fact.Email)
	require.Equal(t, []string{"a", "b"}, fact.UIDs)

	// A batch is refused as a whole when any fact in it violates the contract: the entry is the unit
	// the transport can skip, and a partially-absorbed batch would hide the violation.
	_, err := decodeFactBatch([]byte(`[{"author":"alice"},{"author":""}]`))
	require.ErrorIs(t, err, errFactWithoutAuthor)
}

// scaleEvent is a `kubectl scale` of namespace/name in groupResource as the API server audits it: the
// objectRef names the parent and the subresource but carries no uid, and the response is the
// autoscaling/v1 Scale, whose metadata is the parent's uid and the resourceVersion the write produced.
// The API server builds a custom resource's Scale the same way as a built-in's
// (apiextensions-apiserver's scaleFromCustomResource).
func scaleEvent(groupResource schema.GroupResource, uid, rv string) auditv1.Event {
	const namespace, name = "team-a", "web"
	body := fmt.Sprintf(`{"apiVersion":"autoscaling/v1","kind":"Scale",`+
		`"metadata":{"name":%q,"namespace":%q,"uid":%q,"resourceVersion":%q},`+
		`"spec":{"replicas":3},"status":{"replicas":1}}`, name, namespace, uid, rv)
	return auditv1.Event{
		AuditID:        "scale-1",
		Verb:           "patch",
		Stage:          auditv1.StageResponseComplete,
		StageTimestamp: metav1.MicroTime{Time: time.Now()},
		User:           authnv1.UserInfo{Username: "alice"},
		ObjectRef: &auditv1.ObjectReference{
			APIGroup:    groupResource.Group,
			APIVersion:  "v1",
			Resource:    groupResource.Resource,
			Subresource: "scale",
			Namespace:   namespace,
			Name:        name,
		},
		ResponseStatus: &metav1.Status{Code: 200},
		ResponseObject: &runtime.Unknown{Raw: []byte(body)},
	}
}

// A scale names who scaled the parent: its fact is keyed by the parent's type, uid and the
// resourceVersion the scale produced, which is what the parent's MODIFIED watch event joins on. A
// custom resource's scale joins the same way as a Deployment's.
func TestAuthorFactFromEvent_AScaleIsAttributedToItsParentsWatchEvent(t *testing.T) {
	for _, groupResource := range []schema.GroupResource{
		{Group: "apps", Resource: "deployments"},
		{Group: "example.com", Resource: "widgets"},
	} {
		t.Run(groupResource.String(), func(t *testing.T) {
			fact, factType, ok := AuthorFactFromEvent(t.Context(), scaleEvent(groupResource, "uid-1", "101"), 0)
			require.True(t, ok)
			require.Equal(t, groupResource, factType, "the fact is about the parent's type, not the subresource")

			harness := newFactIndexHarness(t, FactIndexConfig{})
			harness.publish(FactStreamKeyFor("prod-eu-1", factType), fact)
			resolution := harness.resolve(FactQuery{
				AuditRoute:      "prod-eu-1",
				GroupResource:   groupResource,
				UID:             "uid-1",
				ResourceVersion: "101",
				Namespace:       "team-a",
				ExactCapable:    true,
			})
			require.Equal(t, AttributionUIDVersion, resolution.Result)
			require.Equal(t, "alice", resolution.Fact.Author)
		})
	}
}
