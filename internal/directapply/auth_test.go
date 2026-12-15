// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// fakeKube answers TokenReviews and SubjectAccessReviews: the token "operator-token" is the operator's
// ServiceAccount for audience "gitops-reverser-applier", and that ServiceAccount may "describe" and
// "apply" the DirectApplier team-a/web.
func fakeKube(reviews *int) *fake.Clientset {
	c := fake.NewClientset()
	c.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		*reviews++
		review := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview) //nolint:forcetypeassert // the reactor's own kind
		if review.Spec.Token == "operator-token" {
			review.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true, Audiences: review.Spec.Audiences,
				User: authenticationv1.UserInfo{Username: "system:serviceaccount:gitops-reverser:gitops-reverser"},
			}
		}
		return true, review, nil
	})
	c.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		*reviews++
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview) //nolint:forcetypeassert // the reactor's own kind
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = review.Spec.User == "system:serviceaccount:gitops-reverser:gitops-reverser" &&
			attrs.Group == "configbutler.ai" && attrs.Resource == "directappliers" &&
			attrs.Namespace == "team-a" && attrs.Name == "web" && (attrs.Verb == "describe" || attrs.Verb == "apply")
		return true, review, nil
	})
	return c
}

func bearer(token string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

// A caller is the identity the API server finds for its token, for the applier's audience only, and
// may make a call only when RBAC grants the verb on that DirectApplier. Answers are kept for a while.
func TestKubeAuthorizer_AnswersOnlyATokenOfItsAudienceThatRBACGrantsTheVerb(t *testing.T) {
	var reviews int
	now := time.Now()
	auth := &KubeAuthorizer{Client: fakeKube(&reviews), Audience: "gitops-reverser-applier",
		Now: func() time.Time { return now }}
	web := types.NamespacedName{Namespace: "team-a", Name: "web"}

	_, ok := auth.Authenticate(bearer(""))
	require.False(t, ok, "no token")
	_, ok = auth.Authenticate(bearer("someone-else"))
	require.False(t, ok, "a token the API server does not know")

	caller, ok := auth.Authenticate(bearer("operator-token"))
	require.True(t, ok)
	require.True(t, auth.Allowed(context.Background(), caller, web, VerbDescribe))
	require.False(t, auth.Allowed(context.Background(), caller, web, VerbPlan), "plan is not granted")
	require.False(t, auth.Allowed(context.Background(), caller, types.NamespacedName{Namespace: "team-b", Name: "web"},
		VerbApply), "another DirectApplier")

	before := reviews
	_, _ = auth.Authenticate(bearer("operator-token"))
	require.True(t, auth.Allowed(context.Background(), caller, web, VerbDescribe))
	require.Equal(t, before, reviews, "kept answers ask the API server nothing")

	now = now.Add(time.Minute)
	_, _ = auth.Authenticate(bearer("operator-token"))
	require.Greater(t, reviews, before, "an answer kept past its TTL is asked again")
}

// A token the API server authenticated for another audience is refused.
func TestKubeAuthorizer_RefusesATokenOfAnotherAudience(t *testing.T) {
	var reviews int
	c := fakeKube(&reviews)
	c.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview) //nolint:forcetypeassert // the reactor's own kind
		review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"kubernetes"}}
		return true, review, nil
	})
	auth := &KubeAuthorizer{Client: c, Audience: "gitops-reverser-applier"}
	_, ok := auth.Authenticate(bearer("operator-token"))
	require.False(t, ok)
}

// Every refusal looks like an unknown path: no token, a caller RBAC does not grant the verb, an
// unknown DirectApplier, and a path outside the prefix all answer 404.
func TestHost_EveryRefusalLooksLikeAnUnknownPath(t *testing.T) {
	var reviews int
	host := &Host{Authorizer: &KubeAuthorizer{Client: fakeKube(&reviews), Audience: "gitops-reverser-applier"}}
	host.Serve(types.NamespacedName{Namespace: "team-a", Name: "web"},
		New(Config{Repository: "r", Branch: "main"}, nil, nil, &MemoryStore{}))
	srv := httptest.NewServer(host)
	t.Cleanup(srv.Close)

	get := func(path, token string) int {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	require.Equal(t, http.StatusOK, get("/appliers/team-a/web", "operator-token"))
	require.Equal(t, http.StatusNotFound, get("/appliers/team-a/web", ""))
	require.Equal(t, http.StatusNotFound, get("/appliers/team-a/web", "someone-else"))
	require.Equal(t, http.StatusNotFound, get("/appliers/team-a/other", "operator-token"))
	require.Equal(t, http.StatusNotFound, get("/appliers/team-a", "operator-token"))
	require.Equal(t, http.StatusNotFound, get("/elsewhere", "operator-token"))
	require.Equal(t, http.StatusNotFound, get("/appliers/team-a/web/runs/none", "operator-token"))
}

func TestSplitPath_ReadsTheDirectApplierAndTheRest(t *testing.T) {
	for _, tc := range []struct {
		path string
		key  types.NamespacedName
		rest string
		ok   bool
	}{
		{path: "/appliers/a/b", key: types.NamespacedName{Namespace: "a", Name: "b"}, ok: true},
		{path: "/appliers/a/b/apply", key: types.NamespacedName{Namespace: "a", Name: "b"}, rest: "apply", ok: true},
		{path: "/appliers/a/b/runs/x", key: types.NamespacedName{Namespace: "a", Name: "b"}, rest: "runs/x", ok: true},
		{path: "/appliers/a"},
		{path: "/appliers//b"},
		{path: "/other/a/b"},
	} {
		key, rest, ok := splitPath(tc.path)
		require.Equal(t, tc.ok, ok, tc.path)
		require.Equal(t, tc.key, key, tc.path)
		require.Equal(t, tc.rest, rest, tc.path)
	}
}
