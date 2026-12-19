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

// Package analyze reads eval corpora (runs.jsonl + calls.jsonl) and
// reports what a wrapper SDK could take over: which packages programs
// import, which package functions and client-go chains they call, which
// statement sequences and helper functions recur across runs, how
// builds fail, and how much sdk/gkeutil is used. Code features are
// computed here from the stored source, not stored in the corpus, so
// the analysis can change without re-running anything.
package analyze

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// GkeutilPath is kode-gopher's bundled helper package.
const GkeutilPath = "github.com/gke-demos/kode-gopher/sdk/gkeutil"

// Options tune the report.
type Options struct {
	// Top caps each ranked table (default 15).
	Top int
	// MinRuns: a repeated window or helper must recur in at least this
	// many runs (default: 2, or 10% of runs with programs if larger).
	MinRuns int
	// MinWindow and MaxWindow bound statement windows (default 3, 8).
	MinWindow, MaxWindow int
	// ByCorpus splits the driver and model table by corpus (the run id
	// prefix Qualify adds), to compare evals side by side.
	ByCorpus bool
}

func (o *Options) defaults(runsWithCode int) {
	if o.Top == 0 {
		o.Top = 15
	}
	if o.MinRuns == 0 {
		o.MinRuns = max(2, int(math.Ceil(float64(runsWithCode)/10)))
	}
	if o.MinWindow == 0 {
		o.MinWindow = 3
	}
	if o.MaxWindow == 0 {
		o.MaxWindow = 8
	}
}

// Report is the analysis, as JSON or rendered Markdown.
type Report struct {
	Overview     Overview      `json:"overview"`
	Failures     []Count       `json:"failures"`
	Imports      []Count       `json:"imports"`
	PkgCalls     []Count       `json:"pkg_calls"`
	Constructors []Count       `json:"constructors"`
	Chains       []Count       `json:"chains"`
	Windows      []Repeat      `json:"windows"`
	Helpers      []Repeat      `json:"helpers"`
	HelperNames  []Count       `json:"helper_names"`
	Gkeutil      GkeutilUsage  `json:"gkeutil"`
	Retries      RetryStats    `json:"retries"`
	Scenarios    []ScenarioRow `json:"scenarios"`
	Arms         []ArmRow      `json:"arms"`
}

// Overview totals the corpus.
type Overview struct {
	Runs          int            `json:"runs"`
	RunsByStatus  map[string]int `json:"runs_by_status"`
	Graded        int            `json:"graded"`
	Passed        int            `json:"passed"`
	CostUSD       float64        `json:"cost_usd"`
	OutputTokens  int64          `json:"output_tokens"`
	Calls         int            `json:"calls"`
	CallsByTool   map[string]int `json:"calls_by_tool"`
	ExecOutcomes  map[string]int `json:"exec_outcomes"`
	Programs      int            `json:"programs"` // distinct (run, source) pairs
	RunsWithCode  int            `json:"runs_with_code"`
	Tidied        int            `json:"tidied"`
	MedianLines   int            `json:"median_lines"`
	MedianBuildMS int64          `json:"median_build_ms"`
	MedianCallMS  int64          `json:"median_call_ms"`
	// Withheld counts examples replaced for holding credential-shaped text.
	Withheld int `json:"withheld_examples,omitempty"`
}

// Count is one ranked item: how many programs and runs have it.
type Count struct {
	Key      string `json:"key"`
	Programs int    `json:"programs"`
	Runs     int    `json:"runs"`
	// Sites counts occurrences (call sites); Example is one instance.
	Sites   int    `json:"sites,omitempty"`
	Example string `json:"example,omitempty"`
}

// Repeat is a recurring statement window or helper function.
type Repeat struct {
	Name       string `json:"name,omitempty"`
	Statements int    `json:"statements"`
	Runs       int    `json:"runs"`
	Programs   int    `json:"programs"`
	Example    string `json:"example"`
}

// GkeutilUsage is how much sdk/gkeutil shows up.
type GkeutilUsage struct {
	Programs    int     `json:"programs"`
	Runs        int     `json:"runs"`
	Functions   []Count `json:"functions"`
	DocLookups  int     `json:"doc_lookups"`
	InClusterRC int     `json:"in_cluster_programs"` // programs calling rest.InClusterConfig
}

