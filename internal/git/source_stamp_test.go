// SPDX-License-Identifier: Apache-2.0

package git

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ConfigButler/gitops-reverser/internal/manifestanalyzer"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// freshKeyEncryptor encrypts the way SOPS does where it matters here: only the data values are
// opaque, and encrypting the same object twice gives different bytes.
type freshKeyEncryptor struct {
	runs int
	// sopsOptions are extra fields of the sops block, as a creation rule would add them.
	sopsOptions map[string]any
}

func (e *freshKeyEncryptor) Encrypt(_ context.Context, plain []byte, _ ResourceMeta) ([]byte, error) {
	e.runs++
	doc := map[string]any{}
	if err := sigsyaml.Unmarshal(plain, &doc); err != nil {
		return nil, err
	}
	if data, ok := doc["data"].(map[string]any); ok {
		for key := range data {
			data[key] = fmt.Sprintf("ENC[AES256_GCM,data:run%d]", e.runs)
		}
	}
	block := map[string]any{"version": "3.13.3", "mac": fmt.Sprintf("ENC[mac%d]", e.runs)}
	maps.Copy(block, e.sopsOptions)
	doc["sops"] = block
	return sigsyaml.Marshal(doc)
}

// stampedMirror is one folder mirroring one Secret, across restarts of the operator.
type stampedMirror struct {
	t         *testing.T
	worktree  *gogit.Worktree
	encryptor *freshKeyEncryptor
	writer    *contentWriter
}

const stampedSecretPath = "default/secrets/app.sops.yaml"

func newStampedMirror(t *testing.T) *stampedMirror {
	t.Helper()
	m := &stampedMirror{t: t, worktree: newWorktreeForTest(t), encryptor: &freshKeyEncryptor{}}
	m.restart()
	return m
}

// restart gives the mirror a new process's writer: the same configuration and an empty cache.
func (m *stampedMirror) restart() {
	m.writer = newContentWriter(types.SensitiveResourcePolicy{})
	m.writer.setEncryptor(m.encryptor, "one-target")
}

// resync mirrors the live Secret, and reports whether that changed the folder.
func (m *stampedMirror) resync(live manifestanalyzer.DesiredResource) bool {
	m.t.Helper()
	mapper := typeset.NewSnapshotRegistry(typeset.Snapshot{Entries: []typeset.Entry{{
		GVK:        schema.GroupVersionKind{Version: "v1", Kind: "Secret"},
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
		Namespaced: true,
		Allowed:    true,
	}}})
	_, changed := applyResyncViaWorktree(m.t, m.writer, mapper, m.worktree, live)
	return changed
}

func (m *stampedMirror) path() string {
	return filepath.Join(m.worktree.Filesystem().Root(), filepath.FromSlash(stampedSecretPath))
}

func (m *stampedMirror) file() string {
	m.t.Helper()
	content, err := os.ReadFile(m.path())
	require.NoError(m.t, err)
	return string(content)
}

// editInGit replaces the file, as a push from somebody else would.
func (m *stampedMirror) editInGit(content string) {
	m.t.Helper()
	require.NoError(m.t, os.WriteFile(m.path(), []byte(content), 0o600))
}

// liveSecret is the Secret as a snapshot lists it: sanitized, with its version beside it.
func liveSecret(uid, resourceVersion string, data map[string]any) manifestanalyzer.DesiredResource {
	object := map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "app", "namespace": "default"},
	}
	if data != nil {
		object["data"] = data
	}
	return manifestanalyzer.DesiredResource{
		Resource:        types.NewResourceIdentifier("", "v1", "secrets", "default", "app"),
		Object:          &unstructured.Unstructured{Object: object},
		UID:             uid,
		ResourceVersion: resourceVersion,
	}
}

func password(value string) map[string]any { return map[string]any{"password": value} }

func TestSourceStamp_ANewFileNamesTheVersionItWasWrittenFrom(t *testing.T) {
	m := newStampedMirror(t)
	require.True(t, m.resync(liveSecret("uid-1", "10", password("b25l"))))

	first, rest, _ := strings.Cut(m.file(), "\n")
	assert.Equal(t, "# configbutler.ai/source: uid=uid-1 resourceVersion=10", first)
	assert.NotContains(t, rest, "configbutler.ai/source", "the stamp is a comment only, and never reaches the object")
	assert.NotContains(t, m.file(), "b25l")
}

