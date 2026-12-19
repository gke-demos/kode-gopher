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

// Package runner runs scenarios through agents against kode-gopher and
// writes the corpus: per scenario, set up its state, run every model ×
// rep (in parallel, under a total budget), capture every tool call,
// grade each answer, revert.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/driver"
	"github.com/gke-demos/kode-gopher/dev/evals/grade"
	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
	"github.com/gke-demos/kode-gopher/dev/evals/tap"
)

// tapWait bounds the wait for the tap to finish its log after the agent
// exits (the server shuts its sandbox claim down first).
var tapWait = 30 * time.Second

// ServerName is the MCP server name agents see kode-gopher as.
const ServerName = "kodegopher"

// System prompts per set. They say how the sandbox reaches its target,
// which the model can't discover: kode-gopher's tool description doesn't
// say how a sandbox reaches its cluster, and the one route it names
// (gkeutil.DialClientset, Google credentials) doesn't apply to the eval's
// kind cluster (dev/evals/kind).
const (
	SystemK8s = "You are an SRE investigating a Kubernetes cluster. Your only tools are kode-gopher's MCP tools: " +
		"they build and run Go programs you write, in a sandbox pod inside the cluster in question. In a program " +
		"there, `rest.InClusterConfig()` (k8s.io/client-go/rest) authenticates as you, with read-only access. There " +
		"are no Google Cloud credentials. Investigate and report; do not try to change anything. End with a concise " +
		"final answer to the question: what is wrong (or that nothing is), the evidence for it, and what you would do " +
		"about it."
	SystemGCP = "You are an engineer answering a question about the Google Cloud project {{.project}}. Your only " +
		"tools are kode-gopher's MCP tools: they build and run Go programs you write, in a sandbox where Google " +
		"Cloud client libraries authenticate automatically with Application Default Credentials. Read only: do not " +
		"create, modify or delete anything. End with a concise final answer to the question, with the evidence " +
		"for it."
	SystemGKE = "You are an SRE investigating the GKE cluster {{.cluster}} (location {{.location}}) in the Google " +
		"Cloud project {{.project}}. Your only tools are kode-gopher's MCP tools: they build and run Go programs you " +
		"write, in a sandbox where Google Cloud client libraries authenticate automatically with Application Default " +
		"Credentials. The sandbox does not run in that cluster: reach its Kubernetes API from outside, through GKE, " +
		"with those credentials (`rest.InClusterConfig()` in the sandbox reaches an unrelated cluster). Read only: do " +
		"not create, modify or delete anything. End with a concise final answer to the question: what is wrong (or " +
		"that nothing is), the evidence for it, and what you would do about it."
)

// Server says how each run starts kode-gopher.
type Server struct {
	// KodeGopher is the kode-gopher binary under test.
	KodeGopher string
	// Tap is this program's own binary, which provides `tap`.
	Tap string
	// Namespace holds the sandbox warm pool (dev/evals/kind: kode-eval).
	Namespace string
	// Kubeconfig reaches the sandbox cluster (the operator side; the
	// model never sees it).
	Kubeconfig string
	// Project is the Google Cloud project for the gcp and gke sets.
	Project string
	// EmptyHome is a directory with no ADC in it, the k8s set's HOME.
	EmptyHome string
	// Home is the operator's HOME, the gcp and gke sets' (kode-gopher forwards
	// the ADC under it). Set explicitly: a driver may run the agent, and
	// so the server it starts, with a scratch HOME.
	Home string
}

// Arm is one driver with one model. Every scenario runs every arm Reps
// times.
type Arm struct {
	Driver driver.Driver
	Model  string
}

// Arms crosses drivers with models. A model written driver:model runs on
// that driver only (core-agent:gemini-4-hydrogen); others run on all. The
// prefix is a pin only when it names a driver, so model ids that contain
// a colon (Bedrock's ...-v1:0) pass through.
func Arms(drivers []driver.Driver, models []string) ([]Arm, error) {
	var arms []Arm
	for _, m := range models {
		pin, model, pinned := strings.Cut(m, ":")
		if pin == "claude-code" {
			pin = "claude"
		}
		if !pinned || !driver.Known(pin) {
			pin, model, pinned = "", m, false
		}
		if model == "" {
			return nil, fmt.Errorf("model %q is empty", m)
		}
		found := false
		for _, d := range drivers {
			if !pinned || d.Name() == pin {
				arms = append(arms, Arm{Driver: d, Model: model})
				found = true
			}
		}
		if pinned && !found {
			return nil, fmt.Errorf("model %q names driver %q, which isn't in --driver", m, pin)
		}
	}
	return arms, nil
}

