// SPDX-License-Identifier: Apache-2.0

package directapply

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

// sizedFolder is n ConfigMaps of about valueBytes of data each.
func sizedFolder(ns string, n, valueBytes int) map[string]string {
	var docs []string
	value := strings.Repeat("x", valueBytes)
	for i := range n {
		docs = append(docs, fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-%04d\n"+
			"  labels:\n    app.kubernetes.io/name: web\ndata:\n  value: %q\n  index: %q\n", i, value, strconv.Itoa(i)))
	}
	return map[string]string{
		"apps/web/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"namespace: " + ns + "\nresources:\n  - configmaps.yaml\n",
		"apps/web/configmaps.yaml": strings.Join(docs, "---\n"),
	}
}

// The applier's stored state, which a DirectApplier's status will hold within the API server's limit
// on one object (about 1.5 MB): the inventory, and the plan stored before the writes.
func TestStoredState_SizeGrowsWithTheFolder(t *testing.T) {
	for _, tc := range []struct {
		objects, valueBytes int
	}{{75, 16}, {500, 16}, {75, 4096}} {
		eachStrategy(t, func(t *testing.T, strategy Strategy) {
			fx := newFixtureWith(t, strategy, fmt.Sprintf("s-size-%d-%d", tc.objects, tc.valueBytes), true)
			events := fx.run(protocol.ModeApply, sizedFolder(fx.ns, tc.objects, tc.valueBytes))
			require.Equal(t, protocol.PhaseSucceeded, endOf(t, events).Phase)
			st, err := fx.store.Load(context.Background())
			require.NoError(t, err)
			inventory, err := json.Marshal(st.Inventory)
			require.NoError(t, err)
			plan, err := json.Marshal(st.Plan)
			require.NoError(t, err)
			t.Logf("%s, %d ConfigMaps of %d bytes: inventory %d bytes, stored plan %d bytes",
				strategy, tc.objects, tc.valueBytes, len(inventory), len(plan))
		})
	}
}