func TestSourceStamp_ARestartKeepsAnUnchangedSecret(t *testing.T) {
	m := newStampedMirror(t)
	live := liveSecret("uid-1", "10", password("b25l"))
	require.True(t, m.resync(live))
	written := m.file()

	for range 2 {
		m.restart()
		assert.False(t, m.resync(live), "nothing changed, so there is nothing to commit")
	}
	assert.Equal(t, written, m.file())
	assert.Equal(t, 1, m.encryptor.runs)
}

func TestSourceStamp_ARestartWritesWhatTheStampDoesNotVouchFor(t *testing.T) {
	written := liveSecret("uid-1", "10", password("b25l"))
	dropStamp := func(file string) string { _, rest, _ := strings.Cut(file, "\n"); return rest }
	tests := map[string]struct {
		edit func(string) string
		live manifestanalyzer.DesiredResource
	}{
		"changed while the operator was down": {live: liveSecret("uid-1", "11", password("dHdv"))},
		"deleted and created again":           {live: liveSecret("uid-2", "10", password("b25l"))},
		"a longer resourceVersion that starts the same": {
			live: liveSecret("uid-1", "101", password("dHdv"))},
		"a file from before the stamp":    {edit: dropStamp, live: written},
		"a live object without a version": {live: liveSecret("", "", password("b25l"))},
		"a stamp somebody moved down":     {edit: func(f string) string { return "# note\n" + f }, live: written},
		"a stamp with no resourceVersion": {edit: emptyStamp, live: liveSecret("uid-1", "", password("b25l"))},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m := newStampedMirror(t)
			require.True(t, m.resync(written))
			if tc.edit != nil {
				m.editInGit(tc.edit(m.file()))
			}

			m.restart()
			assert.True(t, m.resync(tc.live))
			assert.Contains(t, m.file(), "run2", "encrypted again")
		})
	}
}

// emptyStamp is a stamp line naming no resourceVersion, which a live object without one must not match.
func emptyStamp(file string) string {
	_, rest, _ := strings.Cut(file, "\n")
	return sourceStampPrefix + "uid=uid-1 resourceVersion=\n" + rest
}

// An applier that adds its labels moves the resourceVersion and nothing Git holds. A running process
// knows the content is the same; one that started since does not, and catches up once.
func TestSourceStamp_AVersionThatMovedWithoutContent(t *testing.T) {
	m := newStampedMirror(t)
	require.True(t, m.resync(liveSecret("uid-1", "10", password("b25l"))))
	assert.False(t, m.resync(liveSecret("uid-1", "11", password("b25l"))), "the process that wrote it")

	m.restart()
	assert.True(t, m.resync(liveSecret("uid-1", "11", password("b25l"))), "one rewrite, stamped with 11")
	m.restart()
	assert.False(t, m.resync(liveSecret("uid-1", "11", password("b25l"))))
	assert.False(t, m.resync(liveSecret("uid-1", "12", password("b25l"))),
		"the process that kept the file knows its content too")
}

// `sops updatekeys` changes who can read a file and leaves the encrypted values alone. The operator
// keeps the result, whether it is running at the time or starts afterwards.
func TestSourceStamp_AFileRewrappedForNewRecipientsIsKept(t *testing.T) {
	live := liveSecret("uid-1", "10", password("b25l"))
	for name, restarts := range map[string]bool{"running": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			m := newStampedMirror(t)
			require.True(t, m.resync(live))
			rewrapped := strings.Replace(m.file(), "sops:\n", "sops:\n  age: [{recipient: age1new}]\n", 1)
			require.Contains(t, rewrapped, "age1new")
			m.editInGit(rewrapped)

			if restarts {
				m.restart()
			}
			assert.False(t, m.resync(live))
			assert.Equal(t, rewrapped, m.file())
		})
	}
}

