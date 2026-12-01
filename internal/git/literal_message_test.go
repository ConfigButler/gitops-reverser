// SPDX-License-Identifier: Apache-2.0

package git

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestValidateLiteralCommitMessage_Contract(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		valid         bool
	}{
		{"omitted", "", true},
		{"unicode boundary", strings.Repeat("ü", 1024), true},
		{"too long", strings.Repeat("ü", 1025), false},
		{"literal multiline", "  fix: {{.Author}}\n\nbody  ", true},
		{"spaces", " \n ", false},
		{"unicode whitespace", "\u0085\u00a0\u1680\u2000\u2028\u2029\u202f\u205f\u3000", false},
		{"tab", "a\tb", false}, {"CR", "a\rb", false},
		{"DEL", "a\x7fb", false}, {"NUL", "a\x00b", false},
		{"invalid utf8", "\xff", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLiteralCommitMessage(tc.message)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestCommitMetadata_LiteralPrecedenceAndPreservation(t *testing.T) {
	for _, message := range []string{"  fix: {{.Author}}\n\nbody  ", strings.Repeat("ü", 1024)} {
		p := PendingWrite{Kind: PendingWriteCommit, Events: []Event{makeEvent("api")}, CommitMessage: message,
			CommitConfig: ResolveCommitConfig(nil)}
		p.CommitConfig.Message.LiveTemplate = "{{ invalid"
		actual, options, _, err := p.commitMetadata()
		require.NoError(t, err)
		assert.Equal(t, message, actual)
		assert.Equal(t, DefaultCommitterName, options.Committer.Name)
	}
	p := PendingWrite{Kind: PendingWriteCommit, CommitMessage: " \n ", CommitConfig: ResolveCommitConfig(nil)}
	_, _, _, err := p.commitMetadata()
	require.ErrorContains(t, err, "non-whitespace")
}

func TestValidateCommitConfig_ConditionalBranches(t *testing.T) {
	for _, template := range []string{
		"{{if gt .Count 1}}{{.Invalid}}{{end}}",
		"{{if not .Author}}{{.Invalid}}{{end}}",
		"{{range .Resources}}{{if eq .Operation `DELETE`}}{{.Invalid}}{{end}}{{end}}",
	} {
		config := ResolveCommitConfig(nil)
		config.Message.LiveTemplate = template
		require.Error(t, ValidateCommitConfig(config))
	}
	require.NoError(t, ValidateCommitConfig(ResolveCommitConfig(nil)))
}

// A save's message may not carry a line git reads as one of the generated trailers: any case, any
// Audit- key, spaces before the colon. Lines that only look alike are kept, and so is a "---" rule.
func TestValidateLiteralCommitMessage_RefusesTheGeneratedTrailerKeys(t *testing.T) {
	for _, message := range []string{
		"fix: a\n\nAudit-ID: 0b7c9a2e",
		"fix: a\n\naudit-id : 0b7c9a2e",
		"fix: a\n\nAudit-ID-Weak: 3",
		"fix: a\n\nAUDIT-ID-UNATTRIBUTED:1",
		"fix: a\n\nAudit-Matched: all",
		"fix: a\n\nAudit-Strong-Count: 1",
		"fix: a\n\nAudit-Identity: other",
		"fix: a\n\nbody\nCommit-Request: team-a/save uid",
		"Commit-Request   : first line",
	} {
		require.ErrorContains(t, ValidateLiteralCommitMessage(message), "GitOps Reverser writes those trailers",
			"%q", message)
	}
	for _, message := range []string{
		"fix: a\n\n---\nbody",
		"fix: a\n\nAudit-IDs are listed below.",
		"fix: a\n\n  Audit-ID: indented",
		"fix: a\n\nX-Audit-ID: other",
		"fix: a\n\nAudit: other",
	} {
		assert.NoError(t, ValidateLiteralCommitMessage(message), "%q", message)
	}
}

// The CEL rule on CommitRequest.spec.message is the same pattern the worker checks with.
func TestGeneratedTrailerKeyPattern_IsTheCRDRule(t *testing.T) {
	raw, err := os.ReadFile("../../config/crd/bases/configbutler.ai_commitrequests.yaml")
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	message := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["message"]
	var rules []string
	for _, rule := range message.XValidations {
		rules = append(rules, rule.Rule)
	}
	assert.Contains(t, rules, "!self.matches(r'"+generatedTrailerKeyPattern+"')")
}

// A scissors line hides every trailer after it from git, whatever the comment string before it, so a
// save's message may not hold one. A "---" rule is no scissors line.
func TestValidateLiteralCommitMessage_RefusesTheScissorsLine(t *testing.T) {
	for _, message := range []string{
		"fix: a\n\n# ------------------------ >8 ------------------------\nbody",
		"fix: a\n\n; ------------------------ >8 ------------------------",
	} {
		require.ErrorContains(t, ValidateLiteralCommitMessage(message), "scissors line", "%q", message)
	}
	require.NoError(t, ValidateLiteralCommitMessage("fix: a\n\n# -------- >8 --------\nbody"))
}

// The CEL rule on CommitRequest.spec.message refuses the same scissors mark.
func TestScissorsMark_IsTheCRDRule(t *testing.T) {
	raw, err := os.ReadFile("../../config/crd/bases/configbutler.ai_commitrequests.yaml")
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	message := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["message"]
	var rules []string
	for _, rule := range message.XValidations {
		rules = append(rules, rule.Rule)
	}
	assert.Contains(t, rules, "!self.contains('"+scissorsMark+"')")
}

// The reason the scissors line is refused: git's own trailer reader returns nothing past one, even
// with --no-divider.
func TestGeneratedBlock_AScissorsLineHidesIt(t *testing.T) {
	message := withTrailers("fix: a\n\n# "+scissorsMark+"\nbody", LiveCommitMessageData{
		CommitRequest: CommitRequestRef{Namespace: "team-a", Name: "save", UID: "uid-save"},
	}.Trailers())
	parse := exec.Command("git", "interpret-trailers", "--parse", "--no-divider")
	parse.Stdin = strings.NewReader(message)
	out, err := parse.Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
}

// A message with a "---" line keeps the generated block readable: the two readers commit-messages.md
// names ignore the divider and return the block, which plain interpret-trailers --parse does not.
func TestGeneratedBlock_TheDocumentedReadersReturnItPastADivider(t *testing.T) {
	message := withTrailers("fix: a\n\n---\nbody under a rule", LiveCommitMessageData{
		Resources: []ResourceRef{{Requests: []ObservedRequest{
			{AuditID: "id-1", Match: MatchUIDVersion, UID: "u", ResourceVersion: "1"},
			{AuditID: "id (2)", Match: MatchNameOnly, Retained: true, UID: "u", ResourceVersion: "2"},
		}}},
		CommitRequest: CommitRequestRef{Namespace: "team-a", Name: "save", UID: "uid-save"},
	}.Trailers())
	require.NoError(t, ValidateLiteralCommitMessage("fix: a\n\n---\nbody under a rule"))
	want := "Audit-ID-Strong: id-1 (uid_version)\nAudit-ID-Weak: id (2) (name_only)\nAudit-Strong-Count: 1\nAudit-Weak-Count: 1\nAudit-Unattributed-Count: 0\n" +
		"Commit-Request: team-a/save uid-save"

	parse := exec.Command("git", "interpret-trailers", "--parse", "--no-divider")
	parse.Stdin = strings.NewReader(message)
	out, err := parse.Output()
	require.NoError(t, err)
	assert.Equal(t, want, strings.TrimSpace(string(out)))

	plain := exec.Command("git", "interpret-trailers", "--parse")
	plain.Stdin = strings.NewReader(message)
	out, err = plain.Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)), "plain --parse stops at the divider: unsuitable")

	dir := t.TempDir()
	gitIn(t, dir, "init", "--quiet")
	gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--quiet",
		"--allow-empty", "-m", message)
	assert.Equal(
		t,
		"id-1 (uid_version)",
		gitIn(t, dir, "log", "-1", "--format=%(trailers:key=Audit-ID-Strong,valueonly)"),
		"each level has a key of its own",
	)
	assert.Equal(t, "id (2) (name_only)",
		gitIn(t, dir, "log", "-1", "--format=%(trailers:key=Audit-ID-Weak,valueonly)"))
}
