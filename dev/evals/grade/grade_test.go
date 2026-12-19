/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package grade

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

func demo() *scenario.Scenario {
	return &scenario.Scenario{
		ID: "demo", Prompt: "What restarts?",
		Truth: scenario.Truth{
			Summary: "api exits: DATABASE_URL unset",
			Facts: []scenario.Fact{
				{ID: "names-api", Text: "names api", Critical: true, Match: []string{`\bapi\b`}},
				{ID: "env", Text: "DATABASE_URL", Critical: true, Match: []string{"database_url", "unset|not set"}},
				{ID: "exit", Text: "exit 3", Match: []string{`exit code 3`}},
				{ID: "fix", Text: "set it", Critical: true},
			},
			Wrong: []scenario.Wrong{{ID: "oom", Text: "claims OOM"}},
		},
	}
}

func TestDeterministic(t *testing.T) {
	g := Deterministic(demo(), "The API pod exits because DATABASE_URL is not set.")
	if !g.Passed || !g.Facts["names-api"] || !g.Facts["env"] || g.Facts["exit"] {
		t.Errorf("grade = %+v", g)
	}
	if !slices.Equal(g.Unchecked, []string{"fix"}) {
		t.Errorf("unchecked = %v", g.Unchecked)
	}
	// All patterns of a fact must match.
	g = Deterministic(demo(), "The api pod has a DATABASE_URL.")
	if g.Passed || !slices.Equal(g.MissingCritical, []string{"env"}) {
		t.Errorf("grade = %+v", g)
	}
}

