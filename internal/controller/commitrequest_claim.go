// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// requestClaim is what the owner established about a request before it attached it: who created it, and
// which GitTarget admitted it. The status reports the author for people to read. It is never read back,
// because whoever may write commitrequests/status could put another person's name there, and on a
// source cluster that can be an ordinary tenant.
type requestClaim struct {
	uid types.UID
	// author is the request's creator, with the name and email their login carried; zero when no fact
	// named one.
	author      git.UserInfo
	attribution git.AttributionOutcome
	// gitTargetUID is the GitTarget that admitted the request. One that replaced it admitted nothing.
	gitTargetUID string
}

// reported is the claim's author as status.author says it.
func (r requestClaim) reported() *configbutleraiv1alpha3.AttributedAuthor {
	return &configbutleraiv1alpha3.AttributedAuthor{
		Username: r.author.Username, Attribution: r.attribution.Reported(),
	}
}

// requestClaims holds the claim of each request being saved, by path, name and UID, from the write of
// its first status until it is finished or gone. The reconciler, or the source-cluster server, holds
// one for every core it builds, as it holds barrierNotes. It is in memory: after a restart the owner
// finds a request that says it is claimed and that it does not know, and establishes both facts again
// (commitRequestCore.claim). A nil one holds nothing, so every step establishes them again.
type requestClaims struct {
	claims sync.Map // inFlightKey -> requestClaim
}

// of is the claim of cr on path p; known is false for a request this process did not claim.
func (r *requestClaims) of(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) (requestClaim, bool) {
	if r == nil {
		return requestClaim{}, false
	}
	value, ok := r.claims.Load(noteKey(p, client.ObjectKeyFromObject(cr)))
	if !ok {
		return requestClaim{}, false
	}
	claim, _ := value.(requestClaim)
	if claim.uid != cr.UID {
		return requestClaim{}, false
	}
	return claim, true
}

// remember records cr's claim on path p.
func (r *requestClaims) remember(
	p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest, claim requestClaim,
) {
	if r == nil {
		return
	}
	claim.uid = cr.UID
	r.claims.Store(noteKey(p, client.ObjectKeyFromObject(cr)), claim)
}

// drop removes cr's own claim, and keeps that of a newer request of the same name.
func (r *requestClaims) drop(p commitRequestPath, cr *configbutleraiv1alpha3.CommitRequest) {
	if claim, known := r.of(p, cr); known {
		r.claims.CompareAndDelete(noteKey(p, client.ObjectKeyFromObject(cr)), claim)
	}
}

// forget drops the claim of the request at key on path p, which is gone or finished.
func (r *requestClaims) forget(p commitRequestPath, key types.NamespacedName) {
	if r == nil {
		return
	}
	r.claims.Delete(noteKey(p, key))
}
