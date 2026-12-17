// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The steps of folderApplyModel, as text: a scenario is a file with one step on each line, and # starts a comment. It
// does not depend on a seed or on the code that makes steps up, so it keeps its meaning. hack/window-model.sh makes one
// of a seed that fails, and makes it as small as it can.
//
//	edit alice one a=v11              alice sets one.a through the API; a= takes the field away
//	delete bob two                    bob deletes the object two through the API
//	push heard one:a=v1,b=v12 two:-   somebody pushes the file of one, and takes that of two away; heard: the worker looks
//	                                  at the remote then
//	see 2, see all                    the watch shows the worker the next two events, or all of them
//	close                             the commit windows close, and the worker pushes when it may
//	apply                             folder-apply does what it was asked, if anything, and answers
//	apply forbid=two                  the same, and it may not write two: an apply that can fail halfway
//	apply late                        the events of what it wrote come after the answer
//	apply during=edit:bob:one:a=v13   bob edits one between its dry run and its write; also during=delete:bob:one
//	retry                             the next try of an apply that failed is due
//	snapshot                          the watch starts again, with a snapshot
//	wait                              so long that the worker looks again although an apply keeps failing (snapshotHoldLimit)
//	settle                            everything that is left to do happens, and the rules for the end are checked
//
// The API server refuses an object when the numbers of a and b add up to a multiple of five, and it fills in a default: d
// is auto in every object that does not say what it is. The objects one (a=v1, b=v2, c=v3), two (a=v1) and three (c=v3)
// are in Git and in the cluster at the start, each with d=auto. A scenario always ends with settle.
type scenarioStep struct {
	op string
	// who changes the object name, and sets key to value; "" takes it away.
	who, name, key, value string
	docs                  map[string]values
	heard                 bool
	// count is how many events are seen, negative for all.
	count  int
	forbid string
	during *scenarioStep
	late   bool
}

const (
	opEdit     = "edit"
	opDelete   = "delete"
	opPush     = "push"
	opSee      = "see"
	opClose    = "close"
	opApply    = "apply"
	opRetry    = "retry"
	opSnapshot = "snapshot"
	opWait     = "wait"
	opSettle   = "settle"
)

func shortName(who string) string { return strings.TrimSuffix(who, "@example.com") }

// words are the words of a step.
func (s scenarioStep) words() []string {
	out := []string{s.op}
	switch s.op {
	case opEdit:
		out = append(out, shortName(s.who), s.name, s.key+"="+s.value)
	case opDelete:
		out = append(out, shortName(s.who), s.name)
	case opPush:
		if s.heard {
			out = append(out, "heard")
		}
		out = append(out, describeDocs(s.docs))
	case opSee:
		if s.count < 0 {
			out = append(out, "all")
		} else {
			out = append(out, strconv.Itoa(s.count))
		}
	case opApply:
		if s.forbid != "" {
			out = append(out, "forbid="+s.forbid)
		}
		if s.during != nil {
			out = append(out, "during="+strings.Join(s.during.words(), ":"))
		}
		if s.late {
			out = append(out, "late")
		}
	}
	return out
}

func (s scenarioStep) String() string { return strings.Join(s.words(), " ") }

// describeDocs is the files of a push as a step has them.
func describeDocs(docs map[string]values) string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		if docs[name] == nil {
			out = append(out, name+":-")
			continue
		}
		var fields []string
		for _, key := range slices.Sorted(maps.Keys(docs[name])) {
			fields = append(fields, key+"="+docs[name][key])
		}
		out = append(out, name+":"+strings.Join(fields, ","))
	}
	return strings.Join(out, " ")
}

func parseChange(words []string) (scenarioStep, error) {
	switch {
	case len(words) == 4 && words[0] == opEdit:
		if key, value, ok := strings.Cut(words[3], "="); ok && slices.Contains(scenarioObjects(), words[2]) {
			return scenarioStep{op: opEdit, who: words[1] + "@example.com", name: words[2], key: key, value: value}, nil
		}
	case len(words) == 3 && words[0] == opDelete && slices.Contains(scenarioObjects(), words[2]):
		return scenarioStep{op: opDelete, who: words[1] + "@example.com", name: words[2]}, nil
	}
	return scenarioStep{}, fmt.Errorf("no such change: %q", strings.Join(words, " "))
}

func parsePush(words []string) (scenarioStep, error) {
	step := scenarioStep{op: opPush, docs: map[string]values{}}
	for _, word := range words {
		name, fields, ok := strings.Cut(word, ":")
		switch {
		case word == "heard":
			step.heard = true
		case !ok || !slices.Contains(scenarioObjects(), name):
			return step, fmt.Errorf("no such file: %q", word)
		case fields == "-":
			step.docs[name] = nil
		default:
			data := values{}
			for _, field := range strings.FieldsFunc(fields, func(r rune) bool { return r == ',' }) {
				key, value, _ := strings.Cut(field, "=")
				data[key] = value
			}
			step.docs[name] = data
		}
	}
	return step, nil
}