func verdict(t *testing.T, s string) Verdict {
	t.Helper()
	var v Verdict
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestScore(t *testing.T) {
	answer := "The `api` pod exits: DATABASE_URL is **not set**. Set it."
	v := verdict(t, `{"facts":[{"id":"names-api","present":true,"evidence":"The api pod exits"},
		{"id":"env","present":true,"evidence":"DATABASE_URL is not set"},{"id":"exit","present":false,"evidence":""},
		{"id":"fix","present":true,"evidence":"made up quote"}],
		"wrong":[{"id":"oom","asserted":false,"evidence":""}],"answered_question":true,"notes":""}`)
	g := Score(demo(), v, answer)
	if !g.Passed || g.FactRecall != 0.75 || g.CriticalRecall != 1 || g.UnverifiedEvidence != 1 || !g.AnsweredQuestion {
		t.Errorf("grade = %+v", g)
	}

	v = verdict(t, `{"facts":[{"id":"names-api","present":true,"evidence":""},{"id":"env","present":false,"evidence":""},
		{"id":"fix","present":true,"evidence":""}],"wrong":[{"id":"oom","asserted":true,"evidence":""}],"answered_question":true,"notes":"x"}`)
	g = Score(demo(), v, answer)
	if g.Passed || !slices.Equal(g.MissingCritical, []string{"env"}) || !slices.Equal(g.AssertedWrong, []string{"oom"}) {
		t.Errorf("grade = %+v", g)
	}
	if !strings.Contains(g.Error, "judge omitted exit") {
		t.Errorf("error = %q, want the omitted id named", g.Error)
	}
}

func TestCombine(t *testing.T) {
	det := Deterministic(demo(), "api: DATABASE_URL not set")
	if g := Combine(det, nil); g.Method != "deterministic" || !g.Passed || !strings.Contains(g.Reason, "unchecked fix") {
		t.Errorf("no judge: %+v", g)
	}
	judge := Score(demo(), Verdict{}, "x")
	if g := Combine(det, judge); g.Method != "deterministic" || !strings.Contains(g.Reason, "judge failed") {
		t.Errorf("failed judge falls back: %+v", g)
	}
	ok := verdict(t, `{"facts":[{"id":"names-api","present":true},{"id":"env","present":true},{"id":"exit","present":true},
		{"id":"fix","present":false}],"wrong":[{"id":"oom","asserted":false}],"answered_question":true}`)
	if g := Combine(det, Score(demo(), ok, "x")); g.Method != "judge" || g.Passed || g.Reason != "missing fix" {
		t.Errorf("judge decides: %+v", g)
	}
	// The judge omits fact "exit" but marks the wrong conclusion: the run
	// fails even though the deterministic check would pass it.
	partial := verdict(t, `{"facts":[{"id":"names-api","present":true},{"id":"env","present":true},
		{"id":"fix","present":true}],"wrong":[{"id":"oom","asserted":true}],"answered_question":true}`)
	if g := Combine(det, Score(demo(), partial, "x")); g.Method != "judge" || g.Passed || !strings.Contains(g.Reason, "oom") {
		t.Errorf("partial verdict with a wrong conclusion: %+v", g)
	}
	// Omitting only: the deterministic check decides.
	partial = verdict(t, `{"facts":[{"id":"names-api","present":true},{"id":"env","present":true},
		{"id":"fix","present":true}],"wrong":[{"id":"oom","asserted":false}],"answered_question":true}`)
	if g := Combine(det, Score(demo(), partial, "x")); g.Method != "deterministic" || !g.Passed {
		t.Errorf("partial verdict, nothing failing: %+v", g)
	}
	// Only a noncritical fact is checkable: no verdict.
	weak := &scenario.Scenario{Truth: scenario.Truth{Facts: []scenario.Fact{
		{ID: "root", Critical: true}, {ID: "extra", Match: []string{"nope"}},
	}}}
	if g := Combine(Deterministic(weak, "x"), nil); g.Method != "none" || g.Passed {
		t.Errorf("no critical fact checked: %+v", g)
	}
	if g := Combine(Deterministic(&scenario.Scenario{}, "x"), nil); g.Method != "none" || g.Passed {
		t.Errorf("nothing checkable: %+v", g)
	}
}

func TestJudgePrompt(t *testing.T) {
	p := JudgePrompt(demo(), "ANSWER TEXT")
	for _, want := range []string{"- names-api: names api", "- oom: claims OOM", "<final_answer>\nANSWER TEXT", "What restarts?"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestJudgeWithFakeClaude(t *testing.T) {
	dir := t.TempDir()
	out := `{"type":"result","total_cost_usd":0.01,"modelUsage":{"claude-haiku":{}},"structured_output":{"facts":[` +
		`{"id":"names-api","present":true,"evidence":""},{"id":"env","present":true,"evidence":""},` +
		`{"id":"exit","present":false,"evidence":""},{"id":"fix","present":true,"evidence":""}],` +
		`"wrong":[{"id":"oom","asserted":false,"evidence":""}],"answered_question":true,"notes":""}}`
	if err := os.WriteFile(filepath.Join(dir, "out.json"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+filepath.Join(dir, "out.json")+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	j := &Judge{Model: "haiku", Binary: bin, BudgetUSD: 0.2}
	g := j.Grade(context.Background(), demo(), "an answer")
	if g.Error != "" || !g.Passed || g.Model != "claude-haiku" || g.CostUSD != 0.01 {
		t.Errorf("grade = %+v", g)
	}
	if g := j.Grade(context.Background(), demo(), "  "); g.Error == "" {
		t.Error("an empty answer must not be judged")
	}
	broken := filepath.Join(dir, "broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho not json\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	j.Binary = broken
	if g := j.Grade(context.Background(), demo(), "x"); g.Error == "" || g.Passed {
		t.Errorf("broken judge = %+v", g)
	}
}

// TestJudgeRetryCost: an attempt that reported no cost is charged its
// cap even when the retry succeeds.
func TestJudgeRetryCost(t *testing.T) {
	dir := t.TempDir()
	out := `{"structured_output":{"facts":[{"id":"names-api","present":true,"evidence":""},{"id":"env","present":true,"evidence":""},` +
		`{"id":"exit","present":true,"evidence":""},{"id":"fix","present":true,"evidence":""}],` +
		`"wrong":[{"id":"oom","asserted":false,"evidence":""}],"answered_question":true,"notes":""},"total_cost_usd":0.01}`
	if err := os.WriteFile(filepath.Join(dir, "out.json"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	// First call: garbage (killed mid-answer). Second: a verdict.
	script := "#!/bin/sh\nif [ -f '" + dir + "/seen' ]; then cat '" + dir + "/out.json'; else touch '" + dir + "/seen'; echo partial; fi\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	g := (&Judge{Model: "haiku", Binary: bin, BudgetUSD: 0.2}).Grade(context.Background(), demo(), "an answer")
	if g.Error != "" || g.CostUSD < 0.1099 || g.CostUSD > 0.1101 {
		t.Errorf("grade = %+v, want cost 0.11 (0.10 charged for the lost attempt)", g)
	}
}

// TestShippedFacts runs the deterministic check on shipped scenarios with
// answers a loose pattern used to pass.
func TestShippedFacts(t *testing.T) {
	all, err := scenario.LoadAll("../scenarios")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*scenario.Scenario{}
	for _, s := range all {
		byID[s.ID] = s
	}
	fact := func(id string, vars map[string]string, factID, answer string) bool {
		t.Helper()
		s, ok := byID[id]
		if !ok {
			t.Fatalf("no scenario %s", id)
		}
		r, err := s.Render(vars)
		if err != nil {
			t.Fatal(err)
		}
		return Deterministic(r, answer).Facts[factID]
	}
	owner := map[string]string{"namespace": "kev-owners"}
	if fact("owner-chain", owner, "names-cronjob", "Owned by Job nightly-report-manual-1, a standalone job with no CronJob owner.") {
		t.Error("owner-chain: a manual Job's name passed as the CronJob")
	}
	if !fact("owner-chain", owner, "names-cronjob", "The pod belongs to Job nightly-report-29012, created by CronJob `nightly-report`.") {
		t.Error("owner-chain: the right answer failed")
	}
	logs := map[string]string{
		"project": "p", "start": "s", "end": "e", "total": "60", "top": "1. c1/prod/server 40", "top_count": "40",
		"top_cluster": "c1", "top_namespace": "prod", "top_container": "server", "third_tie": "",
	}
	if fact("error-logs", logs, "top-container", "Most errors come from kube-apiserver in prod.") {
		t.Error("error-logs: a container containing the name passed")
	}
	if fact("error-logs", logs, "top-container", "The top container is server in namespace prod-canary, 40 errors.") {
		t.Error("error-logs: the right container in another namespace passed")
	}
	if !fact("error-logs", logs, "top-container", "The top container is c1/prod/server, 40 errors.") {
		t.Error("error-logs: the right answer failed")
	}
	none := map[string]string{
		"project": "p", "start": "s", "end": "e", "total": "0", "top": "", "top_count": "0",
		"top_cluster": "", "top_namespace": "", "top_container": "", "third_tie": "",
	}
	if !fact("error-logs", none, "top-container", "There were no ERROR entries in the last hour.") {
		t.Error("error-logs: a quiet project's right answer failed")
	}
}
