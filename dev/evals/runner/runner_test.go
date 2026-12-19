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

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/driver"
	"github.com/gke-demos/kode-gopher/dev/evals/grade"
	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
	"github.com/gke-demos/kode-gopher/dev/evals/tap"
	"github.com/gke-demos/kode-gopher/internal/mcp"
)

func TestBudget(t *testing.T) {
	ctx := context.Background()
	b := NewBudget(1.0)
	if !b.Reserve(ctx, 0.6) {
		t.Fatal("first reservation should fit")
	}
	// A second $0.60 doesn't fit beside the in-flight one: it waits for
	// it to settle instead of being refused.
	got := make(chan bool)
	go func() { got <- b.Reserve(ctx, 0.6) }()
	select {
	case <-got:
		t.Fatal("reservation returned while the in-flight run still held its share")
	case <-time.After(50 * time.Millisecond):
	}
	b.Settle(0.6, 0.1)
	if !<-got {
		t.Fatal("after settling $0.10, $0.60 fits")
	}
	b.Settle(0.6, 0.5)
	// $0.60 spent: another $0.60 can never fit.
	if b.Reserve(ctx, 0.6) {
		t.Error("a run that can't fit even with nothing in flight must be refused")
	}
	if b.Spent() != 0.6 {
		t.Errorf("spent = %v", b.Spent())
	}
	cctx, cancel := context.WithCancel(ctx)
	if !b.Reserve(ctx, 0.3) {
		t.Fatal("$0.30 fits")
	}
	cancel()
	if b.Reserve(cctx, 0.3) {
		t.Error("a canceled wait must not reserve")
	}
	if !NewBudget(0).Reserve(ctx, 1e9) {
		t.Error("a zero budget is unlimited")
	}
	// Float residue after every reservation settled must not leave a
	// fitting run waiting forever.
	r := NewBudget(0.605)
	for range 3 {
		if !r.Reserve(ctx, 0.2) {
			t.Fatal("reserve")
		}
		r.Settle(0.2, 0.135)
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if !r.Reserve(tctx, 0.2) {
		t.Error("$0.20 fits $0.605 - $0.405 but was refused or waited")
	}
}

func TestRunID(t *testing.T) {
	if got := RunID("oom", "core-agent", "claude-sonnet-5-5@20251001", 2); got != "oom.core-agent.claude-sonnet-5-5-20251001.r2" {
		t.Errorf("RunID = %q", got)
	}
}

// fakeDriver plays an agent: it writes the tap log kode-gopher's tap
// would have written, then reports an answer.
type fakeDriver struct {
	mu   sync.Mutex
	reqs []driver.Request
	// killed plays a run killed at its timeout: no result event, so no
	// cost, and only a partial answer.
	killed bool
}

func (f *fakeDriver) Name() string                   { return "fake" }
func (f *fakeDriver) Version(context.Context) string { return "fake 1" }
func (f *fakeDriver) Run(_ context.Context, req driver.Request) (driver.Result, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	logPath := req.Server.Args[slices.Index(req.Server.Args, "--log")+1]
	args, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Files: map[string]string{
		"main.go":          "package x\n\nimport \"context\"\n\nfunc run(ctx context.Context) (any, error) { return 1, nil }\n",
		"../../escape.go":  "package evil\n",
		"/abs/escape.go":   "package evil\n",
		"helper/helper.go": "package helper\n",
	}})
	out, _ := json.Marshal(mcp.ExecuteGoCodeOutput{Phase: "run", Mode: "wrapped", Result: &mcp.Result{Kind: "ok", Value: 1}})
	res, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": "ok"}}, "structuredContent": json.RawMessage(out)})
	rec, _ := json.Marshal(tap.Record{Seq: 1, Tool: corpus.ExecTool, Arguments: args, Result: res, Start: time.Now()})
	if err := os.WriteFile(logPath, append(rec, '\n'), 0o600); err != nil {
		return driver.Result{}, err
	}
	if err := os.WriteFile(tap.DoneMarker(logPath), nil, 0o600); err != nil {
		return driver.Result{}, err
	}
	if f.killed {
		return driver.Result{Status: corpus.StatusTimeout, Answer: "DATABASE_URL looks unset, let me confirm"}, nil
	}
	return driver.Result{
		Status: corpus.StatusOK, Answer: "The api deployment exits: DATABASE_URL is not set.", CostUSD: 0.05, CostKnown: true, Turns: 2,
		ToolUses: []driver.ToolUse{{ID: "1", Name: "mcp__kodegopher__execute_go_code"}},
	}, nil
}

