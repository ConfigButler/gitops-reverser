// SPDX-License-Identifier: Apache-2.0

package judge

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/ConfigButler/gitops-reverser/internal/directapply/protocol"
)

var settings = protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "settings"}

func version(rv, color string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": "team", "name": "settings", "resourceVersion": rv},
		"data":     map[string]any{"color": color},
	}}
	u.SetUID(types.UID("uid-1"))
	return u
}

type recorded struct{ verdicts []Verdict }

func (r *recorded) add(v Verdict) { r.verdicts = append(r.verdicts, v) }

func (r *recorded) of(rv string) (Verdict, bool) {
	for _, v := range r.verdicts {
		if v.Version == rv {
			return v, true
		}
	}
	return Verdict{}, false
}

// planGreen is the plan of a write, sent at version 10, that makes settings green.
func planGreen() protocol.Event {
	return protocol.Event{Event: protocol.EventPlan, Object: &settings, Action: protocol.ActionUpdate,
		ReadVersion: "10", Expect: map[string]string{"/f:data/f:color": `"green"`}}
}

// written is the answer to the write planGreen announces: sent at version 10, stored as 11.
func written() protocol.Event {
	return protocol.Event{Event: protocol.EventWrite, Object: &settings, UID: "uid-1", ReadVersion: "10", Version: "11"}
}

var end = protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded}

// The report and the watch are separate connections: a write's event can arrive before the plan
// line that announced it. The object is held from Begin, so it is not judged an edit.
func TestJudge_AWatchEventThatOvertakesItsPlanIsHeld(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Observe(watch.Modified, version("11", "green"))
	_, judged := r.of("11")
	require.False(t, judged, "held until the report says")

	j.Report(planGreen())
	j.Report(written())
	v, _ := r.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleInSet, v.Rule)
}

func TestJudge_AnAnswerKeptUntilItsEventArrives(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", nil, nil)
	j.Report(written())
	j.Report(end)
	j.Observe(watch.Modified, version("11", "green"))
	v, _ := r.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	// Once delivered, the answer leaves the set: the same version cannot be claimed twice.
	j.Observe(watch.Modified, version("11", "green"))
	require.Equal(t, AuthorEdit, r.verdicts[1].Author)
}

func TestJudge_AHeldVersionTheAttemptDidNotWriteIsAnEditAtItsEnd(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Observe(watch.Modified, version("11", "red"))
	_, judged := r.of("11")
	require.False(t, judged)
	j.Report(end)
	v, _ := r.of("11")
	require.Equal(t, AuthorEdit, v.Author)
}

// After a broken report, an object its run's record never planned was never written: released.
// One it planned with no write waits for Settle, and the content rule.
func TestJudge_ABrokenReportIsDecidedByTheRecordThenTheContent(t *testing.T) {
	other := protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "other"}
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings, other}, nil)
	j.Report(planGreen())
	j.Broken()

	otherVersion := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": "team", "name": "other", "resourceVersion": "12"}}}
	j.Observe(watch.Modified, otherVersion)
	j.Observe(watch.Modified, version("13", "green"))
	require.Empty(t, r.verdicts, "everything is held while the report is broken")

	j.Record(protocol.Run{Operation: protocol.Operation{Phase: protocol.PhaseInterrupted},
		Events: []protocol.Event{planGreen()}})
	v, _ := r.of("12")
	require.Equal(t, AuthorEdit, v.Author, "never planned, so never written by the run")
	require.Equal(t, []protocol.ObjectRef{settings}, j.Unknown())

	j.Settle(settings, "13")
	v, _ = r.of("13")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
	require.False(t, j.Holding())
}

// Settle names a version the watch has not delivered yet: the decision waits for it, so a late
// event of the applier's write is not judged before it arrives.
func TestJudge_SettleWaitsForTheVersionItRead(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(protocol.Event{Event: protocol.EventUnknown, Object: &settings, ReadVersion: "10"})
	j.Report(protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseFailed})
	j.Settle(settings, "11")
	require.Empty(t, r.verdicts)
	j.Observe(watch.Modified, version("11", "green"))
	v, _ := r.of("11")
	require.Equal(t, RuleContentMatch, v.Rule)
}

func TestJudge_NothingLandedWhenTheObjectIsWhereTheWriteWasSent(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(protocol.Event{Event: protocol.EventUnknown, Object: &settings, ReadVersion: "10"})
	j.Settle(settings, "10")
	require.False(t, j.Holding())
	j.Observe(watch.Modified, version("14", "green"))
	v, _ := r.of("14")
	require.Equal(t, AuthorEdit, v.Author, "a version after the settle is judged as usual")
}