// The stamp is trusted: an encrypted value edited in Git outlives a restart, and goes at the Secret's
// next change. A running process knows what it wrote, and puts it back as it always has.
func TestSourceStamp_AnEncryptedValueEditedInGit(t *testing.T) {
	live := liveSecret("uid-1", "10", password("b25l"))
	edit := func(m *stampedMirror) string {
		edited := strings.Replace(m.file(), "data:run1", "data:edited", 1)
		m.editInGit(edited)
		return edited
	}

	m := newStampedMirror(t)
	require.True(t, m.resync(live))
	edit(m)
	assert.True(t, m.resync(live), "the running process restores its own ciphertext")
	assert.Contains(t, m.file(), "data:run1")

	edited := edit(m)
	m.restart()
	assert.False(t, m.resync(live))
	assert.Equal(t, edited, m.file())
	assert.True(t, m.resync(liveSecret("uid-1", "11", password("dHdv"))))
	assert.NotContains(t, m.file(), "edited")
}

// A target that lost its encryption says so at its next resync, also for a Secret whose file is current.
func TestSourceStamp_ATargetWithoutEncryptionStillFails(t *testing.T) {
	m := newStampedMirror(t)
	live := liveSecret("uid-1", "10", password("b25l"))
	require.True(t, m.resync(live))

	m.restart()
	m.writer.setEncryptor(nil, "")
	event := eventForDesired(live)
	require.NoError(t, m.writer.adoptStamped(event, []byte(m.file())))
	_, err := m.writer.buildContentForWrite(context.Background(), placementTarget{}, event)
	require.ErrorContains(t, err, "no encryptor is configured")
}

// Decrypting a file in place keeps its comments, the stamp included. It must not keep a plaintext
// Secret in Git.
func TestSourceStamp_AFileDecryptedInPlaceIsNotKept(t *testing.T) {
	meta := ResourceMeta{UID: "uid-1", ResourceVersion: "10"}
	encrypted := "apiVersion: v1\nkind: Secret\nsops:\n  version: 3.13.3\n"
	decrypted := "apiVersion: v1\nkind: Secret\ndata:\n  password: b25l\n"

	assert.True(t, stampedFrom([]byte(sourceStamp(meta)+encrypted), meta))
	assert.False(t, stampedFrom([]byte(sourceStamp(meta)+decrypted), meta))
	assert.False(t, stampedFrom([]byte(sourceStamp(meta)+encrypted+"---\n"+encrypted), meta), "not one document")
	assert.False(t, stampedFrom([]byte(sourceStamp(meta)+"sops: [unclosed\n"), meta), "not YAML")
}

// A Secret with no values has nothing to encrypt, so writing it again changes nothing Git is asked to
// commit, with a stamp or without one.
func TestSourceStamp_ASecretWithoutValuesIsNeverRewritten(t *testing.T) {
	m := newStampedMirror(t)
	live := liveSecret("uid-1", "10", nil)
	require.True(t, m.resync(live))
	_, unstamped, _ := strings.Cut(m.file(), "\n")
	m.editInGit(unstamped)

	m.restart()
	assert.False(t, m.resync(live))
	assert.Equal(t, unstamped, m.file())
}

// Under a comment-regex rule SOPS lets comments decide what is encrypted, so a stamp could make the
// file impossible to decrypt. Such a file gets none, and is encrypted again after a restart.
func TestSourceStamp_ARuleThatReadsCommentsGetsNoStamp(t *testing.T) {
	for _, option := range []string{"encrypted_comment_regex", "unencrypted_comment_regex"} {
		t.Run(option, func(t *testing.T) {
			m := newStampedMirror(t)
			m.encryptor.sopsOptions = map[string]any{option: "config"}
			live := liveSecret("uid-1", "10", password("b25l"))
			require.True(t, m.resync(live))
			assert.NotContains(t, m.file(), sourceStampPrefix)

			m.restart()
			assert.True(t, m.resync(live))
		})
	}
}

// The versions come from the source cluster. One that could end the comment line is not written.
func TestSourceStamp_AVersionThatIsNotOneWordGetsNoStamp(t *testing.T) {
	for _, version := range []string{"", " ", "10\nkind: ConfigMap", "1 0", "10 x"} {
		assert.Empty(t, sourceStamp(ResourceMeta{UID: "uid-1", ResourceVersion: version}), "%q", version)
		assert.Empty(t, sourceStamp(ResourceMeta{UID: version, ResourceVersion: "10"}), "%q", version)
	}
}