func arms(d driver.Driver, models ...string) []Arm {
	out, err := Arms([]driver.Driver{d}, models)
	if err != nil {
		panic(err)
	}
	return out
}

// namedDriver is a fakeDriver under another name.
type namedDriver struct {
	fakeDriver
	name string
}

func (n *namedDriver) Name() string { return n.name }

func TestArms(t *testing.T) {
	claude, core := &namedDriver{name: "claude"}, &namedDriver{name: "core-agent"}
	got, err := Arms([]driver.Driver{claude, core}, []string{"claude-haiku-4-5", "core-agent:gemini-4-hydrogen"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range got {
		names = append(names, a.Driver.Name()+"/"+a.Model)
	}
	if want := []string{"claude/claude-haiku-4-5", "core-agent/claude-haiku-4-5", "core-agent/gemini-4-hydrogen"}; !slices.Equal(names, want) {
		t.Errorf("Arms = %v, want %v", names, want)
	}
	if _, err := Arms([]driver.Driver{claude}, []string{"core-agent:gemini-4-hydrogen"}); err == nil {
		t.Error("a model pinned to a driver that isn't selected must be refused")
	}
	// claude-code is claude's alias; a prefix that names no driver is part
	// of the model id (Bedrock's ...-v1:0).
	got, err = Arms([]driver.Driver{claude, core}, []string{"claude-code:m1", "anthropic.claude-x-v1:0"})
	if err != nil {
		t.Fatal(err)
	}
	names = nil
	for _, a := range got {
		names = append(names, a.Driver.Name()+"/"+a.Model)
	}
	if want := []string{"claude/m1", "claude/anthropic.claude-x-v1:0", "core-agent/anthropic.claude-x-v1:0"}; !slices.Equal(names, want) {
		t.Errorf("Arms = %v, want %v", names, want)
	}
	for _, bad := range []string{"", "core-agent:"} {
		if _, err := Arms([]driver.Driver{claude, core}, []string{bad}); err == nil {
			t.Errorf("empty model %q must be refused", bad)
		}
	}
}

// TestMCPServerEnv: k8s scenarios get no Google credentials (an empty
// HOME, ADC variables blanked); gcp scenarios get the operator's HOME,
// where kode-gopher finds local ADC to forward.
func TestMCPServerEnv(t *testing.T) {
	e := &eval{cfg: Config{Server: Server{KodeGopher: "/kg", Tap: "/tap", Namespace: "ns", Kubeconfig: "/kc",
		EmptyHome: "/empty", Home: "/home/op", Project: "p"}}}
	k8s := e.mcpServer(testScenario("crash"), "/run")
	if k8s.Env["HOME"] != "/empty" || k8s.Env["GOOGLE_APPLICATION_CREDENTIALS"] != "" || k8s.Env["CLOUDSDK_CONFIG"] != "" {
		t.Errorf("k8s env = %v", k8s.Env)
	}
	if _, ok := k8s.Env["GOOGLE_APPLICATION_CREDENTIALS"]; !ok {
		t.Error("k8s env must blank GOOGLE_APPLICATION_CREDENTIALS, not leave it inherited")
	}
	// The tap applies the same env itself, before the server command.
	args := strings.Join(k8s.Args, " ")
	sep := strings.Index(args, " -- ")
	for _, want := range []string{"--env GOOGLE_APPLICATION_CREDENTIALS= ", "--env HOME=/empty ", "--env KUBECONFIG=/kc "} {
		if i := strings.Index(args, want); i < 0 || i > sep {
			t.Errorf("tap args lack %q before --: %s", want, args)
		}
	}
	g := testScenario("bucket")
	g.Set = scenario.SetGCP
	gcp := e.mcpServer(g, "/run")
	if gcp.Env["HOME"] != "/home/op" || gcp.Env["GOOGLE_CLOUD_PROJECT"] != "p" || !slices.Contains(gcp.Args, "--project=p") {
		t.Errorf("gcp server = %v %v", gcp.Args, gcp.Env)
	}
	// gke scenarios read a GKE cluster through the GKE API: ADC too, and
	// the sandbox cluster's kubeconfig stays the server's.
	k := testScenario("dial")
	k.Set = scenario.SetGKE
	gke := e.mcpServer(k, "/run")
	if gke.Env["HOME"] != "/home/op" || gke.Env["KUBECONFIG"] != "/kc" || !slices.Contains(gke.Args, "--project=p") {
		t.Errorf("gke server = %v %v", gke.Args, gke.Env)
	}
	if got := withSystem(k).System; got != SystemGKE {
		t.Errorf("gke system prompt = %q", got)
	}
}

type fakeTarget struct {
	mu         sync.Mutex
	reverted   []string
	fail       map[string]bool
	revertFail map[string]bool
}

func (f *fakeTarget) Setup(_ context.Context, s *scenario.Scenario, vars map[string]string, _ io.Writer) (map[string]string, error) {
	if f.fail[s.ID] {
		return nil, errors.New("verify did not pass")
	}
	return map[string]string{"node": "worker-" + vars["namespace"]}, nil
}

func (f *fakeTarget) Revert(_ context.Context, s *scenario.Scenario, _ map[string]string, _ io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reverted = append(f.reverted, s.ID)
	if f.revertFail[s.ID] {
		return errors.New("label still set")
	}
	return nil
}

func testScenario(id string) *scenario.Scenario {
	return &scenario.Scenario{
		ID: id, Set: scenario.SetK8s, Namespace: "kev-" + id, Prompt: "What breaks on {{.node}}?",
		Truth: scenario.Truth{Summary: "s", Facts: []scenario.Fact{
			{ID: "env", Text: "t", Critical: true, Match: []string{"DATABASE_URL"}},
		}},
	}
}

func TestRun(t *testing.T) {
	out := t.TempDir()
	drv := &fakeDriver{}
	tgt := &fakeTarget{fail: map[string]bool{"broken": true}}
	cfg := Config{
		Scenarios: []*scenario.Scenario{testScenario("broken"), testScenario("crash")},
		Arms:      arms(drv, "m1", "m2"), Reps: 2, Parallel: 2,
		BudgetUSD: 10, RunBudgetUSD: 1, Timeout: time.Minute, Out: out, Target: tgt,
		Server: Server{KodeGopher: "/bin/kode-gopher", Tap: "/bin/kode-eval", Namespace: "kode-eval", Kubeconfig: "/kc", EmptyHome: "/empty"},
		Vars:   map[string]string{"project": ""},
	}
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Runs) != 8 || len(drv.reqs) != 4 {
		t.Fatalf("%d runs recorded, %d agent runs; want 8 and 4", len(sum.Runs), len(drv.reqs))
	}
	if !slices.Equal(tgt.reverted, []string{"broken", "crash"}) {
		t.Errorf("reverted %v; a failed setup is reverted too", tgt.reverted)
	}
	req := drv.reqs[0]
	if req.Prompt != "What breaks on worker-kev-crash?" || req.System != SystemK8s || req.BudgetUSD != 1 {
		t.Errorf("request = %q / %q / %v", req.Prompt, req.System, req.BudgetUSD)
	}
	if req.Server.Env["HOME"] != "/empty" || req.Server.Env["GOOGLE_APPLICATION_CREDENTIALS"] != "" || req.Server.Command != "/bin/kode-eval" {
		t.Errorf("server = %+v", req.Server)
	}
	if !slices.Contains(req.Server.Args, "--capture-mode=all") {
		t.Errorf("server args = %q", req.Server.Args)
	}

	rf, _ := os.Open(filepath.Join(out, corpus.RunsFile))
	defer rf.Close()
	runs, err := corpus.ReadRuns(rf)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]int{}
	for _, r := range runs {
		status[r.Status]++
		if r.Status == corpus.StatusOK && (!r.Grade.Passed || r.Grade.Method != "deterministic" || r.Exec.OK != 1 || r.CostUSD != 0.05) {
			t.Errorf("run %s = %+v", r.RunID, r)
		}
	}
	if status[corpus.StatusOK] != 4 || status[corpus.StatusSetupFailed] != 4 {
		t.Errorf("statuses = %v", status)
	}
	if sum.CostUSD < 0.199 || sum.CostUSD > 0.201 {
		t.Errorf("total cost = %v, want 0.20", sum.CostUSD)
	}

	cf, _ := os.Open(filepath.Join(out, corpus.CallsFile))
	defer cf.Close()
	calls, err := corpus.ReadCalls(cf)
	if err != nil || len(calls) != 4 || calls[0].Outcome != corpus.OutcomeOK || calls[0].RunID == "" {
		t.Errorf("calls = %d, %v", len(calls), err)
	}

	snip := filepath.Join(out, "runs", "crash.fake.m1.r1", "snippets", "001-ok")
	for _, want := range []string{"main.go", filepath.Join("helper", "helper.go")} {
		if _, err := os.Stat(filepath.Join(snip, want)); err != nil {
			t.Errorf("snippet file %s: %v", want, err)
		}
	}
	// snippets/001-ok/../../escape.go would land in the run dir.
	for _, p := range []string{filepath.Join(out, "runs", "crash.fake.m1.r1", "escape.go"), filepath.Join(snip, "abs")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("a model-supplied path escaped the snippet dir: %s", p)
		}
	}
	md, _ := os.ReadFile(filepath.Join(out, "summary.md"))
	if !strings.Contains(string(md), "crash.fake.m2.r2") || !strings.Contains(string(md), "setup_failed") {
		t.Errorf("summary.md:\n%s", md)
	}
}

