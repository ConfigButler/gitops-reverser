// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/ConfigButler/gitops-reverser/internal/types"
)

// secretVersion is one version of a Secret, as the watch delivers it.
func secretVersion(name, uid, resourceVersion string) Event {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("Secret")
	obj.SetNamespace("default")
	obj.SetName(name)
	obj.SetUID(k8stypes.UID(uid))
	obj.SetResourceVersion(resourceVersion)
	return Event{
		Object:     obj,
		Identifier: types.ResourceIdentifier{Version: "v1", Resource: "secrets", Namespace: "default", Name: name},
	}
}

func encryptVersion(t *testing.T, writer *contentWriter, event Event, plain string) {
	t.Helper()
	_, err := writer.encryptSensitiveContent(context.Background(), placementTarget{}, event, []byte(plain))
	require.NoError(t, err)
}

// Rotating one Secret through many versions keeps one entry: an earlier version can never be
// reused, so it is not kept.
func TestCiphertextCache_ARotatingSecretKeepsOneEntry(t *testing.T) {
	writer := newContentWriter(types.SensitiveResourcePolicy{})
	enc := &stubEncryptor{result: make([]byte, 64<<10)}
	writer.setEncryptor(enc, "one-target")

	for i := range 100 {
		encryptVersion(t, writer, secretVersion("rotating", "uid-1", strconv.Itoa(i+1)), fmt.Sprintf("value-%d", i))
	}
	assert.Equal(t, 100, enc.callCount)
	assert.Equal(t, 1, writer.encrypted.len())
	assert.Equal(t, 64<<10, writer.encrypted.size())
}

// A replay of the same version (a conflict replay, a resync, a retried commit) is served from the
// cache; a new version, or the same plaintext under a new marker, is encrypted again.
func TestCiphertextCache_AReplayIsServedFromTheCache(t *testing.T) {
	writer := newContentWriter(types.SensitiveResourcePolicy{})
	enc := &stubEncryptor{result: []byte("ciphertext")}
	writer.setEncryptor(enc, "one-target")

	v1 := secretVersion("s", "uid-1", "1")
	encryptVersion(t, writer, v1, "a")
	encryptVersion(t, writer, v1, "a")
	assert.Equal(t, 1, enc.callCount, "the replay reuses the ciphertext")

	encryptVersion(t, writer, secretVersion("s", "uid-1", "2"), "a")
	assert.Equal(t, 2, enc.callCount, "another version is encrypted again")

	encryptVersion(t, writer, v1, "a")
	assert.Equal(t, 3, enc.callCount, "the earlier version was replaced, not kept")
}

// Deleting a Secret forgets its ciphertext; a Secret created again under the name, with the
// same plaintext, is encrypted again.
func TestCiphertextCache_ADeletedSecretIsForgotten(t *testing.T) {
	writer := newContentWriter(types.SensitiveResourcePolicy{})
	enc := &stubEncryptor{result: []byte("ciphertext")}
	writer.setEncryptor(enc, "one-target")

	gone := secretVersion("s", "uid-1", "1")
	encryptVersion(t, writer, gone, "a")
	encryptVersion(t, writer, secretVersion("other", "uid-2", "1"), "b")
	require.Equal(t, 2, writer.encrypted.len())

	writer.forgetEncrypted(gone.Identifier)
	assert.Equal(t, 1, writer.encrypted.len(), "only the deleted Secret's entry goes")

	encryptVersion(t, writer, secretVersion("s", "uid-3", "5"), "a")
	assert.Equal(t, 3, enc.callCount)

	// A ConfigMap is never cached, so forgetting one is a no-op.
	configMap := types.ResourceIdentifier{Version: "v1", Resource: "configmaps", Namespace: "default", Name: "s"}
	writer.forgetEncrypted(configMap)
	assert.Equal(t, 2, writer.encrypted.len())
}

// The cache stays within its byte budget, evicting the least recently used identity first, and
// never stores a ciphertext larger than the whole budget.
func TestCiphertextCache_StaysWithinItsBudget(t *testing.T) {
	cache := newCiphertextCache(100)
	marker := sensitiveMarker{UID: "u", ResourceVersion: "1"}
	digest := sha256.Sum256([]byte("plain"))
	blob := make([]byte, 40)

	cache.put("a", marker, digest, blob)
	cache.put("b", marker, digest, blob)
	_, hit := cache.get("a", marker, digest) // a is now the most recently used
	require.True(t, hit)
	cache.put("c", marker, digest, blob)

	assert.Equal(t, 2, cache.len())
	assert.Equal(t, 80, cache.size())
	_, hit = cache.get("b", marker, digest)
	assert.False(t, hit, "b was the least recently used")
	_, hit = cache.get("a", marker, digest)
	assert.True(t, hit)

	cache.put("a", marker, digest, make([]byte, 101))
	assert.Equal(t, 1, cache.len(), "an oversized ciphertext is not stored, and drops the entry it replaces")
	assert.Equal(t, 40, cache.size())
}
