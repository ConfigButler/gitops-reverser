// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// refusingStore refuses to store a run's inventory.
type refusingStore struct{ *MemoryStore }

func (s refusingStore) Save(ctx context.Context, st State) error {
	if st.Operation != nil && st.Operation.Phase == protocol.PhaseRunning && len(st.Inventory) > 0 {
		return errors.New("etcdserver: request is too large")
	}
	return s.MemoryStore.Save(ctx, st)
}

// holdMany has the inventory hold more objects than fit the status, whatever the next folder adds.
func (fx *fixture) holdMany() {
	st := State{}
	for i := range 12000 {
		st.Inventory = append(st.Inventory, InventoryEntry{
			APIVersion: "v1", Kind: "ConfigMap", Namespace: fx.ns, Name: fmt.Sprintf("cm-%05d", i),
		})
	}
	require.NoError(fx.t, fx.store.Save(context.Background(), st))
}

// Every way a run fails has its code: in the report's end, in describe, and in the operation that is
// stored, through the FolderApplier's status and back.
func TestScenario_AFailedRunSaysWhyAsACode(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		cause  protocol.Cause
		before func(fx *fixture, f *faults)
		files  func(ns string) map[string]string
	}{
		{cause: protocol.CauseBuildFailed, files: func(string) map[string]string {
			return map[string]string{"apps/web/kustomization.yaml": kustomizationYAML("gone.yaml")}
		}},
		{cause: protocol.CauseTooLarge, before: func(fx *fixture, _ *faults) { fx.holdMany() }},
		{cause: protocol.CauseOwnedByAnother, before: func(fx *fixture, _ *faults) {
			other := configMap(fx.ns, "settings", map[string]any{"color": "red"})
			other.SetAnnotations(map[string]string{protocol.OwnerAnnotation: "test/other"})
			applyAs(fx.t, other, fieldManagerOf("test/other"))
		}},
		{cause: protocol.CauseWriteRefused, before: func(_ *fixture, f *faults) {
			f.add("configmaps", "settings", forbidden)
		}},
		{cause: protocol.CauseWriteRefused, files: func(string) map[string]string { return webFolder("no-such-namespace", 1) }},
		{cause: protocol.CauseNoAnswer, before: func(_ *fixture, f *faults) {
			f.add("configmaps", "settings", landsWithoutAnswer(nil))
		}},
		{cause: protocol.CausePruneFailed, before: func(fx *fixture, f *faults) {
			require.Equal(fx.t, protocol.PhaseSucceeded,
				fx.run(webFolder(fx.ns, 1, "alpha")).Phase)
			f.addDelete("flag-alpha", forbidden)
		}},
		{cause: protocol.CauseTimedOut, before: func(fx *fixture, f *faults) {
			cfg, c, _ := fx.applier.settings()
			cfg.Timeout = 500 * time.Millisecond
			fx.applier.Update(cfg, c, c.RESTMapper())
			f.add("configmaps", "settings", func(_ http.RoundTripper, req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
		}},
		{cause: protocol.CauseStateNotStored, before: func(fx *fixture, _ *faults) {
			fx.applier.store = refusingStore{fx.store}
		}},
	} {
		t.Run(string(tc.cause), func(t *testing.T) {
			fx := newFixture(t, "f-"+strings.ToLower(string(tc.cause)), true)
			f := &faults{}
			fx.withFaults(f)
			if tc.before != nil {
				tc.before(fx, f)
			}
			files := webFolder(fx.ns, 1)
			if tc.files != nil {
				files = tc.files(fx.ns)
			}
			run := fx.run(files)
			require.Equal(t, protocol.PhaseFailed, run.Phase)
			require.Equal(t, tc.cause, run.Cause, run.Reason)
			require.NotEmpty(t, run.Reason)
			require.Equal(t, tc.cause == protocol.CauseOwnedByAnother, len(run.OwnedByAnother) > 0)

			d, err := fx.applier.Describe(ctx)
			require.NoError(t, err)
			st, err := fx.store.Load(ctx)
			require.NoError(t, err)
			var status v1alpha3.FolderApplierStatus
			setState(&status, st)
			for where, op := range map[string]*protocol.Operation{
				"describe": d.Operation, "the state": st.Operation, "the status": stateOf(status).Operation,
			} {
				require.Equal(t, run.Cause, op.Cause, where)
				require.Equal(t, run.Reason, op.Reason, where)
				require.Equal(t, run.OwnedByAnother, op.OwnedByAnother, where)
			}
		})
	}
}

// A folder that does not fit the status fails before anything is written, and so does one that is encrypted.
func TestScenario_ARunThatCannotBeRecordedOrReadWritesNothing(t *testing.T) {
	encrypted := func(ns string) map[string]string {
		files := webFolder(ns, 1)
		files["apps/web/kustomization.yaml"] += "  - secret.yaml\n"
		files["apps/web/secret.yaml"] = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\ndata:\n  motto: ENC[x]\n" +
			"sops:\n  mac: ENC[y]\n"
		return files
	}
	for _, name := range []string{"too large", "encrypted"} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "f-nothing-written", true)
			files := encrypted(fx.ns)
			if name == "too large" {
				files = webFolder(fx.ns, 1)
				fx.holdMany()
			}
			f := &faults{}
			writes := 0
			fx.config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
				return f.wrap(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet {
						writes++
					}
					return rt.RoundTrip(req)
				}))
			}
			fx.restart(true)
			run := fx.run(files)
			require.Equal(t, protocol.PhaseFailed, run.Phase)
			require.Empty(t, run.Written)
			require.Zero(t, writes)
		})
	}
}

// The reason names every object of a folder of another FolderApplier, so it is cut: the status has no room for
// it twice.
func TestShorten_CutsALongReasonAtACharacter(t *testing.T) {
	require.Equal(t, "short", shorten("short"))
	long := shorten(strings.Repeat("é", maxReasonBytes))
	require.Less(t, len(long), maxReasonBytes+40)
	require.Contains(t, long, fmt.Sprintf("(%d bytes more)", maxReasonBytes))
	raw, err := json.Marshal(long)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "�")
}