func TestRunBudgetSkips(t *testing.T) {
	// Runs cost $0.05 against a $0.40 reservation and a $0.50 budget.
	// With three slots, runs wait for in-flight ones to settle rather
	// than being skipped (an early bug); the fourth can never fit
	// ($0.15 spent + $0.40 > $0.50) and is skipped.
	cfg := Config{
		Scenarios: []*scenario.Scenario{testScenario("crash")}, Arms: arms(&fakeDriver{}, "m"),
		Reps: 4, Parallel: 3, BudgetUSD: 0.5, RunBudgetUSD: 0.4, Out: t.TempDir(), Target: &fakeTarget{},
	}
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]int{}
	for _, r := range sum.Runs {
		status[r.Status]++
	}
	if status[corpus.StatusOK] != 3 || status[corpus.StatusSkippedBudget] != 1 {
		t.Errorf("statuses = %v, want 3 ok and 1 skipped", status)
	}
	if sum.CostUSD > 0.5 {
		t.Errorf("spent $%.2f over a $0.50 budget", sum.CostUSD)
	}
}

// TestRunKilled: runs killed at their timeout report no cost and a
// partial answer. They must not pass, and each is charged its full
// reservation, so the budget can't be overrun by timeouts.
func TestRunKilled(t *testing.T) {
	cfg := Config{
		Scenarios: []*scenario.Scenario{testScenario("crash")}, Arms: arms(&fakeDriver{killed: true}, "m"),
		Reps: 3, Parallel: 1, BudgetUSD: 1, RunBudgetUSD: 0.4, Out: t.TempDir(), Target: &fakeTarget{},
	}
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]int{}
	for _, r := range sum.Runs {
		status[r.Status]++
		if r.Grade.Passed || (r.Status == corpus.StatusTimeout && (r.Grade.Method != "none" || !r.CostUnknown)) {
			t.Errorf("run %s: grade %+v, cost_unknown %v", r.RunID, r.Grade, r.CostUnknown)
		}
	}
	if status[corpus.StatusTimeout] != 2 || status[corpus.StatusSkippedBudget] != 1 {
		t.Errorf("statuses = %v, want 2 timeout and 1 skipped", status)
	}
	if sum.CostUSD < 0.799 || sum.CostUSD > 0.801 {
		t.Errorf("charged $%.3f, want $0.80", sum.CostUSD)
	}
}

