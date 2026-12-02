// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ConfigButler/gitops-reverser/internal/sanitize"
	"github.com/ConfigButler/gitops-reverser/internal/telemetry"
	"github.com/ConfigButler/gitops-reverser/internal/types"
)

type resourceMeta struct {
	Identifier      types.ResourceIdentifier
	UID             string
	ResourceVersion string
	Generation      int64
}

type sensitiveMarker struct {
	UID             string
	ResourceVersion string
	Generation      int64
}

type contentWriter struct {
	encryptor          Encryptor
	sensitiveResources types.SensitiveResourcePolicy
	// encryptionScope partitions encryption cache entries so cached bytes never cross
	// repo/path/key boundaries (e.g. different GitTargets or rotated identities).
	encryptionScope string

	mu sync.RWMutex
	// encrypted is the ciphertext cache. It has no lock of its own: mu guards it.
	encrypted *ciphertextCache
}

// maxCiphertextCacheBytes bounds the ciphertext a branch worker keeps for reuse. A Secret's
// ciphertext is at most a few MiB, and the cache only saves a sops run for an object encrypted
// again at the same version (a replay, a resync, a retried commit), so a small budget loses
// little.
const maxCiphertextCacheBytes = 16 << 20

// ciphertextCache keeps, per scoped identity, the ciphertext of the last version encrypted: a
// hit needs the same marker (UID, resourceVersion, generation) and the same plaintext digest, so
// an earlier version of the object can never be reused and keeping it would only cost memory.
// Storing a new version replaces the old one; the total stays within maxBytes, evicting the least
// recently used identity first; a deleted object's entry is forgotten.
type ciphertextCache struct {
	maxBytes int
	bytes    int
	clock    uint64 // advanced on every use; an entry's lastUse orders eviction
	entries  map[string]*ciphertextEntry
}

type ciphertextEntry struct {
	marker     sensitiveMarker
	digest     [sha256.Size]byte
	ciphertext []byte
	lastUse    uint64
}

func newCiphertextCache(maxBytes int) *ciphertextCache {
	return &ciphertextCache{maxBytes: maxBytes, entries: map[string]*ciphertextEntry{}}
}

// get returns a copy of the ciphertext stored for key, when it was made for this marker and
// digest, and marks it recently used.
func (c *ciphertextCache) get(key string, marker sensitiveMarker, digest [sha256.Size]byte) ([]byte, bool) {
	entry, ok := c.entries[key]
	if !ok || entry.marker != marker || entry.digest != digest {
		return nil, false
	}
	c.clock++
	entry.lastUse = c.clock
	return append([]byte(nil), entry.ciphertext...), true
}

// put stores a copy of ciphertext as key's only entry, then evicts until the budget holds. A
// ciphertext larger than the whole budget is not stored, and drops the entry it would replace.
func (c *ciphertextCache) put(key string, marker sensitiveMarker, digest [sha256.Size]byte, ciphertext []byte) {
	c.forget(key)
	if len(ciphertext) > c.maxBytes {
		return
	}
	c.clock++
	c.entries[key] = &ciphertextEntry{
		marker: marker, digest: digest, ciphertext: append([]byte(nil), ciphertext...), lastUse: c.clock,
	}
	c.bytes += len(ciphertext)
	for c.bytes > c.maxBytes {
		c.forget(c.leastRecentlyUsed())
	}
}

// leastRecentlyUsed returns the key of the entry used longest ago. A scan: eviction is rare, and
// the cache holds one entry per sensitive object.
func (c *ciphertextCache) leastRecentlyUsed() string {
	oldest, oldestUse := "", uint64(0)
	for key, entry := range c.entries {
		if oldest == "" || entry.lastUse < oldestUse {
			oldest, oldestUse = key, entry.lastUse
		}
	}
	return oldest
}

// forget drops key's entry, if any.
func (c *ciphertextCache) forget(key string) {
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.bytes -= len(entry.ciphertext)
}

// len and size report what the cache holds, for tests.
func (c *ciphertextCache) len() int  { return len(c.entries) }
func (c *ciphertextCache) size() int { return c.bytes }

type eventContentWriter interface {
	buildContentForWrite(ctx context.Context, target placementTarget, event Event) ([]byte, error)
	filePathForIdentifier(id types.ResourceIdentifier) string
	isSensitiveIdentifier(id types.ResourceIdentifier) bool
	// forgetEncrypted drops what is cached for a sensitive object that is being deleted.
	forgetEncrypted(id types.ResourceIdentifier)
}

func newContentWriter(sensitiveResources types.SensitiveResourcePolicy) *contentWriter {
	return &contentWriter{
		sensitiveResources: sensitiveResources,
		encrypted:          newCiphertextCache(maxCiphertextCacheBytes),
	}
}

