// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// KubeAuthorizer checks a caller with the API server of the cluster the applier runs in, as
// controller-runtime's metrics filter does: a TokenReview of the bearer token, for Audience only, and a
// SubjectAccessReview of the call as a custom verb on the DirectApplier. Answers are kept for TTL, so a
// run followed by describe every few hundred milliseconds asks the API server once.
type KubeAuthorizer struct {
	Client kubernetes.Interface
	// Audience is the only audience a token is taken for.
	Audience string
	// TTL is how long an answer is kept. Defaults to ten seconds.
	TTL time.Duration
	// Now is the clock; defaults to time.Now.
	Now func() time.Time

	mu      sync.Mutex
	tokens  map[string]cachedCaller
	answers map[accessKey]cachedAnswer
}

type cachedCaller struct {
	caller Caller
	ok     bool
	until  time.Time
}

type accessKey struct {
	user string
	key  types.NamespacedName
	verb Verb
}

type cachedAnswer struct {
	allowed bool
	until   time.Time
}

// maxCached bounds each cache: past it, the cache starts empty again.
const maxCached = 1024

const defaultAuthTTL = 10 * time.Second

// Authenticate reads the bearer token of r and asks the API server whose it is, for Audience.
func (k *KubeAuthorizer) Authenticate(r *http.Request) (Caller, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return Caller{}, false
	}
	now := k.now()
	k.mu.Lock()
	if c, hit := k.tokens[token]; hit && now.Before(c.until) {
		k.mu.Unlock()
		return c.caller, c.ok
	}
	k.mu.Unlock()

	review, err := k.Client.AuthenticationV1().TokenReviews().Create(r.Context(), &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{k.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return Caller{}, false
	}
	st := review.Status
	ok = st.Authenticated && slices.Contains(st.Audiences, k.Audience)
	caller := Caller{Username: st.User.Username, UID: st.User.UID, Groups: st.User.Groups}
	if len(st.User.Extra) > 0 {
		caller.Extra = map[string][]string{}
		for name, values := range st.User.Extra {
			caller.Extra[name] = values
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.tokens == nil || len(k.tokens) >= maxCached {
		k.tokens = map[string]cachedCaller{}
	}
	k.tokens[token] = cachedCaller{caller: caller, ok: ok, until: now.Add(k.ttl())}
	return caller, ok
}

// Allowed asks the API server whether caller may make the call verb on the DirectApplier key names.
func (k *KubeAuthorizer) Allowed(ctx context.Context, caller Caller, key types.NamespacedName, verb Verb) bool {
	now := k.now()
	ak := accessKey{user: caller.Username, key: key, verb: verb}
	k.mu.Lock()
	if a, hit := k.answers[ak]; hit && now.Before(a.until) {
		k.mu.Unlock()
		return a.allowed
	}
	k.mu.Unlock()

	extra := map[string]authorizationv1.ExtraValue{}
	for name, values := range caller.Extra {
		extra[name] = values
	}
	review, err := k.Client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: caller.Username, UID: caller.UID, Groups: caller.Groups, Extra: extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group: v1alpha3.GroupVersion.Group, Resource: "directappliers", Verb: string(verb),
				Namespace: key.Namespace, Name: key.Name,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false
	}
	allowed := review.Status.Allowed && !review.Status.Denied
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.answers == nil || len(k.answers) >= maxCached {
		k.answers = map[accessKey]cachedAnswer{}
	}
	k.answers[ak] = cachedAnswer{allowed: allowed, until: now.Add(k.ttl())}
	return allowed
}

func (k *KubeAuthorizer) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *KubeAuthorizer) ttl() time.Duration {
	if k.TTL > 0 {
		return k.TTL
	}
	return defaultAuthTTL
}