// TestRunRevertFailure: state a failed revert leaves behind would leak
// into later scenarios, so the eval stops.
func TestRunRevertFailure(t *testing.T) {
	drv := &fakeDriver{}
	cfg := Config{
		Scenarios: []*scenario.Scenario{testScenario("a"), testScenario("b")}, Arms: arms(drv, "m"),
		Reps: 1, Parallel: 1, Out: t.TempDir(), Target: &fakeTarget{revertFail: map[string]bool{"a": true}},
	}
	sum, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "revert of a") {
		t.Errorf("err = %v, want the revert failure", err)
	}
	if len(drv.reqs) != 1 || len(sum.Runs) != 2 || sum.Runs[1].Status != corpus.StatusSetupFailed {
		t.Errorf("%d agent runs, runs %+v", len(drv.reqs), sum.Runs)
	}
	// The same out dir can't take a second eval.
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "already holds a corpus") {
		t.Errorf("reused out dir: err = %v", err)
	}
}

func TestConfigValidate(t *testing.T) {
	c := Config{Scenarios: []*scenario.Scenario{testScenario("a")}, Arms: arms(&fakeDriver{}, "m"), Reps: 1, Parallel: 1, BudgetUSD: 5}
	if c.validate() == nil {
		t.Error("a total budget without a per-run budget must be refused")
	}
	c.RunBudgetUSD = 6
	if c.validate() == nil {
		t.Error("a per-run budget over the total must be refused")
	}
	c.RunBudgetUSD, c.JudgeReserveUSD = 5, 0.25
	if err := c.validate(); err != nil {
		t.Errorf("without a judge its reserve doesn't count: %v", err)
	}
	c.Judge = &grade.Judge{Model: "haiku"}
	if c.validate() == nil {
		t.Error("a per-run budget plus the judge reserve over the total must be refused")
	}
	c.Judge = nil
	c.RunBudgetUSD, c.Arms = 1, arms(&fakeDriver{}, "sonnet", "sonnet")
	if c.validate() == nil {
		t.Error("duplicate models must be refused")
	}
}

