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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/driver"
	"github.com/gke-demos/kode-gopher/dev/evals/grade"
	"github.com/gke-demos/kode-gopher/dev/evals/runner"
	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	dir := fs.String("scenarios", "dev/evals/scenarios", "scenario tree")
	set := fs.String("set", "", "only this set (k8s, hard, gcp or gke)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	all, err := scenario.LoadAll(*dir)
	if err != nil {
		return err
	}
	sel, err := scenario.Filter(all, *set, nil)
	if err != nil {
		return err
	}
	for _, s := range sel {
		fmt.Printf("%-20s %-4s %-28s %s\n", s.ID, s.Set, strings.Join(s.Tags, ","), s.Title)
	}
	return nil
}

type runFlags struct {
	scenarios, set, only, drivers, claudeBin, coreBin, models string
	reps, parallel                                            int
	budget, runBudget, judgeReserve                           float64
	timeout                                                   time.Duration
	judgeModel, out, kubeconfig, namespace, kode, project     string
	state                                                     string
	gkeCluster, gkeLocation, gkeKubeconfig                    string
	keepState                                                 bool
}

func parseRunFlags(args []string) (*runFlags, error) {
	f := &runFlags{}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.StringVar(&f.scenarios, "scenarios", "dev/evals/scenarios", "scenario tree")
	fs.StringVar(&f.set, "set", scenario.SetK8s, "scenario set: k8s or hard (the eval's kind cluster; hard needs --judge-model), "+
		"gcp (a live project; opt-in) or gke (a dedicated GKE cluster; opt-in)")
	fs.StringVar(&f.only, "only", "", "comma-separated scenario ids (default: the whole set)")
	fs.StringVar(&f.drivers, "driver", "claude", "comma-separated agent harnesses: claude, core-agent")
	fs.StringVar(&f.claudeBin, "claude-bin", "", "Claude Code binary, for the claude driver and the judge (default: claude on PATH)")
	fs.StringVar(&f.coreBin, "core-agent-bin", "", "core-agent binary (default: $CORE_AGENT_BIN, else core-agent on PATH)")
	fs.StringVar(&f.models, "models", "claude-sonnet-5-5",
		"comma-separated model ids, run on every --driver; driver:model runs on that driver only (core-agent:gemini-4-hydrogen)")
	fs.IntVar(&f.reps, "reps", 1, "runs per scenario, driver and model")
	fs.IntVar(&f.parallel, "parallel", 3, "concurrent runs (keep at or below the warm pool size)")
	fs.Float64Var(&f.budget, "budget", 10, "total USD cap for agents and judge; 0 = none")
	fs.Float64Var(&f.runBudget, "run-budget", 1.5, "per-run USD cap (the harness's --max-budget-usd)")
	fs.Float64Var(&f.judgeReserve, "judge-reserve", 0.25, "USD reserved per run for the judge")
	fs.DurationVar(&f.timeout, "timeout", 15*time.Minute, "per-run wall clock cap")
	fs.StringVar(&f.judgeModel, "judge-model", "", "LLM judge model (Claude Code); empty = deterministic grading only")
	fs.StringVar(&f.out, "out", "", "output dir (default <state>/runs/<UTC timestamp>)")
	fs.StringVar(&f.state, "state", ".evals", "dev/evals/kind/up.sh's state dir (KODE_EVAL_STATE)")
	fs.StringVar(&f.kubeconfig, "kubeconfig", "", "sandbox cluster kubeconfig (default <state>/kubeconfig)")
	fs.StringVar(&f.namespace, "namespace", "kode-eval", "namespace of the sandbox warm pool")
	fs.StringVar(&f.kode, "kode-gopher", "", "kode-gopher binary under test (default: build ./cmd/kode-gopher into the output dir)")
	fs.StringVar(&f.project, "project", "", "Google Cloud project (required for --set gcp and gke)")
	fs.StringVar(&f.gkeCluster, "gke-cluster", "kode-eval-gke", "--set gke: the dedicated cluster (dev/evals/gke/up.sh's)")
	fs.StringVar(&f.gkeLocation, "gke-location", "us-central1-a", "--set gke: the cluster's location")
	fs.StringVar(&f.gkeKubeconfig, "gke-kubeconfig", "",
		"--set gke: kubeconfig for scenario setup in the cluster (default <state>/gke/kubeconfig); its current context must be the cluster's")
	fs.BoolVar(&f.keepState, "keep-state", false, "don't revert scenarios afterwards")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	switch f.set {
	case scenario.SetK8s, scenario.SetHard, scenario.SetGCP, scenario.SetGKE:
	default:
		// Empty would select every set, giving gke scenarios the sandbox
		// cluster as their target.
		return nil, fmt.Errorf("--set %q: want %s, %s, %s or %s", f.set, scenario.SetK8s, scenario.SetHard, scenario.SetGCP, scenario.SetGKE)
	}
	if scenario.ForwardsADC(f.set) && f.project == "" {
		return nil, fmt.Errorf("--set %s needs --project", f.set)
	}
	if f.set == scenario.SetHard && f.judgeModel == "" {
		// Its facts carry no match patterns: without the judge no run
		// would get a verdict.
		return nil, errors.New("--set hard needs --judge-model")
	}
	if f.kubeconfig == "" {
		f.kubeconfig = filepath.Join(f.state, "kubeconfig")
	}
	if f.gkeKubeconfig == "" {
		f.gkeKubeconfig = filepath.Join(f.state, "gke", "kubeconfig")
	}
	if f.out == "" {
		f.out = filepath.Join(f.state, "runs", time.Now().UTC().Format("20060102T150405Z"))
	}
	return f, nil
}