// A pruned uid: its deletion and every version before it, a finalizer removed, are the applier's.
func TestJudge_APrunedObjectsLaterVersionsAreTheAppliers(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", nil, nil)
	j.Report(protocol.Event{Event: protocol.EventDelete, Object: &settings, UID: "uid-1",
		Result: protocol.DeleteAccepted})
	j.Report(end)
	j.Observe(watch.Modified, version("20", "green")) // deletionTimestamp set, finalizer held
	j.Observe(watch.Deleted, version("21", "green"))
	for _, rv := range []string{"20", "21"} {
		v, _ := r.of(rv)
		require.Equal(t, AuthorApplier, v.Author, rv)
		require.Equal(t, RulePruned, v.Rule)
	}
	j.Observe(watch.Added, version("22", "green"))
	v, _ := r.of("22")
	require.Equal(t, AuthorEdit, v.Author, "the uid left the pruned set with its deletion")
}

// The write was sent at a version, and the object is gone when the dispatcher reads it: the
// decision waits for the deletion, so a write delivered before it is still judged by content.
func TestJudge_SettleOnAGoneObjectWaitsForItsDeletion(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(protocol.Event{Event: protocol.EventUnknown, Object: &settings, ReadVersion: "10"})
	j.Settle(settings, "")
	require.True(t, j.Holding(), "the deletion has not been delivered")
	j.Observe(watch.Modified, version("11", "green"))
	require.Empty(t, r.verdicts)
	j.Observe(watch.Deleted, version("12", "green"))
	v, _ := r.of("11")
	require.Equal(t, RuleContentMatch, v.Rule)
	v, _ = r.of("12")
	require.Equal(t, AuthorEdit, v.Author, "someone deleted it")
	require.False(t, j.Holding())
}

// Someone sets the commit's values; the applier reads that version and its write, sent at it, lands
// with no answer. The version read was there before the write: the one after it is the applier's.
func TestJudge_AnEditTheApplierReadIsNotTakenForItsLostWrite(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Observe(watch.Modified, version("10", "green"))
	j.Report(planGreen())
	j.Report(protocol.Event{Event: protocol.EventUnknown, Object: &settings, ReadVersion: "10"})
	j.Observe(watch.Modified, version("11", "green"))
	j.Settle(settings, "11")
	v, _ := r.of("10")
	require.Equal(t, AuthorEdit, v.Author)
	require.Equal(t, RuleBeforeRead, v.Rule)
	v, _ = r.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
}

// The same edit, and the applier dies before it writes: the object is still at the version read.
// Nothing landed, so the edit is an edit, whatever values it carries.
func TestJudge_AnEditTheApplierReadIsAnEditWhenNothingLanded(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Observe(watch.Modified, version("10", "green"))
	j.Report(planGreen())
	j.Broken()
	j.Settle(settings, "10")
	v, _ := r.of("10")
	require.Equal(t, AuthorEdit, v.Author)
	require.Equal(t, RuleBeforeRead, v.Rule)
	require.False(t, j.Holding())
}

// A prune's deletion overtakes the plan line that announced it. The build no longer holds the
// object, so Begin did not; the deletion is held because an attempt runs.
func TestJudge_APrunesDeletionThatOvertakesItsPlanIsHeld(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", nil, nil)
	j.Observe(watch.Deleted, version("12", "green"))
	_, judged := r.of("12")
	require.False(t, judged, "held until the report says")
	j.Report(protocol.Event{Event: protocol.EventPlan, Object: &settings, Action: protocol.ActionPrune, UID: "uid-1",
		ReadVersion: "11"})
	j.Report(protocol.Event{Event: protocol.EventDelete, Object: &settings, UID: "uid-1",
		Result: protocol.DeleteAccepted})
	v, _ := r.of("12")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RulePruned, v.Rule)
}

// A deletion during an attempt that the attempt does not report is an edit, at its end.
func TestJudge_ADeletionTheAttemptDidNotMakeIsAnEditAtItsEnd(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", nil, nil)
	j.Observe(watch.Deleted, version("12", "green"))
	j.Report(end)
	v, _ := r.of("12")
	require.Equal(t, AuthorEdit, v.Author)
	require.False(t, j.Holding())
}

// planBlue is the next commit's plan, sent at version 11, that makes settings blue.
func planBlue() protocol.Event {
	return protocol.Event{Event: protocol.EventPlan, Object: &settings, Action: protocol.ActionUpdate,
		ReadVersion: "11", Expect: map[string]string{"/f:data/f:color": `"blue"`}}
}

func lostAt(rv string) protocol.Event {
	return protocol.Event{Event: protocol.EventUnknown, Object: &settings, ReadVersion: rv}
}

var failed = protocol.Event{Event: protocol.EventEnd, Phase: protocol.PhaseFailed}

