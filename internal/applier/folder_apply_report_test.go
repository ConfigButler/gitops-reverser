// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/judge"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// reportSink is what a branch worker hands a request for a FolderApplier's report: a judge, and the
// verdicts it reaches.
type reportSink struct {
	mu       sync.Mutex
	verdicts []judge.Verdict
	judge    *judge.Judge
	reports  *git.ApplyReports
}

func newReportSink() *reportSink {
	s := &reportSink{}
	s.judge = judge.New(func(v judge.Verdict) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.verdicts = append(s.verdicts, v)
	})
	s.reports = &git.ApplyReports{
		Dispatcher: &judge.Dispatcher{Judge: s.judge, RecoverWithin: time.Second, Poll: 20 * time.Millisecond},
		ResourceOf: func(protocol.ObjectRef) (schema.GroupVersionResource, bool) {
			return schema.GroupVersionResource{}, false
		},
	}
	return s
}

// verdictOn waits for the verdict on one version of the ConfigMap settings.
func (s *reportSink) verdictOn(t *testing.T, version string) judge.Verdict {
	t.Helper()
	var found judge.Verdict
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, v := range s.verdicts {
			if v.Version == version {
				found = v
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return found
}

var settingsRef = &protocol.ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "team-a", Name: "settings"}

func settingsAt(version string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	u.SetNamespace("team-a")
	u.SetName("settings")
	u.SetUID(types.UID("uid-settings"))
	u.SetResourceVersion(version)
	return u
}

// The FolderApplier answers an apply with its report. The request returns once the answer came, and
// the report is read on into the worker's judge: the version the write made is the applier's, though
// the watch delivered it before the report line.
func TestDirect_AReportedRequestReadsTheReportIntoTheJudge(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	sink := newReportSink()
	stub.set(func(s *stubApplier) {
		s.report = []protocol.Event{
			{Event: protocol.EventPlan, Object: settingsRef, Action: protocol.ActionApply, ReadVersion: "10"},
			{Event: protocol.EventWrite, Object: settingsRef, UID: "uid-settings", ReadVersion: "10", Version: "11"},
			{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded},
		}
		s.onApply = func() { sink.judge.Observe(watch.Modified, settingsAt("11")) }
	})
	started, err := w.Request(context.Background(), claimRef, Ask{
		Want: want(), Commit: "c1", Token: "tok-1", Reports: sink.reports,
	})
	require.NoError(t, err)
	require.NoError(t, started.Unconfirmed)
	v := sink.verdictOn(t, "11")
	assert.Equal(t, judge.AuthorApplier, v.Author)
	assert.Equal(t, judge.RuleInSet, v.Rule)
	require.Eventually(t, func() bool { return !sink.judge.Holding() }, 5*time.Second, 10*time.Millisecond)
}

// A refused request started no run: the judge's attempt ends with it, and a version the watch
// delivers next is judged at once.
func TestDirect_ARefusedReportedRequestEndsTheJudgesAttempt(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	sink := newReportSink()
	stub.set(func(s *stubApplier) { s.applyStatus = http.StatusForbidden })
	_, err := w.Request(context.Background(), claimRef, Ask{
		Want: want(), Commit: "c1", Token: "tok-1", Reports: sink.reports,
	})
	require.Error(t, err)
	assert.True(t, isPermanent(err))
	sink.judge.Observe(watch.Modified, settingsAt("12"))
	v := sink.verdictOn(t, "12")
	assert.Equal(t, judge.AuthorEdit, v.Author)
}

// The answer to a reported request is lost. The judge asks describe, signed as every call is, which
// names no run of the request: nothing of it was written, and the attempt ends.
func TestDirect_AReportedRequestWithNoAnswerIsFollowedByDescribe(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	sink := newReportSink()
	stub.set(func(s *stubApplier) { s.dropApply = true })
	started, err := w.Request(context.Background(), claimRef, Ask{
		Want: want(), Commit: "c1", Token: "tok-1", Reports: sink.reports,
	})
	require.NoError(t, err)
	require.Error(t, started.Unconfirmed)
	require.Eventually(t, func() bool {
		sink.judge.Observe(watch.Modified, settingsAt("13"))
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return len(sink.verdicts) > 0
	}, 5*time.Second, 20*time.Millisecond, "the attempt ends once describe names no run of it")
	assert.False(t, sink.reports.Dispatcher.Open())
}

// The operator restarted while a run it asked for went on. The worker resumed its judge before the
// watch delivered anything; Resume asks describe, which names the run ended, and reads the run's
// record into the judge: the write it holds is the applier's.
func TestDirect_ResumeFollowsARunAnEarlierProcessAskedForByItsRecord(t *testing.T) {
	w, stub := newApplierFixture(t, signingKey())
	sink := newReportSink()
	stub.set(func(s *stubApplier) {
		s.describe.Operation = &protocol.Operation{ID: "tok-1", Commit: "c1", Phase: protocol.PhaseSucceeded}
		s.run = &protocol.Run{
			Operation: *s.describe.Operation,
			Events: []protocol.Event{
				{Event: protocol.EventPlan, Object: settingsRef, Action: protocol.ActionApply, ReadVersion: "10"},
				{
					Event: protocol.EventWrite, Object: settingsRef, UID: "uid-settings",
					ReadVersion: "10", Version: "11",
				},
				{Event: protocol.EventEnd, Phase: protocol.PhaseSucceeded},
			},
		}
	})
	require.NoError(t, sink.reports.Dispatcher.Resume("tok-1"))
	sink.judge.Observe(watch.Modified, settingsAt("11"))

	w.Resume(claimRef, Ask{Commit: "c1", Token: "tok-1", Reports: sink.reports, Abandoned: make(chan struct{})})
	v := sink.verdictOn(t, "11")
	assert.Equal(t, judge.AuthorApplier, v.Author)
	assert.Equal(t, judge.RuleInSet, v.Rule)
}

// An object no event named the resource of is read by the kind the applied cluster serves.
func TestDirect_AnObjectNoEventNamedIsReadByItsKind(t *testing.T) {
	live := settingsAt("17")
	cluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), live)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	noEvents := func(protocol.ObjectRef) (schema.GroupVersionResource, bool) {
		return schema.GroupVersionResource{}, false
	}

	version, found, err := clusterLive{cluster: cluster, mapper: mapper, resourceOf: noEvents}.
		LiveVersion(context.Background(), *settingsRef)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "17", version)

	_, _, err = clusterLive{cluster: cluster, resourceOf: noEvents}.LiveVersion(context.Background(), *settingsRef)
	require.Error(t, err, "without discovery it stays unread")
}
