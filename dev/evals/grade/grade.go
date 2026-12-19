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

// Package grade scores a final answer against a scenario's truth: a
// deterministic pattern check over facts that carry match patterns, and
// an optional LLM judge that marks every fact and wrong conclusion. The
// judge only marks; the pass rule is code (Score), as in k8s-lookout's
// triage eval (dev/evals/triage/grade.py there), which this follows.
package grade

import (
	"regexp"
	"slices"
	"strings"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

// Deterministic checks every fact with match patterns against answer.
// A fact is present when all its patterns match (case-insensitive). It
// passes when every checkable critical fact is present. s must be
// rendered (scenario.Render).
func Deterministic(s *scenario.Scenario, answer string) *corpus.DetGrade {
	g := &corpus.DetGrade{Facts: map[string]bool{}}
	for _, f := range s.Truth.Facts {
		if len(f.Match) == 0 {
			if f.Critical {
				g.Unchecked = append(g.Unchecked, f.ID)
			}
			continue
		}
		ok := true
		for _, m := range f.Match {
			re, err := regexp.Compile("(?i)" + m)
			if err != nil || !re.MatchString(answer) {
				ok = false
				break
			}
		}
		g.Facts[f.ID] = ok
		if f.Critical {
			g.CriticalChecked++
			if !ok {
				g.MissingCritical = append(g.MissingCritical, f.ID)
			}
		}
	}
	g.Passed = g.CriticalChecked > 0 && len(g.MissingCritical) == 0
	return g
}

// Combine builds a run's Grade. The judge decides when it ran without
// error, and also when its verdict omitted ids but what it did mark
// fails the run (a wrong conclusion asserted, a critical fact marked
// absent); otherwise the deterministic check decides if it checked a
// critical fact, and without one there is no verdict (Method "none").
func Combine(det *corpus.DetGrade, judge *corpus.JudgeGrade) corpus.Grade {
	g := corpus.Grade{Deterministic: det, Judge: judge}
	var markedMissing []string
	if judge != nil {
		for _, id := range judge.MissingCritical {
			if !slices.Contains(judge.Omitted, id) {
				markedMissing = append(markedMissing, id)
			}
		}
	}
	switch {
	case judge != nil && judge.Error == "":
		g.Method, g.Passed = "judge", judge.Passed
		g.Reason = reason(judge.MissingCritical, judge.AssertedWrong)
	case judge != nil && len(judge.Omitted) > 0 && (len(markedMissing) > 0 || len(judge.AssertedWrong) > 0):
		g.Method, g.Passed = "judge", false
		g.Reason = reason(markedMissing, judge.AssertedWrong)
	case det != nil && det.CriticalChecked > 0:
		g.Method, g.Passed = "deterministic", det.Passed
		g.Reason = reason(det.MissingCritical, nil)
		if len(det.Unchecked) > 0 {
			g.Reason = strings.TrimPrefix(g.Reason+"; unchecked "+strings.Join(det.Unchecked, ","), "; ")
		}
	default:
		g.Method, g.Reason = "none", "no judge and no checkable facts"
	}
	if judge != nil && judge.Error != "" {
		g.Reason = strings.TrimPrefix(g.Reason+"; judge failed: "+judge.Error, "; ")
	}
	return g
}

func reason(missing, asserted []string) string {
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "missing "+strings.Join(missing, ","))
	}
	if len(asserted) > 0 {
		parts = append(parts, "asserted "+strings.Join(asserted, ","))
	}
	return strings.Join(parts, "; ")
}
