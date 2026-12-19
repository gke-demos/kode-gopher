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
	set := fs.String("set", "", "only this set (k8s or gcp)")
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
	scenarios, set, only, driver, driverBin, models       string
	reps, parallel                                        int
	budget, runBudget, judgeReserve                       float64
	timeout                                               time.Duration
	judgeModel, out, kubeconfig, namespace, kode, project string
	state                                                 string
	keepState                                             bool
}

func parseRunFlags(args []string) (*runFlags, error) {
	f := &runFlags{}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.StringVar(&f.scenarios, "scenarios", "dev/evals/scenarios", "scenario tree")
	fs.StringVar(&f.set, "set", scenario.SetK8s, "scenario set: k8s (the eval's kind cluster) or gcp (a live project; opt-in)")
	fs.StringVar(&f.only, "only", "", "comma-separated scenario ids (default: the whole set)")
	fs.StringVar(&f.driver, "driver", "claude", "agent harness: claude")
	fs.StringVar(&f.driverBin, "driver-bin", "", "harness binary (default: found on PATH)")
	fs.StringVar(&f.models, "models", "sonnet", "comma-separated models, as the harness names them")
	fs.IntVar(&f.reps, "reps", 1, "runs per scenario and model")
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
	fs.StringVar(&f.project, "project", "", "Google Cloud project (required for --set gcp)")
	fs.BoolVar(&f.keepState, "keep-state", false, "don't revert scenarios afterwards")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if f.set == scenario.SetGCP && f.project == "" {
		return nil, errors.New("--set gcp needs --project")
	}
	if f.kubeconfig == "" {
		f.kubeconfig = filepath.Join(f.state, "kubeconfig")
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
	if err := absAll(&f.out, &f.kubeconfig, &f.kode, &f.driverBin); err != nil {
		return err
	}
	// Before the build and manifest.json, which would overwrite a used
	// dir's provenance; runner.Run checks again.
	if _, err := os.Stat(filepath.Join(f.out, corpus.RunsFile)); err == nil {
		return fmt.Errorf("%s already holds a corpus; use a new --out", f.out)
	}
	if err := os.MkdirAll(filepath.Join(f.out, "home"), 0o750); err != nil {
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
	drv, err := driver.New(f.driver, f.driverBin)
	if err != nil {
		return err
	}
	cfg := runner.Config{
		Scenarios: sel, Driver: drv, Models: splitList(f.models), Reps: f.reps, Parallel: f.parallel,
		BudgetUSD: f.budget, RunBudgetUSD: f.runBudget, JudgeReserveUSD: f.judgeReserve, Timeout: f.timeout,
		Out: f.out, Log: os.Stderr, KeepState: f.keepState,
		Target: &runner.Shell{Kubeconfig: f.kubeconfig, Scratch: filepath.Join(f.out, "scratch")},
		Server: runner.Server{
			KodeGopher: f.kode, Tap: self, Namespace: f.namespace, Kubeconfig: f.kubeconfig,
			Project: f.project, EmptyHome: filepath.Join(f.out, "home"),
		},
		Vars:              map[string]string{"project": f.project},
		KodeGopherVersion: kodeVersion(ctx, f.kode),
	}
	if built {
		cfg.KodeGopherVersion += " (built from " + gitDescribe(ctx) + ")"
	}
	if f.judgeModel != "" {
		cfg.Judge = &grade.Judge{Model: f.judgeModel, Binary: f.driverBin, BudgetUSD: f.judgeReserve}
	}
	if err := writeManifest(ctx, f, cfg, drv); err != nil {
		return err
	}
	sum, runErr := runner.Run(ctx, cfg)
	if sum != nil {
		fmt.Fprintf(os.Stderr, "\n%d runs, $%.2f. Corpus: %s/{%s,%s}; summary: %s/summary.md\n",
			len(sum.Runs), sum.CostUSD, f.out, corpus.RunsFile, corpus.CallsFile, f.out)
	}
	return runErr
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

func writeManifest(ctx context.Context, f *runFlags, cfg runner.Config, drv driver.Driver) error {
	ids := make([]string, 0, len(cfg.Scenarios))
	for _, s := range cfg.Scenarios {
		ids = append(ids, s.ID)
	}
	m := map[string]any{
		"schema": corpus.Schema, "started_at": time.Now().UTC(), "set": f.set, "scenarios": ids,
		"driver": drv.Name(), "driver_version": drv.Version(ctx), "models": cfg.Models, "reps": f.reps,
		"parallel": f.parallel, "budget_usd": f.budget, "run_budget_usd": f.runBudget, "judge_model": f.judgeModel,
		"timeout": f.timeout.String(), "kode_gopher": cfg.KodeGopherVersion,
		"git": gitDescribe(ctx), "namespace": f.namespace,
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.out, "manifest.json"), b, 0o600) // #nosec G703 -- the operator's --out dir
}
