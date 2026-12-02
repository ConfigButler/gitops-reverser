// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"os"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"
)

// The change.configbutler.ai policy decides which annotations a write carries into its audit event
// (docs/design/change-carriers.md). These tests run its CEL in the kube-apiserver's own base
// environment, against the file the chart and the release ship.

const changePolicyPath = "../../config/policy/change-policy.yaml"

// policyRun is what the policy did with one write: the audit annotations it set, and whether it
// refused the write.
type policyRun struct {
	audit  map[string]string
	denied bool
}

type changePolicy struct {
	env    *cel.Env
	policy admissionregistrationv1.ValidatingAdmissionPolicy
}

func loadChangePolicy(t *testing.T) changePolicy {
	t.Helper()
	raw, err := os.ReadFile(changePolicyPath)
	require.NoError(t, err)
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	require.NoError(t, yaml.Unmarshal([]byte(strings.Split(string(raw), "\n---\n")[0]), &policy))
	require.Equal(t, "ValidatingAdmissionPolicy", policy.Kind)

	env, err := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()).
		NewExpressionsEnv().Extend(
		cel.Variable("object", cel.DynType),
		cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType),
		cel.Variable("variables", cel.MapType(cel.StringType, cel.DynType)),
	)
	require.NoError(t, err)
	return changePolicy{env: env, policy: policy}
}

// run admits one write of a resource (group, resource) from oldAnnotations to newAnnotations; nil
// oldAnnotations is a create.
func (p changePolicy) run(
	t *testing.T, group, resource string, oldAnnotations, newAnnotations map[string]any,
) policyRun {
	t.Helper()
	object := func(annotations map[string]any) map[string]any {
		metadata := map[string]any{"name": "checkout"}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return map[string]any{"metadata": metadata}
	}
	var oldObject any
	if oldAnnotations != nil {
		oldObject = object(oldAnnotations)
	}
	variables := map[string]any{}
	activation := map[string]any{
		"object":    object(newAnnotations),
		"oldObject": oldObject,
		"request":   map[string]any{"resource": map[string]any{"group": group, "resource": resource}},
		"variables": variables,
	}
	eval := func(expression string) any {
		t.Helper()
		ast, issues := p.env.Compile(expression)
		require.NoError(t, issues.Err(), expression)
		program, err := p.env.Program(ast)
		require.NoError(t, err)
		out, _, err := program.Eval(activation)
		require.NoError(t, err, expression)
		return out.Value()
	}

	run := policyRun{audit: map[string]string{}}
	for _, condition := range p.policy.Spec.MatchConditions {
		if eval(condition.Expression) != true {
			return run
		}
	}
	for _, variable := range p.policy.Spec.Variables {
		variables[variable.Name] = eval(variable.Expression)
	}
	for _, validation := range p.policy.Spec.Validations {
		if eval(validation.Expression) != true {
			run.denied = true
		}
	}
	for _, annotation := range p.policy.Spec.AuditAnnotations {
		if value, _ := eval(annotation.ValueExpression).(string); value != "" {
			run.audit[annotation.Key] = value
		}
	}
	return run
}

const (
	commitMessageKey = "configbutler.ai/commit-message"
	changeKeyKey     = "configbutler.ai/change-key"
	changeCauseKey   = "kubernetes.io/change-cause"
)

func TestChangePolicy_CopiesWhatAWriteSetsOrChanges(t *testing.T) {
	p := loadChangePolicy(t)
	for _, tc := range []struct {
		name          string
		group, kind   string
		before, after map[string]any
		want          map[string]string
	}{
		{"nothing to carry", "apps", "deployments", nil, map[string]any{"team": "shop"}, map[string]string{}},
		{"a create that names its change", "apps", "deployments", nil,
			map[string]any{commitMessageKey: "scale for the peak", changeKeyKey: "peak"},
			map[string]string{"message": "scale for the peak", "key": "peak"}},
		{"a changed message", "apps", "deployments",
			map[string]any{commitMessageKey: "scale for the peak"},
			map[string]any{commitMessageKey: "scale back after the peak"},
			map[string]string{"message": "scale back after the peak"}},
		{"both messages: both copied, the operator prefers its own", "apps", "deployments", nil,
			map[string]any{commitMessageKey: "ours", changeCauseKey: "kubectl's"},
			map[string]string{"message": "ours", "change-cause": "kubectl's"}},
		// kubectl's deprecated --record writes its command line into change-cause. Nothing tells it
		// apart from a sentence a person wrote: it is copied as the text it is.
		{"a command line --record wrote", "apps", "deployments",
			map[string]any{changeCauseKey: "kubectl create --filename=checkout.yaml --record=true"},
			map[string]any{changeCauseKey: "kubectl set image deployment/checkout app=shop:1.4.2 --record=true"},
			map[string]string{"change-cause": "kubectl set image deployment/checkout app=shop:1.4.2 --record=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := p.run(t, tc.group, tc.kind, tc.before, tc.after)
			assert.False(t, run.denied)
			assert.Equal(t, tc.want, run.audit)
		})
	}
}