func TestSecretScan(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"transcript.jsonl": `{"text":"token ya29.a0AfB_byC1234567890abcdefghij"}`,
		"capture/x.json":   `{"refresh_token": "1//0gabcdefghijk"}`,
		"tap.jsonl":        `{"result":"pods: 3, private_key absent"}`,
		"calls.jsonl":      `{"result":"{\"refresh_token\": \"1//0gabcdefghijk\"}"}`,
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := secretScan(dir)
	slices.Sort(got)
	if want := []string{"calls.jsonl", filepath.Join("capture", "x.json"), "transcript.jsonl"}; !slices.Equal(got, want) {
		t.Errorf("secretScan = %v, want %v", got, want)
	}
}

// TestJobsOrder: runs go rep by rep, every arm once per rep, and the arm
// that starts first rotates, so no arm always meets the oldest incident.
func TestJobsOrder(t *testing.T) {
	d := &namedDriver{name: "claude"}
	e := &eval{cfg: Config{Arms: arms(d, "m1", "m2", "m3"), Reps: 3}}
	firsts := map[string]bool{}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		js := e.jobs(testScenario(id))
		if len(js) != 9 {
			t.Fatalf("%s: %d jobs", id, len(js))
		}
		for i, j := range js {
			if want := i/3 + 1; j.rep != want {
				t.Fatalf("%s: job %d is rep %d, want %d (rep-major)", id, i, j.rep, want)
			}
		}
		for r := 0; r < 3; r++ {
			seen := map[string]bool{}
			for _, j := range js[r*3 : r*3+3] {
				seen[j.model] = true
			}
			if len(seen) != 3 {
				t.Errorf("%s rep %d: arms %v, want each once", id, r+1, seen)
			}
			firsts[js[r*3].model] = true
		}
	}
	if len(firsts) != 3 {
		t.Errorf("first arms = %v; every arm should go first somewhere", firsts)
	}
}