func (w *contentWriter) setEncryptor(encryptor Encryptor, scope string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.encryptor = encryptor
	w.encryptionScope = scope
}

// buildContentForWrite renders event content to stable ordered YAML and applies
// sensitive-resource encryption when configured. target is the GitTarget the write is for, which
// secret_encryptions_total is labelled by.
func (w *contentWriter) buildContentForWrite(
	ctx context.Context, target placementTarget, event Event,
) ([]byte, error) {
	content, err := sanitize.MarshalToOrderedYAML(event.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal object to YAML: %w", err)
	}

	if !w.isSensitiveIdentifier(event.Identifier) {
		return content, nil
	}

	return w.encryptSensitiveContent(ctx, target, event, content)
}

func (w *contentWriter) filePathForIdentifier(id types.ResourceIdentifier) string {
	return generateFilePath(id, w.sensitiveResources)
}

func (w *contentWriter) isSensitiveIdentifier(id types.ResourceIdentifier) bool {
	return w.sensitiveResources.IsSensitive(id.Group, id.Resource)
}

// forgetEncrypted drops the cached ciphertext of a deleted object under the current encryption
// scope. Under another scope it ages out of the budget; it can never be reused, since a new
// object of that name has another UID.
func (w *contentWriter) forgetEncrypted(id types.ResourceIdentifier) {
	if !w.isSensitiveIdentifier(id) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.encrypted.forget(scopedIdentityKey(w.encryptionScope, id.Key()))
}

// scopedIdentityKey is the cache key of one identity under one encryption scope.
func scopedIdentityKey(scope, identityKey string) string {
	if strings.TrimSpace(scope) == "" {
		return identityKey
	}
	return fmt.Sprintf("%s:%s", scope, identityKey)
}

func (w *contentWriter) encryptSensitiveContent(
	ctx context.Context, target placementTarget, event Event, plain []byte,
) ([]byte, error) {
	meta := buildResourceMeta(event)
	digest := sha256.Sum256(plain)
	currentMarker := sensitiveMarker{
		UID:             meta.UID,
		ResourceVersion: meta.ResourceVersion,
		Generation:      meta.Generation,
	}

	w.mu.RLock()
	encryptor := w.encryptor
	scope := w.encryptionScope
	w.mu.RUnlock()

	key := scopedIdentityKey(scope, meta.Identifier.Key())

	w.mu.Lock()
	cached, ok := w.encrypted.get(key, currentMarker, digest)
	w.mu.Unlock()
	if ok {
		recordSecretEncryption(ctx, target, secretEncryptionCached)
		return cached, nil
	}

	if encryptor == nil {
		return nil, errors.New("secret encryption is required but no encryptor is configured")
	}

	encrypted, err := encryptor.Encrypt(ctx, plain, ResourceMeta(meta))
	if err != nil {
		recordSecretEncryption(ctx, target, secretEncryptionFailed)
		return nil, fmt.Errorf("secret encryption failed: %w", err)
	}
	recordSecretEncryption(ctx, target, secretEncryptionEncrypted)

	w.mu.Lock()
	w.encrypted.put(key, currentMarker, digest, encrypted)
	w.mu.Unlock()

	return encrypted, nil
}

func buildResourceMeta(event Event) resourceMeta {
	meta := resourceMeta{
		Identifier: event.Identifier,
	}
	if event.Object == nil {
		return meta
	}
	meta.UID = string(event.Object.GetUID())
	meta.ResourceVersion = event.Object.GetResourceVersion()
	meta.Generation = event.Object.GetGeneration()
	return meta
}

// Secret encryption outcome label values. The set partitions every decision the encryption path
// makes about one document: it ran and produced ciphertext, it ran and failed, or it did not run
// because unchanged content was reused.
const (
	secretEncryptionEncrypted = "encrypted"
	secretEncryptionFailed    = "failed"
	secretEncryptionCached    = "cached"
)

// recordSecretEncryption counts one encryption decision.
//
// One counter with an outcome label, where there used to be five counters over two populations:
// `attempts` was incremented immediately before Encrypt and so was exactly success + failures, and
// `cache_hits` and `marker_skips` were incremented on consecutive lines of one branch and could
// never differ. A share of one total is also the ratio the old "cache effectiveness" query was
// reaching for, which divided two counters over disjoint populations.
//
// It names the GitTarget, so "whose Secrets are being rejected" is a selector rather than a log
// search. A batch built by a test carries no target and publishes the empty pair.
func recordSecretEncryption(ctx context.Context, target placementTarget, outcome string) {
	if telemetry.SecretEncryptionsTotal == nil {
		return
	}
	telemetry.SecretEncryptionsTotal.Add(ctx, 1,
		metric.WithAttributes(append(target.attrs(), attribute.String("outcome", outcome))...))
}