// An attempt ends with a write still unknown, and the next attempt begins before the watch
// delivers it: the object stays held with what it held, and is decided by its own attempt's values.
func TestJudge_AnObjectLeftUndecidedStaysHeldWhenTheNextAttemptBegins(t *testing.T) {
	other := protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "other"}
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(lostAt("10"))
	j.Report(failed)

	j.Begin("run-2", []protocol.ObjectRef{other}, nil)
	j.Observe(watch.Modified, version("11", "green"))
	require.Empty(t, r.verdicts, "still unknown: not judged by default")
	require.Equal(t, []protocol.ObjectRef{settings}, j.Unknown())

	j.Settle(settings, "11")
	v, _ := r.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
}

// The next attempt writes an object an earlier one left unknown. The earlier write is decided by
// its values, the next one by its answer, and neither is mirrored.
func TestJudge_AnUndecidedObjectTheNextAttemptWritesIsDecidedForBoth(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(lostAt("10"))
	j.Report(failed)
	j.Settle(settings, "11")

	j.Begin("run-2", []protocol.ObjectRef{settings}, nil)
	j.Observe(watch.Modified, version("11", "green"))
	require.Empty(t, r.verdicts, "the running attempt holds it too")
	j.Report(planBlue())
	j.Report(protocol.Event{Event: protocol.EventWrite, Object: &settings, UID: "uid-1", ReadVersion: "11",
		Version: "12"})
	j.Observe(watch.Modified, version("12", "blue"))
	j.Report(end)

	v, _ := r.of("11")
	require.Equal(t, RuleContentMatch, v.Rule)
	v, _ = r.of("12")
	require.Equal(t, RuleInSet, v.Rule)
	require.False(t, j.Holding())
}

// Two attempts in a row lose the answer to a write of one object, and an edit follows: each lost
// write is the first version after the one it was sent at that carries its values.
func TestJudge_TwoLostWritesOfOneObjectAreEachTakenByContent(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Report(lostAt("10"))
	j.Report(failed)

	j.Begin("run-2", []protocol.ObjectRef{settings}, nil)
	j.Report(planBlue())
	j.Report(lostAt("11"))
	j.Report(failed)
	j.Observe(watch.Modified, version("11", "green"))
	j.Observe(watch.Modified, version("12", "blue"))
	j.Observe(watch.Modified, version("13", "red"))
	j.Settle(settings, "13")

	for rv, want := range map[string]Rule{"11": RuleContentMatch, "12": RuleContentMatch, "13": RuleContentLater} {
		v, judged := r.of(rv)
		require.True(t, judged, rv)
		require.Equal(t, want, v.Rule, rv)
	}
	v, _ := r.of("13")
	require.Equal(t, AuthorEdit, v.Author)
}

// A plan made at one version does not describe a write sent at another. An edit took the color
// after the plan, so the write was sent again at the edit's version without it, and its answer was
// lost: the unknown event's values, not the plan's, say what that write left.
func TestJudge_ALostWriteSentAtAnotherVersionThanItsPlanIsJudgedByWhatItSent(t *testing.T) {
	r := &recorded{}
	j := New(r.add)
	j.Begin("run-1", []protocol.ObjectRef{settings}, nil)
	j.Report(planGreen())
	j.Observe(watch.Modified, version("11", "red")) // the edit, after the plan
	sent := lostAt("11")
	sent.Expect = map[string]string{"/f:data/f:size": `"L"`}
	j.Report(sent)
	written := version("12", "red")
	_ = unstructured.SetNestedField(written.Object, "L", "data", "size")
	j.Observe(watch.Modified, written)
	j.Settle(settings, "12")

	v, _ := r.of("11")
	require.Equal(t, AuthorEdit, v.Author)
	require.Equal(t, RuleBeforeRead, v.Rule)
	v, _ = r.of("12")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleContentMatch, v.Rule)
}

// A caller that does not know the objects of the commit's build holds every object the watch
// delivers during the attempt: a write whose event overtakes its plan line is still the applier's,
// and an edit of an object the attempt never writes is an edit once the attempt ends.
func TestJudge_AnAttemptThatHoldsEverythingDecidesEachObjectByItsReport(t *testing.T) {
	other := protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "other"}
	edited := version("21", "red")
	edited.SetName("other")
	r := &recorded{}
	j := New(r.add)
	j.BeginAll("run-1", nil)
	j.Observe(watch.Modified, version("11", "green")) // before its plan line
	j.Observe(watch.Modified, edited)
	require.Empty(t, r.verdicts, "both are held while the attempt runs")

	j.Report(planGreen())
	j.Report(written())
	v, _ := r.of("11")
	require.Equal(t, AuthorApplier, v.Author)
	require.Equal(t, RuleInSet, v.Rule)
	_, judged := r.of("21")
	require.False(t, judged, "the attempt has not ended: %s could still be written", other.Name)

	j.Report(end)
	v, _ = r.of("21")
	require.Equal(t, AuthorEdit, v.Author)
	require.Equal(t, RuleNotInSet, v.Rule)
	require.False(t, j.Holding())
}
