// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The reason of a run ends in the status of the FolderApplier and of the claim, and an API server or an
// admission webhook can quote a value it refuses. So about a Secret, a reason says what was refused, by field,
// and never what the API server said of it.

func isSecret(obj client.Object) bool {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}

// withheldError is an answer of the API server without its message. What it wraps tells a conflict from a
// refusal, and is never printed.
type withheldError struct {
	err  error
	text string
}

func (w *withheldError) Error() string { return w.text }

func (w *withheldError) Unwrap() error { return w.err }

// withhold is err without what the API server said, for a request about a Secret.
func withhold(err error) error {
	var status apierrors.APIStatus
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &status):
		return &withheldError{err, "the API server gave no answer that can be read"}
	}
	answer := status.Status()
	text := fmt.Sprintf("the API server answered %d %s, and its message is left out, since it can quote a "+
		"value of the Secret", answer.Code, answer.Reason)
	if answer.Details != nil {
		var fields []string
		for _, cause := range answer.Details.Causes {
			if cause.Field != "" {
				fields = append(fields, fmt.Sprintf("%s (%s)", cause.Field, cause.Type))
			}
		}
		if len(fields) > 0 {
			text += ": " + strings.Join(fields, ", ")
		}
	}
	return &withheldError{err, text}
}
