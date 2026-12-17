// SPDX-License-Identifier: Apache-2.0

package git

import (
	"encoding/json"
	"maps"
	"math/rand"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// versionWith is a version of one ConfigMap.
func versionWith(data values) *clusterVersion {
	object := fakeNamed("web").Object
	fields := map[string]any{}
	for key, value := range data {
		fields[key] = value
	}
	object["data"] = fields
	raw, _ := json.Marshal(object)
	return &clusterVersion{uid: "u", object: raw}
}

func valuesOf(v *clusterVersion) values {
	if v == nil {
		return nil
	}
	out := values{}
	data, _ := v.decoded()["data"].(map[string]any)
	for key, value := range data {
		out[key], _ = value.(string)
	}
	return out
}

// lineAt is a line where Git and the cluster have the same, at resourceVersion 1.
func lineAt(data values) *versionLine {
	o := &versionLine{}
	o.see(versionWith(data), "1")
	o.agreed = o.live
	return o
}

func TestVersionLine_APushGoesThroughEveryVersionButTheFieldsThatWereEdited(t *testing.T) {
	o := lineAt(values{"a": "a1", "b": "b1", "c": "c1"})
	o.see(versionWith(values{"a": "a2", "b": "b1", "c": "c1"}), "2")
	o.cut(1)
	o.see(versionWith(values{"a": "a2", "b": "b2", "c": "c1"}), "3")
	// A push of a9, b9 and c9 found both edits.
	o.moved(o.agreed, versionWith(values{"a": "a9", "b": "b9", "c": "c9"}), nil, "4")

	was, is := o.of(1)
	assert.Equal(t, values{"a": "a9", "b": "b9", "c": "c9"}, valuesOf(was))
	assert.Equal(
		t,
		values{"a": "a2", "b": "b9", "c": "c9"},
		valuesOf(is),
		"the first commit holds the first edit alone",
	)
	assert.Equal(t, values{"a": "a2", "b": "b2", "c": "c9"}, valuesOf(o.live))
	assert.True(t, o.edited())
}

func TestVersionLine_WhatACommitTakesToGitDependsOnWhatBecameOfTheOneBeforeIt(t *testing.T) {
	two := func() *versionLine {
		o := lineAt(values{"a": "a1", "b": "b1"})
		o.see(versionWith(values{"a": "a2", "b": "b1"}), "2")
		o.cut(1)
		o.see(versionWith(values{"a": "a2", "b": "b2"}), "3")
		o.cut(2)
		return o
	}
	pushed := two()
	pushed.landed(1)
	was, is := pushed.of(2)
	assert.Equal(t, []values{{"a": "a2", "b": "b1"}, {"a": "a2", "b": "b2"}}, []values{valuesOf(was), valuesOf(is)})

	dropped := two()
	dropped.dropped(1)
	was, is = dropped.of(2)
	assert.Equal(t, []values{{"a": "a1", "b": "b1"}, {"a": "a2", "b": "b2"}}, []values{valuesOf(was), valuesOf(is)},
		"the next one writes both")

	refused := two()
	refused.refused(1)
	was, is = refused.of(2)
	assert.Equal(t, []values{{"a": "a1", "b": "b1"}, {"a": "a1", "b": "b2"}}, []values{valuesOf(was), valuesOf(is)},
		"the next one does not write what was refused")
	refused.landed(2)
	assert.True(t, refused.waits(), "and the refused edit still waits")

	nothingNew := two()
	nothingNew.landed(2)
	assert.Equal(t, values{"a": "a1", "b": "b1"}, valuesOf(nothingNew.agreed), "the one before it is not pushed yet")
	nothingNew.landed(1)
	assert.Equal(t, values{"a": "a2", "b": "b2"}, valuesOf(nothingNew.agreed))
	assert.False(t, nothingNew.waits())
}

func TestVersionLine_RemembersWhatWasAgreedAtTheLastCommitThatWasApplied(t *testing.T) {
	o := lineAt(values{"a": "a1"})
	start := o.agreed
	o.moved(start, versionWith(values{"a": "a8"}), nil, "2") // by a run that then failed
	o.moved(o.agreed, versionWith(values{"a": "a9"}), nil, "3")
	require.True(t, o.ahead)
	assert.Same(t, start, o.applied, "the first of them: no commit was applied since")
	o.appliedAt(o.agreed)
	assert.False(t, o.ahead)
}

// told is one thing that the worker hears of an object: a version that the watch shows, or what folder-apply answers.
type told struct {
	version  *clusterVersion
	at       string
	from, to *clusterVersion
}

// history makes up what happens to an object: edits, and pushes that folder-apply merges as the protocol says. It is what
// the watch shows of that, what folder-apply answers, and what Git and the cluster have in the end.
func history(rnd *rand.Rand, start values) ([]told, []told, values, values) {
	cluster, agreed := maps.Clone(start), maps.Clone(start)
	var events, answers []told
	for nr := 2; nr < 9; nr++ {
		key, at := []string{"a", "b", "c"}[rnd.Intn(3)], strconv.Itoa(nr)
		if rnd.Intn(3) > 0 {
			cluster = with(cluster, values{key: at})
		} else {
			if cluster[key] == agreed[key] { // an edit of the field stays
				cluster = with(cluster, values{key: at})
			}
			next := with(agreed, values{key: at})
			answers = append(answers, told{from: versionWith(agreed), to: versionWith(next), at: at})
			agreed = next
		}
		events = append(events, told{version: versionWith(cluster), at: at})
	}
	return events, answers, cluster, agreed
}

// The answer to an apply comes before, between or after the events of the edits around it, and a snapshot can leave events
// out. Whatever comes first, the worker ends up with one belief: what Git and the cluster agree on, and what is an edit.
func TestVersionLine_BelievesTheSameWhateverItHearsFirst(t *testing.T) {
	for seed := range int64(3000) {
		rnd := rand.New(rand.NewSource(seed))
		start := values{"a": "0", "b": "0", "c": "0"}
		events, answers, cluster, agreed := history(rnd, start)
		o := lineAt(start)
		// Each kind comes in its own order, and some events are never seen: the last one is.
		for len(events)+len(answers) > 0 {
			if len(answers) > 0 && (len(events) == 0 || rnd.Intn(2) > 0) {
				o.moved(answers[0].from, answers[0].to, nil, answers[0].at)
				answers = answers[1:]
				continue
			}
			if len(events) == 1 || rnd.Intn(4) > 0 {
				o.see(events[0].version, events[0].at)
			}
			events = events[1:]
		}
		require.Equal(t, agreed, valuesOf(o.agreed), "seed %d", seed)
		require.Equal(t, cluster, valuesOf(o.live), "seed %d", seed)
		require.Empty(t, o.moves, "seed %d", seed)
	}
}