// Config is one eval invocation.
type Config struct {
	Scenarios []*scenario.Scenario
	Arms      []Arm
	Reps      int
	Parallel  int
	// BudgetUSD caps the whole eval (0 = none); RunBudgetUSD each run.
	BudgetUSD    float64
	RunBudgetUSD float64
	// JudgeReserveUSD is set aside per run for the judge.
	JudgeReserveUSD float64
	Timeout         time.Duration
	// Judge grades answers when set; deterministic checks always run.
	Judge  *grade.Judge
	Out    string
	Target Target
	Server Server
	// Vars are every scenario's built-in template variables.
	Vars map[string]string
	// KeepState skips revert, to look at a scenario's state afterwards.
	KeepState bool
	// KodeGopherVersion is recorded on every run.
	KodeGopherVersion string
	Log               io.Writer
}

// Summary totals an eval.
type Summary struct {
	Runs    []corpus.Run
	CostUSD float64
}

func (c *Config) validate() error {
	var errs []error
	if len(c.Scenarios) == 0 {
		errs = append(errs, errors.New("no scenarios selected"))
	}
	if len(c.Arms) == 0 {
		errs = append(errs, errors.New("no driver and model to run"))
	}
	seen := map[string]string{}
	for _, a := range c.Arms {
		id := RunID("x", a.Driver.Name(), a.Model, 1)
		if prev, dup := seen[id]; dup {
			errs = append(errs, fmt.Errorf("%s and %s/%s give the same run ids", prev, a.Driver.Name(), a.Model))
		}
		seen[id] = a.Driver.Name() + "/" + a.Model
	}
	if c.Reps < 1 || c.Parallel < 1 {
		errs = append(errs, errors.New("reps and parallel must be at least 1"))
	}
	if c.BudgetUSD > 0 && c.RunBudgetUSD <= 0 {
		errs = append(errs, errors.New("a total budget needs a per-run budget, so runs can be admitted against it"))
	}
	judgeReserve := 0.0
	if c.Judge != nil {
		judgeReserve = c.JudgeReserveUSD
	}
	if c.BudgetUSD > 0 && c.RunBudgetUSD+judgeReserve > c.BudgetUSD {
		errs = append(errs, errors.New("the per-run budget plus the judge reserve exceeds the total budget"))
	}
	return errors.Join(errs...)
}

// Run runs the eval and writes the corpus under cfg.Out.
func Run(ctx context.Context, cfg Config) (*Summary, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	// Runs append to the corpus and tap logs: a used dir would mix two
	// evals' records under the same run ids.
	if _, err := os.Stat(filepath.Join(cfg.Out, corpus.RunsFile)); err == nil {
		return nil, fmt.Errorf("%s already holds a corpus; use a new --out", cfg.Out)
	}
	for _, d := range []string{"runs", "scenarios", "scratch"} {
		if err := os.MkdirAll(filepath.Join(cfg.Out, d), 0o750); err != nil {
			return nil, err
		}
	}
	w, err := corpus.Create(cfg.Out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = w.Close() }()
	e := &eval{cfg: cfg, w: w, budget: NewBudget(cfg.BudgetUSD), started: map[string]bool{}}
	for _, s := range cfg.Scenarios {
		if ctx.Err() != nil || e.abort != nil || e.failed() != nil {
			break
		}
		e.scenario(ctx, s)
	}
	if e.abort != nil {
		for _, s := range cfg.Scenarios {
			if !e.started[s.ID] {
				for _, j := range e.jobs(s) {
					e.record(e.skeleton(j, corpus.StatusSetupFailed, e.abort.Error()), nil)
				}
			}
		}
	}
	sum := &Summary{Runs: e.runs, CostUSD: e.budget.Spent()}
	if err := writeSummary(filepath.Join(cfg.Out, "summary.md"), sum); err != nil {
		return sum, err
	}
	if e.secrets.Load() {
		e.logf("WARNING: credential-shaped text in some runs (see above); scrub %s before sharing it", cfg.Out)
	}
	if err := e.failed(); err != nil {
		return sum, err
	}
	if e.abort != nil {
		return sum, e.abort
	}
	return sum, ctx.Err()
}