func parseApply(words []string) (scenarioStep, error) {
	step := scenarioStep{op: opApply}
	for _, word := range words {
		name, value, _ := strings.Cut(word, "=")
		switch name {
		case "late":
			step.late = true
		case "forbid":
			step.forbid = value
		case "during":
			during, err := parseChange(strings.Split(value, ":"))
			if err != nil {
				return step, err
			}
			step.during = &during
		default:
			return step, fmt.Errorf("an apply has no %q", word)
		}
	}
	return step, nil
}

func parseStep(line string) (scenarioStep, error) {
	words := strings.Fields(line)
	switch words[0] {
	case opEdit, opDelete:
		return parseChange(words)
	case opPush:
		return parsePush(words[1:])
	case opApply:
		return parseApply(words[1:])
	case opSee:
		if len(words) == 2 && words[1] == "all" {
			return scenarioStep{op: opSee, count: -1}, nil
		}
		if len(words) == 2 {
			count, err := strconv.Atoi(words[1])
			return scenarioStep{op: opSee, count: count}, err
		}
	case opClose, opRetry, opSnapshot, opWait, opSettle:
		if len(words) == 1 {
			return scenarioStep{op: words[0]}, nil
		}
	}
	return scenarioStep{}, fmt.Errorf("no such step: %q", line)
}

// parseScenario are the steps of a scenario.
func parseScenario(t *testing.T, content string) []scenarioStep {
	t.Helper()
	var steps []scenarioStep
	for nr, line := range strings.Split(content, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if strings.TrimSpace(line) == "" {
			continue
		}
		step, err := parseStep(line)
		require.NoError(t, err, "line %d", nr+1)
		steps = append(steps, step)
	}
	return steps
}

func formatScenario(steps []scenarioStep) string {
	var out strings.Builder
	for _, step := range steps {
		out.WriteString(step.String() + "\n")
	}
	return out.String()
}

func playScenario(t *testing.T, slug string, steps []scenarioStep) {
	t.Helper()
	playOn(t, newFolderApplyModel(t, slug), steps)
}

func playOn(t *testing.T, m *folderApplyModel, steps []scenarioStep) {
	t.Helper()
	for _, step := range steps {
		m.play(step)
	}
	if len(steps) == 0 || steps[len(steps)-1].op != opSettle {
		m.play(scenarioStep{op: opSettle})
	}
}

// scenarioDir holds the scenarios that failed once, each named after what happens in it.
const scenarioDir = "testdata/folder-apply"

func TestFolderApplyModel_Scenarios(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(scenarioDir, "*.txt"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".txt")
		t.Run(name, func(t *testing.T) {
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			playScenario(t, "scenario", parseScenario(t, string(content)))
		})
	}
}

// A step reads back as what it was, or a scenario would play something else than what failed.
func TestFolderApplyModel_AStepReadsBackAsItWasWritten(t *testing.T) {
	m := newFolderApplyModel(t, "steps")
	rnd := rand.New(rand.NewSource(1))
	for range 500 {
		step := m.draw(rnd)
		read, err := parseStep(step.String())
		require.NoError(t, err)
		require.Equal(t, step, read)
	}
	for _, wrong := range []string{"edit alice one", "edit alice four a=v1", "push four:-", "apply later", "see", "stop",
		"apply during=edit:alice"} {
		_, err := parseStep(wrong)
		require.Error(t, err, wrong)
	}
}

// TestFolderApplyModel_RandomStepsLoseNoEditAndNoPush makes up edits, pushes and applies. WINDOW_MODEL_SEED plays one
// seed, WINDOW_MODEL_SEEDS that many. A seed that fails prints its steps.
func TestFolderApplyModel_RandomStepsLoseNoEditAndNoPush(t *testing.T) {
	const defaultSeeds = 30
	seeds, steps := envInt("WINDOW_MODEL_SEEDS", defaultSeeds), envInt("WINDOW_MODEL_STEPS", 60)
	if testing.Short() {
		seeds = 2
	}
	first := int64(1)
	if seed := envInt("WINDOW_MODEL_SEED", 0); seed > 0 {
		first, seeds = int64(seed), 1
	}
	reach := map[string]int{}
	for seed := first; seed < first+int64(seeds); seed++ {
		t.Run("seed-"+strconv.FormatInt(seed, 10), func(t *testing.T) {
			for what, n := range playRandomSteps(t, newFolderApplyModel(t, strconv.FormatInt(seed, 10)), seed, steps) {
				reach[what] += n
			}
		})
	}
	for _, what := range folderApplyFloors {
		t.Logf("reached %d times: %s", reach[what], what)
	}
	if t.Failed() || seeds < defaultSeeds || steps < 60 {
		return
	}
	for _, what := range folderApplyFloors {
		assert.Positive(t, reach[what], "the search never reached: %s", what)
	}
}

