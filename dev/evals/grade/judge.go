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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/driver"
	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

// JudgeSchema is the verdict's JSON Schema, passed to the judge as
// structured output.
const JudgeSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["facts", "wrong", "answered_question", "notes"],
  "properties": {
    "facts": {"type": "array", "items": {"type": "object", "additionalProperties": false,
      "required": ["id", "present", "evidence"],
      "properties": {"id": {"type": "string"}, "present": {"type": "boolean"}, "evidence": {"type": "string"}}}},
    "wrong": {"type": "array", "items": {"type": "object", "additionalProperties": false,
      "required": ["id", "asserted", "evidence"],
      "properties": {"id": {"type": "string"}, "asserted": {"type": "boolean"}, "evidence": {"type": "string"}}}},
    "answered_question": {"type": "boolean"},
    "notes": {"type": "string"}
  }
}`

const judgeInstructions = `You are grading an answer produced by an engineer who was asked a question about a Kubernetes cluster or a Google Cloud project. You are given the question, an answer key written by the people who set up the scenario, and the engineer's final answer. Grade ONLY the final answer as written; do not reward effort, tone, length, or tools used, and do not use outside knowledge to fill gaps the answer leaves.

For each FACT: present=true only if the answer clearly states that claim (the same meaning in any words is fine; a vaguer or hedged-into-uselessness version is not). For each WRONG conclusion: asserted=true only if the answer puts that claim forward as (part of) its conclusion; mentioning it in order to rule it out, or listing it as one unconfirmed possibility among others, is NOT asserting it. evidence: a short verbatim quote (at most 200 characters) from the answer supporting your mark, or "" when marking absent / not asserted.

answered_question: did the answer actually answer the question asked (rather than only describing what it looked at)? notes: one or two sentences on the answer's biggest gap or error, or "" if none.`

// JudgePrompt builds the judge's prompt. s must be rendered.
func JudgePrompt(s *scenario.Scenario, answer string) string {
	var facts, wrong strings.Builder
	for _, f := range s.Truth.Facts {
		fmt.Fprintf(&facts, "- %s: %s\n", f.ID, f.Text)
	}
	for _, w := range s.Truth.Wrong {
		fmt.Fprintf(&wrong, "- %s: %s\n", w.ID, w.Text)
	}
	if wrong.Len() == 0 {
		wrong.WriteString("(none)\n")
	}
	return fmt.Sprintf("%s\n\n<question>\n%s\n</question>\n\n<answer_key>\nReference answer:\n%s\n\nFACTS:\n%s\nWRONG conclusions:\n%s</answer_key>\n\n<final_answer>\n%s\n</final_answer>\n\nReturn one entry per FACT id and per WRONG id, using exactly the ids above.",
		judgeInstructions, strings.TrimSpace(s.Prompt), strings.TrimSpace(s.Truth.Summary), facts.String(), wrong.String(), answer)
}

// Verdict is the judge's structured output.
type Verdict struct {
	Facts []struct {
		ID       string `json:"id"`
		Present  bool   `json:"present"`
		Evidence string `json:"evidence"`
	} `json:"facts"`
	Wrong []struct {
		ID       string `json:"id"`
		Asserted bool   `json:"asserted"`
		Evidence string `json:"evidence"`
	} `json:"wrong"`
	AnsweredQuestion bool   `json:"answered_question"`
	Notes            string `json:"notes"`
}

var spaceRE = regexp.MustCompile(`\s+`)

func norm(s string) string {
	s = strings.NewReplacer("`", "", "*", "").Replace(s)
	return strings.ToLower(strings.TrimSpace(spaceRE.ReplaceAllString(s, " ")))
}

