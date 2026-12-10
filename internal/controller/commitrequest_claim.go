// SPDX-License-Identifier: Apache-2.0

package controller

import (
	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// requestClaim is what the owner established about a request before it attached it: who created it, and
// which GitTarget admitted it. It is kept in memory (CommitRequestsInFlight) and never read back from the
// status, which only reports the author: whoever may write commitrequests/status could put another
// person's name there, and on a source cluster that can be an ordinary tenant.
type requestClaim struct {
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