// RetryStats is how runs got to a working program.
type RetryStats struct {
	AttemptHistogram map[int]int `json:"attempt_histogram"`
	RunsFirstCallOK  int         `json:"runs_first_call_ok"`
	RunsNeverOK      int         `json:"runs_never_ok"`
	// MeanCallsToFirstOK over runs that got one.
	MeanCallsToFirstOK float64 `json:"mean_calls_to_first_ok"`
}

// ScenarioRow is one scenario's pass rate and cost.
type ScenarioRow struct {
	Scenario string `json:"scenario"`
	// Runs that started; NotRun: setup_failed or skipped_budget.
	Runs    int     `json:"runs"`
	NotRun  int     `json:"not_run"`
	Passed  int     `json:"passed"`
	CostUSD float64 `json:"cost_usd"`
	Calls   float64 `json:"mean_exec_calls"`
}

// ArmRow is one driver and model's totals over the runs that started.
type ArmRow struct {
	// Corpus is set with Options.ByCorpus: the Qualify prefix.
	Corpus string `json:"corpus,omitempty"`
	Driver string `json:"driver"`
	Model  string `json:"model"`
	Runs   int    `json:"runs"`
	NotRun int    `json:"not_run"`
	Passed int    `json:"passed"`
	// CostUSD is the agents' reported cost, judge excluded. CostUnknown
	// runs (killed, crashed, an unpriced model) reported none, so with
	// any of them CostUSD is a lower bound.
	CostUSD     float64 `json:"cost_usd"`
	CostUnknown int     `json:"cost_unknown,omitempty"`
	MeanTurns   float64 `json:"mean_turns"`
	MeanExec    float64 `json:"mean_exec_calls"`
	ExecCalls   int     `json:"exec_calls"`
	ExecOK      int     `json:"exec_ok"`
	BuildErrors int     `json:"build_errors"`
	// MeanOutputTokens includes reasoning tokens reported apart.
	MeanOutputTokens float64 `json:"mean_output_tokens"`
	MedianDurationS  float64 `json:"median_duration_s"`
}

// program is one distinct (run, source) pair.
type program struct {
	run   string
	lines int
	f     features
}

// Analyze builds the report.
func Analyze(runs []corpus.Run, calls []corpus.Call, opts Options) *Report {
	r := &Report{}
	r.Overview = overview(runs, calls)
	progs := programs(calls)
	r.Overview.Programs = len(progs)
	r.Overview.RunsWithCode = countRuns(progs)
	r.Overview.MedianLines = int(median(mapSlice(progs, func(p program) int64 { return int64(p.lines) })))
	opts.defaults(r.Overview.RunsWithCode)
	r.Failures = failures(calls, opts.Top*2)
	r.Imports = topCounts(importSets(calls), opts.Top*2, nil)
	r.PkgCalls = topCounts(featureSets(progs, func(f features) []string { return f.pkgCalls }), opts.Top*2, nil)
	r.Constructors = topCounts(featureSets(progs, func(f features) []string { return f.pkgCalls }), opts.Top, isConstructor)
	r.Chains = topCounts(featureSets(progs, func(f features) []string { return f.chains }), opts.Top*2, nil)
	r.Windows = windows(progs, opts)
	r.Helpers = helpers(progs, opts)
	r.HelperNames = helperNames(progs, opts.Top)
	r.Gkeutil = gkeutil(progs, calls)
	r.Retries = retries(calls)
	r.Scenarios = scenarios(runs)
	r.Arms = arms(runs, opts.ByCorpus)
	r.Overview.Withheld = r.withholdSecrets()
	return r
}

// withholdSecrets replaces every example holding credential-shaped text
// (the runner's own scan) and returns how many it replaced. The runner
// warns about such runs, but the analysis is what gets shared.
func (r *Report) withholdSecrets() int {
	n := 0
	fix := func(s *string) {
		if corpus.HasSecret(*s) {
			*s, n = withheldExample, n+1
		}
	}
	for _, cs := range [][]Count{r.Failures, r.Imports, r.PkgCalls, r.Constructors, r.Chains, r.HelperNames} {
		for i := range cs {
			fix(&cs[i].Example)
		}
	}
	for _, rs := range [][]Repeat{r.Windows, r.Helpers} {
		for i := range rs {
			fix(&rs[i].Example)
		}
	}
	return n
}