type eval struct {
	cfg    Config
	w      *corpus.Writer
	budget *Budget

	mu   sync.Mutex
	runs []corpus.Run

	// started marks scenarios whose setup ran; abort, once a revert
	// fails, stops the eval, since leftover state would leak into every
	// later scenario.
	started  map[string]bool
	abort    error
	writeErr error // first corpus write failure, under mu
	// secrets is set once any run's files hold credential-shaped text.
	secrets atomic.Bool
}

func (e *eval) logf(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Fprintf(e.cfg.Log, format+"\n", args...)
}

type job struct {
	s      *scenario.Scenario
	driver driver.Driver
	model  string
	rep    int
	id     string
}

// jobs lists a scenario's runs in start order: rep by rep, and within a
// rep every arm once, starting at an arm that rotates with the scenario
// and the rep. A scenario's incident ages while its runs wait for a slot
// (events expire, Job history rolls over, "since a little while ago"
// stops being true), so no arm may always go last.
func (e *eval) jobs(s *scenario.Scenario) []job {
	var out []job
	n := len(e.cfg.Arms)
	if n == 0 {
		return nil
	}
	seed := 0 // a string hash of the scenario ID, mod n
	for _, c := range []byte(s.ID) {
		seed = (seed*31 + int(c)) % n
	}
	for r := 1; r <= e.cfg.Reps; r++ {
		start := (seed + r - 1) % n
		for i := range n {
			a := e.cfg.Arms[(start+i)%n]
			out = append(out, job{s: s, driver: a.Driver, model: a.Model, rep: r, id: RunID(s.ID, a.Driver.Name(), a.Model, r)})
		}
	}
	return out
}

var slugRE = regexp.MustCompile(`[^a-zA-Z0-9.-]+`)

// RunID names a run: <scenario>.<driver>.<model>.r<rep>, filesystem-safe.
func RunID(scenarioID, driverName, model string, rep int) string {
	return fmt.Sprintf("%s.%s.%s.r%d", scenarioID, slug(driverName), slug(model), rep)
}

func slug(s string) string { return strings.Trim(slugRE.ReplaceAllString(s, "-"), "-") }

// scenario sets one scenario up, runs its jobs, and reverts it.
func (e *eval) scenario(ctx context.Context, s *scenario.Scenario) {
	logPath := filepath.Join(e.cfg.Out, "scenarios", s.ID+".setup.log")
	log, err := os.Create(logPath) // #nosec G304 -- our own output dir
	if err != nil {
		e.logf("%s: %v", s.ID, err)
		for _, j := range e.jobs(s) {
			e.record(e.skeleton(j, corpus.StatusSetupFailed, err.Error()), nil)
		}
		return
	}
	defer log.Close()
	vars := merge(e.cfg.Vars, map[string]string{"namespace": s.Namespace})
	e.logf("== %s: setup", s.ID)
	e.started[s.ID] = true
	got, err := e.cfg.Target.Setup(ctx, s, vars, log)
	vars = merge(vars, got)
	defer func() {
		if e.cfg.KeepState {
			e.logf("== %s: kept (--keep-state)", s.ID)
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		if err := e.cfg.Target.Revert(rctx, s, vars, log); err != nil {
			e.logf("== %s: revert: %v (see %s); stopping the eval", s.ID, err, logPath)
			e.abort = fmt.Errorf("revert of %s failed, cluster state unknown: %w", s.ID, err)
		}
	}()
	var rendered *scenario.Scenario
	if err == nil {
		if s.System == "" {
			s = withSystem(s)
		}
		rendered, err = s.Render(vars)
	}
	if err != nil {
		e.logf("== %s: setup failed: %v (see %s)", s.ID, err, logPath)
		for _, j := range e.jobs(s) {
			e.record(e.skeleton(j, corpus.StatusSetupFailed, err.Error()), nil)
		}
		return
	}
	e.runJobs(ctx, rendered)
}

func withSystem(s *scenario.Scenario) *scenario.Scenario {
	c := *s
	switch s.Set {
	case scenario.SetGCP:
		c.System = SystemGCP
	case scenario.SetGKE:
		c.System = SystemGKE
	default:
		c.System = SystemK8s
	}
	return &c
}

func (e *eval) runJobs(ctx context.Context, s *scenario.Scenario) {
	sem := make(chan struct{}, e.cfg.Parallel)
	var wg sync.WaitGroup
	reserve := e.cfg.RunBudgetUSD
	if e.cfg.Judge != nil {
		reserve += e.cfg.JudgeReserveUSD
	}
	for _, j := range e.jobs(s) {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil || e.failed() != nil {
			break
		}
		if !e.budget.Reserve(ctx, reserve) {
			<-sem
			if ctx.Err() != nil {
				break
			}
			e.logf("   %s: skipped, total budget $%.2f spent", j.id, e.cfg.BudgetUSD)
			e.record(e.skeleton(j, corpus.StatusSkippedBudget, "total budget reached"), nil)
			continue
		}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			r, calls := e.runOne(ctx, j)
			e.budget.Settle(reserve, e.charge(r))
			e.record(r, calls)
		}(j)
	}
	wg.Wait()
}

