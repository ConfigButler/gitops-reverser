// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// The templates used to be validated on the GitProvider. They moved with the field rather than
// being dropped: a template that will not parse otherwise has no symptom except a commit that
// never happens, discovered from a log line nobody is reading.
func TestValidateCommitConfig(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spec  *configbutleraiv1alpha3.GitTargetCommitSpec
		ok    bool
		saysA string
	}{
		{
			name: "no commit stanza at all",
			ok:   true,
		},
		{
			name: "an empty stanza is the defaults",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{},
			ok:   true,
		},
		{
			name: "a valid window and template",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				Window: &configbutleraiv1alpha3.CommitWindowSettings{IdleTimeout: &metav1.Duration{Duration: 30 * time.Second}},
				Message: &configbutleraiv1alpha3.CommitMessageSpec{
					LiveTemplate: "chore(mirror): {{.Count}} by {{.Author}}",
				},
			},
			ok: true,
		},
		{
			name: "zero is a real choice, not an omission",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				Window: &configbutleraiv1alpha3.CommitWindowSettings{IdleTimeout: &metav1.Duration{}, MaxDuration: &metav1.Duration{}},
			},
			ok: true,
		},
		{
			name: "an unparseable live template",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				Message: &configbutleraiv1alpha3.CommitMessageSpec{LiveTemplate: "{{.Author"},
			},
			saysA: "spec.commit.message",
		},
		{
			// The renamed reconcile field reaches an operator HERE, on the Validated condition,
			// so the message has to name the new spelling. Reaching it through the controller
			// (not just ValidateCommitConfig) is the point: this is the text someone upgrading
			// into a stored template actually reads.
			name: "a reconcile template still naming the retired Revision",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				Message: &configbutleraiv1alpha3.CommitMessageSpec{
					ReconcileTemplate: "chore: reconcile {{.Count}} at {{.Revision}}",
				},
			},
			saysA: "{{.ResourceVersion}}",
		},
		{
			name: "a change-key pattern with one group",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				ChangeKey: &configbutleraiv1alpha3.ChangeKeySpec{FromAuditID: `edit/([a-z0-9-]+)/.+`},
			},
			ok: true,
		},
		{
			name: "a change-key pattern without a group",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				ChangeKey: &configbutleraiv1alpha3.ChangeKeySpec{FromAuditID: `edit/.+`},
			},
			saysA: "spec.commit.changeKey.fromAuditID: has 0 capture groups",
		},
		{
			name: "a change-key pattern that does not compile",
			spec: &configbutleraiv1alpha3.GitTargetCommitSpec{
				ChangeKey: &configbutleraiv1alpha3.ChangeKeySpec{FromAuditID: `edit/([a-z]+`},
			},
			saysA: "spec.commit.changeKey.fromAuditID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &configbutleraiv1alpha3.GitTarget{}
			target.Spec.Commit = tc.spec

			ok, msg := validateCommitConfig(target)

			if tc.ok {
				assert.True(t, ok, msg)
				assert.Empty(t, msg)
				return
			}
			assert.False(t, ok)
			assert.Contains(t, msg, tc.saysA,
				"the message must name the field an operator has to edit")
		})
	}
}