const withheldExample = "[withheld: credential-shaped text]"

func overview(runs []corpus.Run, calls []corpus.Call) Overview {
	o := Overview{RunsByStatus: map[string]int{}, CallsByTool: map[string]int{}, ExecOutcomes: map[string]int{}}
	o.Runs = len(runs)
	for _, r := range runs {
		o.RunsByStatus[r.Status]++
		o.CostUSD += r.CostUSD + judgeCost(r)
		o.OutputTokens += r.Usage.OutputTokens
		if r.Grade.Method != "none" && r.Grade.Method != "" {
			o.Graded++
			if r.Grade.Passed {
				o.Passed++
			}
		}
	}
	var build, lat []int64
	for _, c := range calls {
		o.Calls++
		o.CallsByTool[c.Tool]++
		lat = append(lat, c.LatencyMS)
		if c.Tool != corpus.ExecTool {
			continue
		}
		o.ExecOutcomes[c.Outcome]++
		if c.Tidied {
			o.Tidied++
		}
		if c.Phase != "" {
			build = append(build, c.BuildMS)
		}
	}
	o.MedianBuildMS, o.MedianCallMS = median(build), median(lat)
	return o
}

func judgeCost(r corpus.Run) float64 {
	if r.Grade.Judge != nil {
		return r.Grade.Judge.CostUSD
	}
	return 0
}

// programs dedupes execute_go_code sources per run (a resent program
// counts once) and parses each.
func programs(calls []corpus.Call) []program {
	seen := map[string]bool{}
	var out []program
	for _, c := range calls {
		if c.Tool != corpus.ExecTool || len(c.Files) == 0 {
			continue
		}
		key := c.RunID + "\x00" + c.CodeSHA256
		if seen[key] {
			continue
		}
		seen[key] = true
		f, ok := inspect(c.Files)
		if !ok {
			continue
		}
		out = append(out, program{run: c.RunID, lines: c.Lines, f: f})
	}
	return out
}

func countRuns(progs []program) int {
	runs := map[string]bool{}
	for _, p := range progs {
		runs[p.run] = true
	}
	return len(runs)
}

// set is one program's (or call's) keys, attributed to its run.
type set struct {
	run  string
	keys []string
}

func importSets(calls []corpus.Call) []set {
	seen := map[string]bool{}
	var out []set
	for _, c := range calls {
		key := c.RunID + "\x00" + c.CodeSHA256
		if c.Tool != corpus.ExecTool || c.CodeSHA256 == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, set{run: c.RunID, keys: c.Imports})
	}
	return out
}

func featureSets(progs []program, get func(features) []string) []set {
	out := make([]set, 0, len(progs))
	for _, p := range progs {
		out = append(out, set{run: p.run, keys: get(p.f)})
	}
	return out
}

// topCounts ranks keys by the runs, then programs, that have them.
func topCounts(sets []set, top int, keep func(string) bool) []Count {
	type agg struct {
		programs, sites int
		runs            map[string]bool
	}
	by := map[string]*agg{}
	for _, s := range sets {
		inProgram := map[string]bool{}
		for _, k := range s.keys {
			if keep != nil && !keep(k) {
				continue
			}
			a := by[k]
			if a == nil {
				a = &agg{runs: map[string]bool{}}
				by[k] = a
			}
			a.sites++
			a.runs[s.run] = true
			if !inProgram[k] {
				inProgram[k] = true
				a.programs++
			}
		}
	}
	out := make([]Count, 0, len(by))
	for k, a := range by {
		out = append(out, Count{Key: k, Programs: a.programs, Runs: len(a.runs), Sites: a.sites})
	}
	sortCounts(out)
	return head(out, top)
}

func sortCounts(cs []Count) {
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Runs != cs[j].Runs {
			return cs[i].Runs > cs[j].Runs
		}
		if cs[i].Programs != cs[j].Programs {
			return cs[i].Programs > cs[j].Programs
		}
		return cs[i].Key < cs[j].Key
	})
}

func head[T any](s []T, n int) []T {
	if n > 0 && len(s) > n {
		return s[:n]
	}
	return s
}