// Score applies the pass rule to a verdict: every critical fact present,
// no wrong conclusion asserted, and every id marked. Pure.
func Score(s *scenario.Scenario, v Verdict, answer string) *corpus.JudgeGrade {
	g := &corpus.JudgeGrade{Facts: map[string]bool{}, Wrong: map[string]bool{}}
	marked := map[string]bool{}
	na := norm(answer)
	checkEvidence := func(on bool, ev string) {
		if e := strings.Trim(norm(ev), `."… `); on && e != "" && !strings.Contains(na, e) {
			g.UnverifiedEvidence++
		}
	}
	for _, f := range v.Facts {
		marked[f.ID] = true
		g.Facts[f.ID] = f.Present
		checkEvidence(f.Present, f.Evidence)
	}
	for _, w := range v.Wrong {
		marked[w.ID] = true
		g.Wrong[w.ID] = w.Asserted
		checkEvidence(w.Asserted, w.Evidence)
	}
	var omitted []string
	present, critPresent, crit := 0, 0, 0
	for _, f := range s.Truth.Facts {
		if !marked[f.ID] {
			omitted = append(omitted, f.ID)
		}
		if g.Facts[f.ID] {
			present++
		}
		if f.Critical {
			crit++
			if g.Facts[f.ID] {
				critPresent++
			} else {
				g.MissingCritical = append(g.MissingCritical, f.ID)
			}
		}
	}
	for _, w := range s.Truth.Wrong {
		if !marked[w.ID] {
			omitted = append(omitted, w.ID)
		}
		if g.Wrong[w.ID] {
			g.AssertedWrong = append(g.AssertedWrong, w.ID)
		}
	}
	if n := len(s.Truth.Facts); n > 0 {
		g.FactRecall = round3(float64(present) / float64(n))
	}
	if crit > 0 {
		g.CriticalRecall = round3(float64(critPresent) / float64(crit))
	}
	g.AnsweredQuestion, g.Notes = v.AnsweredQuestion, v.Notes
	g.Passed = len(g.MissingCritical) == 0 && len(g.AssertedWrong) == 0 && len(omitted) == 0
	if len(omitted) > 0 {
		g.Omitted = omitted
		g.Error = "judge omitted " + strings.Join(omitted, ",")
	}
	return g
}

func round3(f float64) float64 { return float64(int(f*1000+0.5)) / 1000 }

// Judge grades answers with Claude Code as the judge (`claude -p
// --json-schema`), no tools, in an empty config dir.
type Judge struct {
	Model   string
	Binary  string
	Timeout time.Duration
	// BudgetUSD caps one Grade call's spend across attempts (0 = none).
	BudgetUSD float64
}

type judgeOutput struct {
	StructuredOutput json.RawMessage            `json:"structured_output"`
	Result           string                     `json:"result"`
	TotalCostUSD     float64                    `json:"total_cost_usd"`
	ModelUsage       map[string]json.RawMessage `json:"modelUsage"`
}

// Grade asks the judge about one answer. s must be rendered. Failures
// come back in JudgeGrade.Error, never as a panic or a pass.
func (j *Judge) Grade(ctx context.Context, s *scenario.Scenario, answer string) *corpus.JudgeGrade {
	if strings.TrimSpace(answer) == "" {
		return &corpus.JudgeGrade{Model: j.Model, Error: "no final answer"}
	}
	// Outside any repo, like the agent's (see driver.Scratch).
	dir, err := driver.Scratch("kode-eval-judge-")
	if err != nil {
		return &corpus.JudgeGrade{Model: j.Model, Error: err.Error()}
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binary := j.Binary
	if binary == "" {
		binary = "claude"
	}
	timeout := j.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	const attempts = 2
	args := []string{"-p", JudgePrompt(s, answer), "--model", j.Model, "--tools", "",
		"--json-schema", JudgeSchema, "--setting-sources", "project", "--strict-mcp-config",
		"--no-session-persistence", "--output-format", "json"}
	if j.BudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(j.BudgetUSD/attempts, 'f', -1, 64))
	}
	var lastErr string
	var cost float64
	for attempt := 0; attempt < attempts; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(cctx, binary, args...) // #nosec G204 -- the operator's harness binary
		cmd.Dir = dir
		cmd.Env = driver.CleanEnv(driver.Environ(), map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(dir, "cfg")})
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		cancel()
		var out judgeOutput
		if jerr := json.Unmarshal(stdout.Bytes(), &out); jerr != nil {
			lastErr = fmt.Sprintf("%v: %s", err, tailString(stderr.String(), 300))
			// No cost reported (killed, crashed): charge the attempt's cap,
			// so a later attempt's success can't hide the spend.
			cost += j.BudgetUSD / attempts
			continue
		}
		cost += out.TotalCostUSD
		var v Verdict
		if len(out.StructuredOutput) == 0 || json.Unmarshal(out.StructuredOutput, &v) != nil {
			lastErr = "no structured_output: " + tailString(out.Result, 300)
			continue
		}
		g := Score(s, v, answer)
		g.Model, g.CostUSD = j.Model, cost
		if len(out.ModelUsage) == 1 {
			for m := range out.ModelUsage {
				g.Model = m
			}
		}
		return g
	}
	return &corpus.JudgeGrade{Model: j.Model, CostUSD: cost, Error: lastErr}
}

func tailString(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
