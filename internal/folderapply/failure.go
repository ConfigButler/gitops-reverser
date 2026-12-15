// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// failure is an error that ends a run, with the code it ends with.
type failure struct {
	cause protocol.Cause
	err   error
	// owned are the objects another FolderApplier applies, for CauseOwnedByAnother.
	owned []protocol.OwnedObject
}

func (f *failure) Error() string { return f.err.Error() }

func (f *failure) Unwrap() error { return f.err }

// failed is err with the code the run ends with; one that has a code already keeps it. Nil for no error.
func failed(cause protocol.Cause, err error) error {
	var known *failure
	if err == nil || errors.Is(err, errKilled) || errors.As(err, &known) {
		return err
	}
	return &failure{cause: cause, err: err}
}

// endOfRun is the end event of a run err ended: a success when it is nil. ctx is the run's: once
// spec.timeout ran out, that is why it ended, whatever it was cut off in.
func endOfRun(ctx context.Context, err error) protocol.Event {
	end := protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded}
	if err == nil {
		return end
	}
	end.Phase, end.Reason = protocol.PhaseFailed, shorten(err.Error())
	var known *failure
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		end.Cause = protocol.CauseTimedOut
	case errors.As(err, &known):
		end.Cause, end.OwnedByAnother = known.cause, known.owned
	case isAmbiguous(err):
		end.Cause = protocol.CauseNoAnswer
	default:
		end.Cause = protocol.CauseWriteRefused
	}
	return end
}

// maxReasonBytes bounds a run's reason, which can name every object of a folder: it is stored in the
// FolderApplier's status beside the inventory.
const maxReasonBytes = 4 << 10

// shorten cuts a reason that is too long, at a character, and says so.
func shorten(reason string) string {
	if len(reason) <= maxReasonBytes {
		return reason
	}
	cut := maxReasonBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return fmt.Sprintf("%s ... (%d bytes more)", reason[:cut], len(reason)-cut)
}