// isConstructor picks package functions that build a client or config.
// Standard-library packages (no dot in the first path element) are left
// out: context.WithTimeout, errors.New and json.NewEncoder are in nearly
// every program and would crowd out the clients.
func isConstructor(key string) bool {
	i := strings.LastIndex(key, ".")
	if i < 0 {
		return false
	}
	first, _, _ := strings.Cut(key[:i], "/")
	if !strings.Contains(first, ".") {
		return false
	}
	fn := key[i+1:]
	for _, p := range []string{"New", "Dial", "InClusterConfig", "BuildConfigFrom", "FindDefaultCredentials", "DefaultTokenSource", "RESTConfig", "NewForConfig", "With"} {
		if strings.HasPrefix(fn, p) {
			return true
		}
	}
	return false
}

// Qualify prefixes a corpus's run ids, so corpora from different evals
// can be analyzed together: run ids (<scenario>.<model>.r<rep>) repeat
// across evals, and runs are the unit of every count.
func Qualify(prefix string, runs []corpus.Run, calls []corpus.Call) {
	for i := range runs {
		runs[i].RunID = prefix + "/" + runs[i].RunID
	}
	for i := range calls {
		calls[i].RunID = prefix + "/" + calls[i].RunID
	}
}

// failures ranks failure kinds: Sites counts calls, Programs distinct
// (run, source) programs, so a program resent unchanged counts once.
func failures(calls []corpus.Call, top int) []Count {
	by := map[string]*Count{}
	runs := map[string]map[string]bool{}
	progs := map[string]map[string]bool{}
	for _, c := range calls {
		kind := failureKind(c)
		if kind == "" {
			continue
		}
		cnt := by[kind]
		if cnt == nil {
			cnt = &Count{Key: kind, Example: firstLine(c.ErrorExcerpt)}
			by[kind] = cnt
			runs[kind] = map[string]bool{}
			progs[kind] = map[string]bool{}
		}
		cnt.Sites++
		prog := c.CodeSHA256
		if prog == "" {
			prog = fmt.Sprintf("seq:%d", c.Seq) // no source: count the call
		}
		progs[kind][c.RunID+"\x00"+prog] = true
		runs[kind][c.RunID] = true
	}
	out := make([]Count, 0, len(by))
	for k, c := range by {
		c.Runs, c.Programs = len(runs[k]), len(progs[k])
		out = append(out, *c)
	}
	sortCounts(out)
	return head(out, top)
}