func absAll(paths ...*string) error {
	for _, p := range paths {
		if *p == "" {
			continue
		}
		a, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = a
	}
	return nil
}

func cmdRun(ctx context.Context, args []string) error {
	f, err := parseRunFlags(args)
	if err != nil {
		return err
	}
	all, err := scenario.LoadAll(f.scenarios)
	if err != nil {
		return err
	}
	sel, err := scenario.Filter(all, f.set, splitList(f.only))
	if err != nil {
		return err
	}
	if err := absAll(&f.out, &f.kubeconfig, &f.kode, &f.gkeKubeconfig); err != nil {
		return err
	}
	// Binaries named with a path are made absolute (runs start in other
	// directories); bare names are looked up on PATH.
	for _, p := range []*string{&f.claudeBin, &f.coreBin} {
		if strings.ContainsRune(*p, filepath.Separator) {
			if err := absAll(p); err != nil {
				return err
			}
		}
	}
	// Before the build and manifest.json, which would overwrite a used
	// dir's provenance; runner.Run checks again.
	if _, err := os.Stat(filepath.Join(f.out, corpus.RunsFile)); err == nil {
		return fmt.Errorf("%s already holds a corpus; use a new --out", f.out)
	}
	if err := os.MkdirAll(filepath.Join(f.out, "home"), 0o750); err != nil {
		return err
	}
	targetKubeconfig, vars, err := setTarget(f)
	if err != nil {
		return err
	}
	built := f.kode == ""
	if built {
		f.kode = filepath.Join(f.out, "bin", "kode-gopher")
		fmt.Fprintf(os.Stderr, "building kode-gopher -> %s\n", f.kode)
		// #nosec G204 -- fixed go build of this repo's binary
		if out, err := exec.CommandContext(ctx, "go", "build", "-o", f.kode, "./cmd/kode-gopher").CombinedOutput(); err != nil {
			return fmt.Errorf("go build ./cmd/kode-gopher (run from the repo root, or pass --kode-gopher): %v: %s", err, out)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	var drivers []driver.Driver
	for _, name := range splitList(f.drivers) {
		bin := f.claudeBin
		if name == "core-agent" {
			bin = f.coreBin
		}
		d, err := driver.New(name, bin)
		if err != nil {
			return err
		}
		drivers = append(drivers, d)
	}
	arms, err := runner.Arms(drivers, splitList(f.models))
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg := runner.Config{
		Scenarios: sel, Arms: arms, Reps: f.reps, Parallel: f.parallel,
		BudgetUSD: f.budget, RunBudgetUSD: f.runBudget, JudgeReserveUSD: f.judgeReserve, Timeout: f.timeout,
		Out: f.out, Log: os.Stderr, KeepState: f.keepState,
		Target: &runner.Shell{Kubeconfig: targetKubeconfig, Scratch: filepath.Join(f.out, "scratch")},
		Server: runner.Server{
			KodeGopher: f.kode, Tap: self, Namespace: f.namespace, Kubeconfig: f.kubeconfig,
			Project: f.project, EmptyHome: filepath.Join(f.out, "home"), Home: home,
		},
		Vars:              vars,
		KodeGopherVersion: kodeVersion(ctx, f.kode),
	}
	if built {
		cfg.KodeGopherVersion += " (built from " + gitDescribe(ctx) + ")"
	}
	if f.judgeModel != "" {
		cfg.Judge = &grade.Judge{Model: f.judgeModel, Binary: f.claudeBin, BudgetUSD: f.judgeReserve}
	}
	if err := writeManifest(ctx, f, cfg); err != nil {
		return err
	}
	sum, runErr := runner.Run(ctx, cfg)
	if sum != nil {
		fmt.Fprintf(os.Stderr, "\n%d runs, $%.2f. Corpus: %s/{%s,%s}; summary: %s/summary.md\n",
			len(sum.Runs), sum.CostUSD, f.out, corpus.RunsFile, corpus.CallsFile, f.out)
	}
	return runErr
}

// setTarget returns the kubeconfig scenario setup runs with and the
// scenarios' built-in variables. For the gke set, setup applies faults in
// a real GKE cluster, so the kubeconfig must lead to the dedicated one:
// its current context is the one gcloud names for that cluster
// (gke_<project>_<location>_<cluster>), and it isn't the sandbox
// cluster's kubeconfig. Setup then uses a pinned copy in the output dir
// holding only that context, so neither a multi-context file nor a
// context switched (or a file rewritten) mid-run can redirect it.
func setTarget(f *runFlags) (string, map[string]string, error) {
	vars := map[string]string{"project": f.project}
	if f.set != scenario.SetGKE {
		return f.kubeconfig, vars, nil
	}
	if a, errA := os.Stat(f.gkeKubeconfig); errA == nil { // #nosec G703 -- the operator's own --gke-kubeconfig
		if b, errB := os.Stat(f.kubeconfig); errB == nil && os.SameFile(a, b) { // #nosec G703 -- the operator's own --kubeconfig
			return "", nil, errors.New("--gke-kubeconfig is the sandbox cluster's kubeconfig")
		}
	}
	cfg, err := clientcmd.LoadFromFile(f.gkeKubeconfig)
	if err != nil {
		return "", nil, fmt.Errorf("--gke-kubeconfig (dev/evals/gke/up.sh writes it): %w", err)
	}
	want := "gke_" + f.project + "_" + f.gkeLocation + "_" + f.gkeCluster
	if cfg.CurrentContext != want {
		return "", nil, fmt.Errorf("%s: current context is %q, want %q; refusing to set scenarios up in another cluster",
			f.gkeKubeconfig, cfg.CurrentContext, want)
	}
	if err := clientcmdapi.MinifyConfig(cfg); err != nil {
		return "", nil, fmt.Errorf("%s: %w", f.gkeKubeconfig, err)
	}
	if err := clientcmdapi.FlattenConfig(cfg); err != nil {
		return "", nil, fmt.Errorf("%s: %w", f.gkeKubeconfig, err)
	}
	pinned := filepath.Join(f.out, "gke-kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, pinned); err != nil {
		return "", nil, err
	}
	vars["cluster"], vars["location"] = f.gkeCluster, f.gkeLocation
	return pinned, vars, nil
}

// gitDescribe names the checkout's commit, with "-dirty" for local edits.
func gitDescribe(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "git", "describe", "--always", "--dirty", "--abbrev=12").Output()
	if err != nil {
		return "unknown commit"
	}
	return strings.TrimSpace(string(out))
}

func kodeVersion(ctx context.Context, bin string) string {
	out, err := exec.CommandContext(ctx, bin, "version").Output() // #nosec G204 -- the binary under test
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func writeManifest(ctx context.Context, f *runFlags, cfg runner.Config) error {
	ids := make([]string, 0, len(cfg.Scenarios))
	for _, s := range cfg.Scenarios {
		ids = append(ids, s.ID)
	}
	type arm struct {
		Driver        string `json:"driver"`
		DriverVersion string `json:"driver_version"`
		Model         string `json:"model"`
	}
	arms := make([]arm, 0, len(cfg.Arms))
	for _, a := range cfg.Arms {
		arms = append(arms, arm{a.Driver.Name(), a.Driver.Version(ctx), a.Model})
	}
	m := map[string]any{
		"schema": corpus.Schema, "started_at": time.Now().UTC(), "set": f.set, "scenarios": ids,
		"arms": arms, "reps": f.reps,
		"parallel": f.parallel, "budget_usd": f.budget, "run_budget_usd": f.runBudget, "judge_model": f.judgeModel,
		"timeout": f.timeout.String(), "kode_gopher": cfg.KodeGopherVersion,
		"git": gitDescribe(ctx), "namespace": f.namespace,
	}
	if f.set == scenario.SetGKE {
		m["gke_cluster"] = f.project + "/" + f.gkeLocation + "/" + f.gkeCluster
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.out, "manifest.json"), b, 0o600) // #nosec G703 -- the operator's --out dir
}