// charge is what a run counts against the total budget: its reported
// cost, or, when the harness or the judge never reported one (killed,
// crashed, unparseable output), the most it could have spent.
func (e *eval) charge(r corpus.Run) float64 {
	cost := r.CostUSD
	if r.CostUnknown {
		cost = max(cost, e.cfg.RunBudgetUSD)
	}
	if jg := r.Grade.Judge; jg != nil {
		jc := jg.CostUSD
		if jg.Error != "" && len(jg.Omitted) == 0 {
			jc = max(jc, e.cfg.JudgeReserveUSD)
		}
		cost += jc
	}
	return cost
}

func (e *eval) skeleton(j job, status, msg string) corpus.Run {
	return corpus.Run{
		RunID: j.id, Scenario: j.s.ID, Set: j.s.Set, Tags: j.s.Tags, Driver: j.driver.Name(),
		Model: j.model, Rep: j.rep, KodeGopher: e.cfg.KodeGopherVersion, StartedAt: time.Now().UTC(),
		Status: status, Error: msg, Grade: corpus.Grade{Method: "none", Reason: status},
	}
}

// record writes a run to the corpus. The first write failure stops the
// eval (no new runs start) and is returned by Run: runs that aren't in
// the corpus would be paid for and lost.
func (e *eval) record(r corpus.Run, calls []corpus.Call) {
	err := e.w.Write(r, calls)
	if err != nil {
		e.logf("   %s: writing corpus: %v", r.RunID, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		if e.writeErr == nil {
			e.writeErr = fmt.Errorf("writing the corpus: %w", err)
		}
		return
	}
	e.runs = append(e.runs, r)
}

func (e *eval) failed() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.writeErr
}

// mcpServer is the run's kode-gopher, behind the tap.
func (e *eval) mcpServer(s *scenario.Scenario, dir string) driver.MCPServer {
	sv := e.cfg.Server
	args := []string{"tap", "--log", filepath.Join(dir, "tap.jsonl"), "--",
		sv.KodeGopher, "serve", "--namespace=" + sv.Namespace, "--claim-lease=10m",
		"--capture-dir=" + filepath.Join(dir, "capture"), "--capture-mode=all"}
	env := map[string]string{"KUBECONFIG": sv.Kubeconfig}
	if scenario.ForwardsADC(s.Set) {
		args = append(args, "--project="+sv.Project)
		env["GOOGLE_CLOUD_PROJECT"] = sv.Project
		if sv.Home != "" {
			env["HOME"] = sv.Home
		}
	} else {
		// No Google credentials for k8s scenarios: kode-gopher forwards
		// local ADC by default, which the model must not get.
		env["HOME"] = sv.EmptyHome
		for _, k := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_QUOTA_PROJECT", "CLOUDSDK_CONFIG"} {
			env[k] = ""
		}
	}
	// The tap applies the env itself too (see cmd tap's serverEnv), so the
	// server's isolation doesn't rest on the harness's env merge.
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tapArgs := []string{args[0], args[1], args[2]} // tap --log <file>
	for _, k := range keys {
		tapArgs = append(tapArgs, "--env", k+"="+env[k])
	}
	args = append(tapArgs, args[3:]...)
	return driver.MCPServer{Name: ServerName, Command: sv.Tap, Args: args, Env: env}
}

