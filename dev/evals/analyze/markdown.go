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

package analyze

import (
	"fmt"
	"sort"
	"strings"
)

// Markdown renders the report.
func (r *Report) Markdown() string {
	var b strings.Builder
	o := r.Overview
	b.WriteString("# kode-eval corpus analysis\n\n")
	fmt.Fprintf(&b, "%d runs (%s); %d graded, %d passed; $%.2f; %d output tokens.\n\n",
		o.Runs, kv(o.RunsByStatus), o.Graded, o.Passed, o.CostUSD, o.OutputTokens)
	fmt.Fprintf(&b, "%d tool calls (%s). execute_go_code outcomes: %s. %d distinct programs in %d runs, median %d lines; %d tidied. Median build %d ms, median call %d ms end to end.\n\n",
		o.Calls, kv(o.CallsByTool), kv(o.ExecOutcomes), o.Programs, o.RunsWithCode, o.MedianLines, o.Tidied, o.MedianBuildMS, o.MedianCallMS)
	if o.Withheld > 0 {
		fmt.Fprintf(&b, "**%d examples withheld for holding credential-shaped text.** The corpus itself still has them; don't share it.\n\n", o.Withheld)
	}

	section(&b, "Scenarios")
	b.WriteString("| scenario | runs | passed | not run | cost | mean exec calls |\n|---|---|---|---|---|---|\n")
	for _, s := range r.Scenarios {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | $%.3f | %.1f |\n", s.Scenario, s.Runs, s.Passed, s.NotRun, s.CostUSD, s.Calls)
	}

	section(&b, "By driver and model")
	byCorpus := len(r.Arms) > 0 && r.Arms[0].Corpus != ""
	if byCorpus {
		b.WriteString("| corpus ")
	}
	b.WriteString("| driver | model | runs | passed | not run | agent cost | cost/run | turns | exec calls/run | exec ok | build errors | output tokens/run | median s |\n")
	if byCorpus {
		b.WriteString("|---")
	}
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range r.Arms {
		if byCorpus {
			fmt.Fprintf(&b, "| %s ", a.Corpus)
		}
		perRun, okPct := 0.0, 0.0
		if a.Runs > 0 {
			perRun = a.CostUSD / float64(a.Runs)
		}
		if a.ExecCalls > 0 {
			okPct = 100 * float64(a.ExecOK) / float64(a.ExecCalls)
		}
		cost, per := fmt.Sprintf("$%.3f", a.CostUSD), fmt.Sprintf("$%.3f", perRun)
		if a.CostUnknown > 0 {
			// A lower bound: those runs reported no cost.
			cost, per = fmt.Sprintf("≥ %s (%d unknown)", cost, a.CostUnknown), "n/a"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %s | %s | %.1f | %.1f | %.0f%% | %d | %.0f | %.1f |\n", a.Driver, a.Model, a.Runs,
			a.Passed, a.NotRun, cost, per, a.MeanTurns, a.MeanExec, okPct, a.BuildErrors, a.MeanOutputTokens, a.MedianDurationS)
	}

	section(&b, "Failures by kind")
	countTable(&b, r.Failures, "kind", "calls", true)

	section(&b, "Retries")
	fmt.Fprintf(&b, "Runs whose first program worked: %d. Runs that never got one to work: %d. Mean calls to the first working program: %.2f. Attempt histogram: %s.\n",
		r.Retries.RunsFirstCallOK, r.Retries.RunsNeverOK, r.Retries.MeanCallsToFirstOK, intKV(r.Retries.AttemptHistogram))

	section(&b, "Imports")
	countTable(&b, r.Imports, "import", "programs", false)
	section(&b, "Client construction (package functions that build clients or configs)")
	countTable(&b, r.Constructors, "function", "programs", false)
	section(&b, "Package functions called")
	countTable(&b, r.PkgCalls, "function", "programs", false)
	section(&b, "Method chains (client-go and friends)")
	countTable(&b, r.Chains, "chain", "programs", false)

	section(&b, "Repeated statement blocks")
	b.WriteString("Consecutive top-level statements that recur across runs with local names renamed and literals blanked; the example is the first occurrence.\n\n")
	repeats(&b, r.Windows)
	section(&b, "Repeated helper functions (same body)")
	repeats(&b, r.Helpers)
	section(&b, "Helper names (any body)")
	countTable(&b, r.HelperNames, "name", "programs", false)

	section(&b, "sdk/gkeutil")
	g := r.Gkeutil
	fmt.Fprintf(&b, "%d programs in %d runs import gkeutil; %d lookup_package_docs calls named it; %d programs call rest.InClusterConfig.\n\n", g.Programs, g.Runs, g.DocLookups, g.InClusterRC)
	if len(g.Functions) > 0 {
		countTable(&b, g.Functions, "function", "programs", false)
	}
	return b.String()
}

func section(b *strings.Builder, title string) { fmt.Fprintf(b, "\n## %s\n\n", title) }

func countTable(b *strings.Builder, cs []Count, keyName, unit string, example bool) {
	if len(cs) == 0 {
		b.WriteString("(none)\n")
		return
	}
	if example {
		fmt.Fprintf(b, "| %s | %s | runs | example |\n|---|---|---|---|\n", keyName, unit)
	} else {
		fmt.Fprintf(b, "| %s | %s | runs | sites |\n|---|---|---|---|\n", keyName, unit)
	}
	for _, c := range cs {
		if example {
			fmt.Fprintf(b, "| `%s` | %d | %d | %s |\n", c.Key, c.Programs, c.Runs, cell(c.Example))
		} else {
			fmt.Fprintf(b, "| `%s` | %d | %d | %d |\n", c.Key, c.Programs, c.Runs, c.Sites)
		}
	}
}

func repeats(b *strings.Builder, rs []Repeat) {
	if len(rs) == 0 {
		b.WriteString("(none at this corpus size)\n")
		return
	}
	for i, r := range rs {
		name := ""
		if r.Name != "" {
			name = " `" + r.Name + "`"
		}
		code := strings.TrimSpace(r.Example)
		f := fence(code)
		fmt.Fprintf(b, "%d.%s %d statements, %d runs, %d programs\n\n%sgo\n%s\n%s\n\n", i+1, name, r.Statements, r.Runs, r.Programs, f, code, f)
	}
}

func cell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
}

func kv(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func intKV(m map[int]int) string {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d: %d", k, m[k]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// fence is a code fence longer than any backtick run in code (a raw
// string literal can hold one).
func fence(code string) string {
	longest, run := 0, 0
	for _, c := range code {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}