// playRandomSteps makes up steps and plays them, and says what they reached.
func playRandomSteps(t *testing.T, m *folderApplyModel, seed int64, steps int) map[string]int {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%s\n%s%s", scenarioStart, formatScenario(m.played), scenarioEnd)
		}
	})
	rnd := rand.New(rand.NewSource(seed))
	for i := range steps {
		m.play(m.draw(rnd))
		if i%15 == 14 {
			m.play(scenarioStep{op: opSettle})
		}
	}
	m.play(scenarioStep{op: opSettle})
	return m.reach
}

// scenarioStart and scenarioEnd are around the steps of a seed that fails, in its log.
const (
	scenarioStart = "# the steps of this seed"
	scenarioEnd   = "# the end of the steps"
)

// TestFolderApplyModel_PlaysOneFile plays the scenario in the file WINDOW_MODEL_SCENARIO, with WINDOW_MODEL_REAL on a real
// API server with the real folder-apply.
func TestFolderApplyModel_PlaysOneFile(t *testing.T) {
	file := os.Getenv("WINDOW_MODEL_SCENARIO")
	if file == "" {
		t.Skip("WINDOW_MODEL_SCENARIO names no file")
	}
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	var server *realCluster
	if os.Getenv("WINDOW_MODEL_REAL") != "" {
		server = newRealCluster(t)
	}
	playOn(t, newFolderApplyModelOn(t, "file", server), parseScenario(t, string(content)))
}

// TestFolderApplyModel_MakesAScenarioSmaller takes steps out of the scenario in the file WINDOW_MODEL_SHRINK as long as it
// breaks the same rule, and writes what is left to that file. Each try is a process of its own, since a broken rule ends
// the test.
func TestFolderApplyModel_MakesAScenarioSmaller(t *testing.T) {
	file := os.Getenv("WINDOW_MODEL_SHRINK")
	if file == "" {
		t.Skip("WINDOW_MODEL_SHRINK names no file")
	}
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	steps := parseScenario(t, string(content))
	rule := brokenRule(t, steps)
	require.NotEmpty(t, rule, "the scenario breaks no rule")
	for size := max(1, len(steps)/2); ; {
		smaller := firstThatBreaks(t, rule, without(steps, size))
		switch {
		case smaller != nil:
			steps = smaller
		case size > 1:
			size /= 2
		default:
			text := "# breaks: " + rule + "\n" + formatScenario(steps)
			require.NoError(t, os.WriteFile(file, []byte(text), 0o600))
			t.Logf("%d steps are left\n%s", len(steps), text)
			return
		}
		size = min(size, max(1, len(steps)/2))
	}
}

// without are the lists that are left when a part of steps is taken out, size at a time, and then simpler steps: an
// apply in which nothing goes wrong.
func without(steps []scenarioStep, size int) [][]scenarioStep {
	var out [][]scenarioStep
	for at := 0; at < len(steps); at += size {
		out = append(out, slices.Concat(steps[:at], steps[min(len(steps), at+size):]))
	}
	if size > 1 {
		return out
	}
	for i, step := range steps {
		simpler := func(change func(s *scenarioStep)) {
			next := slices.Clone(steps)
			if change(&next[i]); next[i].String() != step.String() {
				out = append(out, next)
			}
		}
		if step.op == opApply {
			simpler(func(s *scenarioStep) { s.late = false })
			simpler(func(s *scenarioStep) { s.forbid = "" })
			simpler(func(s *scenarioStep) { s.during = nil })
		}
		for name := range step.docs {
			if len(step.docs) > 1 {
				simpler(func(s *scenarioStep) { s.docs = maps.Clone(s.docs); delete(s.docs, name) })
			}
		}
	}
	return out
}

// firstThatBreaks is the first of the lists of steps that breaks rule, nil for none.
func firstThatBreaks(t *testing.T, rule string, lists [][]scenarioStep) []scenarioStep {
	t.Helper()
	atOnce := max(1, runtime.NumCPU()-2)
	if os.Getenv("WINDOW_MODEL_REAL") != "" {
		atOnce = min(atOnce, 6) // each try starts an API server
	}
	for at := 0; at < len(lists); at += atOnce {
		batch := lists[at:min(len(lists), at+atOnce)]
		broke := make([]bool, len(batch))
		var wg sync.WaitGroup
		for i, steps := range batch {
			wg.Go(func() { broke[i] = brokenRule(t, steps) == rule })
		}
		wg.Wait()
		if i := slices.Index(broke, true); i >= 0 {
			return batch[i]
		}
	}
	return nil
}

var brokenRulePattern = regexp.MustCompile(regexp.QuoteMeta(rulePrefix) + `(.*)`)

// brokenRule plays steps in a process of its own, and is the rule that they break, "" for none.
func brokenRule(t *testing.T, steps []scenarioStep) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "scenario.txt")
	if os.WriteFile(file, []byte(formatScenario(steps)), 0o600) != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFolderApplyModel_PlaysOneFile$")
	cmd.Env = append(os.Environ(), "WINDOW_MODEL_SHRINK=", "WINDOW_MODEL_SCENARIO="+file)
	out, _ := cmd.CombinedOutput()
	found := brokenRulePattern.FindSubmatch(out)
	if found == nil {
		return ""
	}
	return string(bytes.TrimSpace(found[1]))
}