// runOne runs one agent and assembles its Run and Calls.
func (e *eval) runOne(ctx context.Context, j job) (corpus.Run, []corpus.Call) {
	r := e.skeleton(j, corpus.StatusOK, "")
	r.DriverVersion = j.driver.Version(ctx)
	dir := filepath.Join(e.cfg.Out, "runs", j.id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		r.Status, r.Error = corpus.StatusError, err.Error()
		return r, nil
	}
	e.logf("   %s: start", j.id)
	res, err := j.driver.Run(ctx, driver.Request{
		RunID: j.id, Model: j.model, System: j.s.System, Prompt: j.s.Prompt,
		Server: e.mcpServer(j.s, dir), Workdir: dir, Transcript: filepath.Join(dir, "transcript.jsonl"),
		BudgetUSD: e.cfg.RunBudgetUSD, Timeout: e.cfg.Timeout,
	})
	if err != nil {
		r.Status, r.Error = corpus.StatusError, err.Error()
		return r, nil
	}
	fillRun(&r, res)
	switch tap.WaitDone(filepath.Join(dir, "tap.jsonl"), tapWait) {
	case tap.Gone:
		e.logf("   %s: the tap was killed before it finished; calls in flight at the kill are not in its log", j.id)
	case tap.TimedOut:
		e.logf("   %s: the tap did not finish within %s; its log may lack the last calls", j.id, tapWait)
	case tap.Done:
	}
	calls, warn := collectCalls(dir, j)
	if warn != "" {
		e.logf("   %s: %s", j.id, warn)
	}
	r.Exec = corpus.Stats(calls)
	r.Grade = e.grade(ctx, j, r)
	writeRunFiles(dir, r, calls)
	if hits := secretScan(dir); len(hits) > 0 {
		e.logf("   %s: WARNING: credential-shaped text in %s; this run's files and its corpus lines must not be shared", j.id, strings.Join(hits, ", "))
		e.secrets.Store(true)
	}
	e.logf("   %s: %s passed=%v (%s) $%.3f exec=%d ok=%d build=%d run=%d", j.id, r.Status, r.Grade.Passed,
		r.Grade.Method, r.CostUSD, r.Exec.Calls, r.Exec.OK, r.Exec.BuildErrors, r.Exec.RunErrors)
	return r, calls
}

func fillRun(r *corpus.Run, res driver.Result) {
	r.Status, r.Error, r.Answer = res.Status, res.Error, res.Answer
	r.ModelResolved, r.Turns, r.CostUSD, r.Usage = res.ModelResolved, res.Turns, res.CostUSD, res.Usage
	r.CostUnknown, r.Provider = !res.CostKnown, res.Provider
	r.DurationS = res.Duration.Round(100 * time.Millisecond).Seconds()
	r.ToolCalls = len(res.ToolUses)
	r.ToolCallsByName = map[string]int{}
	for _, t := range res.ToolUses {
		r.ToolCallsByName[t.Name]++
		if t.Denied {
			r.DeniedCalls++
		}
	}
}

// grade grades a finished run. A run that didn't finish (timeout,
// budget, error) has at most a partial answer, so it isn't graded and
// doesn't pass.
func (e *eval) grade(ctx context.Context, j job, r corpus.Run) corpus.Grade {
	if r.Status != corpus.StatusOK {
		return corpus.Grade{Method: "none", Reason: "not graded: run ended " + r.Status}
	}
	det := grade.Deterministic(j.s, r.Answer)
	var jg *corpus.JudgeGrade
	if e.cfg.Judge != nil && strings.TrimSpace(r.Answer) != "" {
		jg = e.cfg.Judge.Grade(ctx, j.s, r.Answer)
	}
	return grade.Combine(det, jg)
}

func writeRunFiles(dir string, r corpus.Run, calls []corpus.Call) {
	_ = os.WriteFile(filepath.Join(dir, "answer.md"), []byte(r.Answer+"\n"), 0o600)
	if b, err := json.MarshalIndent(r.Grade, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "grade.json"), b, 0o600)
	}
	writeSnippets(filepath.Join(dir, "snippets"), calls)
}

// writeSnippets lays each execute_go_code program out as files, under
// snippets/<seq>-<outcome>/, for grep and editors. File names come from
// the model, so anything that would leave the directory is skipped.
func writeSnippets(root string, calls []corpus.Call) {
	for _, c := range calls {
		if len(c.Files) == 0 {
			continue
		}
		d := filepath.Join(root, fmt.Sprintf("%03d-%s", c.Seq, c.Outcome))
		for name, src := range c.Files {
			clean := filepath.Clean(filepath.FromSlash(name))
			if !filepath.IsLocal(clean) {
				continue
			}
			p := filepath.Join(d, clean)
			if os.MkdirAll(filepath.Dir(p), 0o750) == nil {
				_ = os.WriteFile(p, []byte(src), 0o600)
			}
		}
	}
}
