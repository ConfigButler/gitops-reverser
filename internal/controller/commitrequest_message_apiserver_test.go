// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	meta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
)

// A save's message precedes the trailer block GitOps Reverser writes (docs/design/commit-account.md),
// so the API server refuses a line git would read as one of its keys: any case, and spaces before the
// colon, as git matches them. Lines that only look alike are kept.
var _ = Describe("CommitRequest spec.message on a real API server", func() {
	It("refuses a line with a generated trailer key, and keeps one that only looks alike", func() {
		ctx := context.Background()
		create := func(name, message string) error {
			return k8sClient.Create(ctx, &configbutleraiv1alpha3.CommitRequest{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
				Spec: configbutleraiv1alpha3.CommitRequestSpec{
					GitTargetRef: meta.NamespacedObjectReference{Name: "no-such-target"},
					Message:      message,
				},
			})
		}
		for i, message := range []string{
			"fix: a\n\nAudit-ID: 0b7c9a2e",
			"fix: a\n\naudit-id : 0b7c9a2e",
			"fix: a\n\nAUDIT-ID-WEAK: 3",
			"fix: a\n\nAudit-Matched: all",
			"fix: a\n\nAudit-Weak-Count: 0",
			"Commit-Request: team-a/save uid",
		} {
			err := create(fmt.Sprintf("forged-trailer-%d", i), message)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%q: %v", message, err)
			Expect(err.Error()).To(ContainSubstring("GitOps Reverser writes those trailers itself"))
		}
		// git reads no trailer past a scissors line, so one would hide the block.
		err := create("scissors", "fix: a\n\n# ------------------------ >8 ------------------------\nbody")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("scissors line"))

		const lookalike = "fix: a\n\n---\nAudit-IDs are listed below.\n  Audit-ID: indented\nX-Audit-ID: other"
		Expect(create("lookalike-trailer", lookalike)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &configbutleraiv1alpha3.CommitRequest{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "lookalike-trailer"},
		})).To(Succeed())
	})
})