// The annotations stay on the object. A later write that leaves them as they were, such as an
// apply of the same manifest or an edit of something else, must not carry yesterday's reason.
func TestChangePolicy_AnUnchangedAnnotationIsNotCarriedAgain(t *testing.T) {
	p := loadChangePolicy(t)
	stale := map[string]any{
		commitMessageKey: "scale for the peak", changeKeyKey: "peak", changeCauseKey: "scale for the peak",
	}
	run := p.run(t, "apps", "deployments", stale, stale)
	assert.False(t, run.denied)
	assert.Empty(t, run.audit)

	// Removing one is not a reason either.
	run = p.run(t, "apps", "deployments", stale, map[string]any{changeKeyKey: "peak"})
	assert.Empty(t, run.audit)
}

// change-cause is never read from a Secret, where --record keeps flag values as typed, nor from a
// ReplicaSet, which the Deployment controller copies it onto.
func TestChangePolicy_ChangeCauseIsNotReadFromSecretsOrReplicaSets(t *testing.T) {
	p := loadChangePolicy(t)
	cause := map[string]any{changeCauseKey: "kubectl create secret generic db --from-literal=password=x --record=true"}
	assert.Empty(t, p.run(t, "", "secrets", nil, cause).audit)
	assert.Empty(t, p.run(t, "apps", "replicasets", nil, map[string]any{changeCauseKey: "scale"}).audit)
	assert.Equal(t, map[string]string{"change-cause": "scale"},
		p.run(t, "", "configmaps", nil, map[string]any{changeCauseKey: "scale"}).audit)
}

// Our own annotations are ours to enforce: a bad one refuses the write with a reason. kubectl's is
// not: a change-cause that breaks the message rules is left out and the write goes through.
func TestChangePolicy_RefusesABadKeyOrMessageButNotABadChangeCause(t *testing.T) {
	p := loadChangePolicy(t)
	assert.True(t, p.run(t, "apps", "deployments", nil, map[string]any{changeKeyKey: "Not A Label"}).denied)
	assert.True(t, p.run(t, "apps", "deployments", nil,
		map[string]any{commitMessageKey: "fix\nChange: other"}).denied)

	run := p.run(t, "apps", "deployments", nil, map[string]any{changeCauseKey: "fix\nChange: other"})
	assert.False(t, run.denied)
	assert.Empty(t, run.audit)

	// Blank is blank in Unicode too, as the CommitRequest CRD and the worker read it: a message of
	// no-break and ideographic spaces is refused, not let through to be dropped without a word.
	assert.True(t, p.run(t, "apps", "deployments", nil,
		map[string]any{commitMessageKey: "\u00a0\u3000"}).denied)
	run = p.run(t, "apps", "deployments", nil, map[string]any{changeCauseKey: "\u00a0\u3000"})
	assert.False(t, run.denied)
	assert.Empty(t, run.audit)
}

// An accepted outcome, written down here because it looks like a bug. `kubectl rollout undo` patches
// the Deployment with the annotations of the ReplicaSet it rolls back to (k8s.io/kubectl
// polymorphichelpers.DeploymentRollbacker skips only revision bookkeeping and last-applied), and the
// Deployment controller had copied the commit message and change-cause onto that ReplicaSet. So the
// undo changes them back to an earlier revision's reason, the policy sees a changed annotation, and
// the rollback commits under the sentence that explained the change it undoes.
//
// It is left that way. The undo is a write by a person, the annotation did change, and telling it
// apart would mean recognizing one kubectl command, which this design does not do for --record
// either. The commit is still the right content, attributed to the right person; only its subject is
// an old one, and a later annotation cannot replace it: see the "kubectl rollout undo" limit in
// docs/configuration.md.
func TestChangePolicy_RolloutUndoCarriesTheReasonOfTheRevisionItRestores(t *testing.T) {
	p := loadChangePolicy(t)
	current := map[string]any{
		commitMessageKey: "roll out shop 1.5", "deployment.kubernetes.io/revision": "3",
	}
	restored := map[string]any{
		commitMessageKey: "roll out shop 1.4", "deployment.kubernetes.io/revision": "3",
	}
	run := p.run(t, "apps", "deployments", current, restored)
	assert.False(t, run.denied)
	assert.Equal(t, map[string]string{"message": "roll out shop 1.4"}, run.audit,
		"the undo is committed under the message of the revision it restores")
}