// failureKind re-derives build categories from the stored excerpt so a
// corpus written by an older classifier is counted with the current rules.
func failureKind(c corpus.Call) string {
	if strings.HasPrefix(c.ErrorKind, "build:") && c.ErrorExcerpt != "" {
		return "build:" + corpus.ClassifyBuild(c.ErrorExcerpt)
	}
	return c.ErrorKind
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func gkeutil(progs []program, calls []corpus.Call) GkeutilUsage {
	var g GkeutilUsage
	runs := map[string]bool{}
	var sets []set
	for _, p := range progs {
		uses, inCluster := false, false
		var fns []string
		for _, k := range p.f.pkgCalls {
			if strings.HasPrefix(k, GkeutilPath+".") {
				uses = true
				fns = append(fns, strings.TrimPrefix(k, GkeutilPath+"."))
			}
			if k == "k8s.io/client-go/rest.InClusterConfig" {
				inCluster = true
			}
		}
		if uses {
			g.Programs++
			runs[p.run] = true
			sets = append(sets, set{run: p.run, keys: fns})
		}
		if inCluster {
			g.InClusterRC++
		}
	}
	g.Runs = len(runs)
	g.Functions = topCounts(sets, 0, nil)
	for _, c := range calls {
		if c.Tool == "lookup_package_docs" && strings.Contains(string(c.Arguments), "gkeutil") {
			g.DocLookups++
		}
	}
	return g
}

func retries(calls []corpus.Call) RetryStats {
	s := RetryStats{AttemptHistogram: map[int]int{}}
	type runAgg struct{ n, firstOK int }
	by := map[string]*runAgg{}
	var order []string
	for _, c := range calls {
		if c.Tool != corpus.ExecTool {
			continue
		}
		s.AttemptHistogram[c.Attempt]++
		a := by[c.RunID]
		if a == nil {
			a = &runAgg{}
			by[c.RunID] = a
			order = append(order, c.RunID)
		}
		a.n++
		if c.Outcome == corpus.OutcomeOK && a.firstOK == 0 {
			a.firstOK = a.n
		}
	}
	total, got := 0, 0
	for _, id := range order {
		a := by[id]
		switch a.firstOK {
		case 0:
			s.RunsNeverOK++
		case 1:
			s.RunsFirstCallOK++
		}
		if a.firstOK > 0 {
			total += a.firstOK
			got++
		}
	}
	if got > 0 {
		s.MeanCallsToFirstOK = math.Round(float64(total)/float64(got)*100) / 100
	}
	return s
}

func scenarios(runs []corpus.Run) []ScenarioRow {
	by := map[string]*ScenarioRow{}
	execCalls := map[string]int{}
	for _, r := range runs {
		row := by[r.Scenario]
		if row == nil {
			row = &ScenarioRow{Scenario: r.Scenario}
			by[r.Scenario] = row
		}
		if r.Status == corpus.StatusSetupFailed || r.Status == corpus.StatusSkippedBudget {
			row.NotRun++
			continue
		}
		row.Runs++
		if r.Grade.Passed {
			row.Passed++
		}
		row.CostUSD += r.CostUSD + judgeCost(r)
		execCalls[r.Scenario] += r.Exec.Calls
	}
	out := make([]ScenarioRow, 0, len(by))
	for k, row := range by {
		if row.Runs > 0 {
			row.Calls = math.Round(float64(execCalls[k])/float64(row.Runs)*10) / 10
		}
		row.CostUSD = math.Round(row.CostUSD*1000) / 1000
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scenario < out[j].Scenario })
	return out
}

func arms(runs []corpus.Run, byCorpus bool) []ArmRow {
	type acc struct {
		row        ArmRow
		turns, out int64
		durations  []int64
	}
	by := map[string]*acc{}
	var keys []string
	for _, r := range runs {
		var cor string
		if byCorpus {
			cor, _, _ = strings.Cut(r.RunID, "/")
		}
		k := cor + "\x00" + r.Driver + "\x00" + r.Model
		a := by[k]
		if a == nil {
			a = &acc{row: ArmRow{Corpus: cor, Driver: r.Driver, Model: r.Model}}
			by[k] = a
			keys = append(keys, k)
		}
		if r.Status == corpus.StatusSetupFailed || r.Status == corpus.StatusSkippedBudget {
			a.row.NotRun++
			continue
		}
		a.row.Runs++
		if r.Grade.Passed {
			a.row.Passed++
		}
		if r.CostUnknown {
			a.row.CostUnknown++
		} else {
			a.row.CostUSD += r.CostUSD
		}
		a.row.ExecCalls += r.Exec.Calls
		a.row.ExecOK += r.Exec.OK
		a.row.BuildErrors += r.Exec.BuildErrors
		a.turns += int64(r.Turns)
		a.out += r.Usage.OutputTokens + r.Usage.ReasoningTokens
		a.durations = append(a.durations, int64(r.DurationS*10))
	}
	sort.Strings(keys)
	out := make([]ArmRow, 0, len(keys))
	for _, k := range keys {
		a := by[k]
		if n := float64(a.row.Runs); n > 0 {
			a.row.MeanTurns = math.Round(float64(a.turns)/n*10) / 10
			a.row.MeanExec = math.Round(float64(a.row.ExecCalls)/n*10) / 10
			a.row.MeanOutputTokens = math.Round(float64(a.out) / n)
			a.row.MedianDurationS = float64(median(a.durations)) / 10
		}
		a.row.CostUSD = math.Round(a.row.CostUSD*1000) / 1000
		out = append(out, a.row)
	}
	return out
}

func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]int64(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

func mapSlice[T any, U any](s []T, f func(T) U) []U {
	out := make([]U, 0, len(s))
	for _, v := range s {
		out = append(out, f(v))
	}
	return out
}

// JSON renders the report as indented JSON.
func (r *Report) JSON() ([]byte, error) { return json.MarshalIndent(r, "", "  ") }
