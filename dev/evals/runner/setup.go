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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

// Target is where scenarios are set up: kubectl against the eval's
// kubeconfig, and scripts with a fixed environment. A fake in tests.
type Target interface {
	// Setup puts the scenario's state in place and returns its template
	// variables (the scripts' KEY=VALUE lines). log receives every
	// command's output.
	Setup(ctx context.Context, s *scenario.Scenario, vars map[string]string, log io.Writer) (map[string]string, error)
	// Revert removes it again; best effort.
	Revert(ctx context.Context, s *scenario.Scenario, vars map[string]string, log io.Writer) error
}

// Shell is the real Target.
type Shell struct {
	// Kubeconfig for kubectl and the scripts (k8s scenarios).
	Kubeconfig string
	// Scratch holds the per-scenario vars files.
	Scratch string
	// Poll is the verify retry interval (default 3s).
	Poll time.Duration
}

func (sh *Shell) env(s *scenario.Scenario, vars map[string]string, varsFile string) []string {
	env := os.Environ()
	env = append(env, "KUBECONFIG="+sh.Kubeconfig, "NS="+s.Namespace, "KODE_EVAL_VARS="+varsFile,
		"SCENARIO_DIR="+s.Dir)
	for k, v := range vars {
		env = append(env, "KODE_EVAL_"+k+"="+v)
	}
	return env
}

func (sh *Shell) run(ctx context.Context, env []string, log io.Writer, name string, args ...string) error {
	fmt.Fprintf(log, "\n$ %s %v\n", name, args)
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- kubectl and the scenario tree's own scripts
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if err != nil {
		fmt.Fprintf(log, "! %v\n", err)
	}
	return err
}

// Setup implements Target.
func (sh *Shell) Setup(ctx context.Context, s *scenario.Scenario, vars map[string]string, log io.Writer) (map[string]string, error) {
	varsFile := filepath.Join(sh.Scratch, s.ID+".vars")
	if err := os.WriteFile(varsFile, nil, 0o600); err != nil {
		return nil, err
	}
	env := sh.env(s, vars, varsFile)
	if s.Namespace != "" {
		// A leftover from an interrupted run would carry stale state.
		_ = sh.run(ctx, env, log, "kubectl", "delete", "namespace", s.Namespace, "--ignore-not-found", "--wait=true", "--timeout=120s")
		if err := sh.run(ctx, env, log, "kubectl", "create", "namespace", s.Namespace); err != nil {
			return nil, err
		}
	}
	for _, m := range s.Setup.Apply {
		if err := sh.run(ctx, env, log, "kubectl", "-n", s.Namespace, "apply", "-f", s.Path(m)); err != nil {
			return nil, err
		}
	}
	var scriptErr error
	if s.Setup.Script != "" {
		scriptErr = sh.run(ctx, env, log, s.Path(s.Setup.Script))
	}
	// Read the exports even when the script failed: revert may need them
	// to undo what it did before failing.
	raw, err := os.ReadFile(varsFile) // #nosec G304 -- written by the scenario's own script, in our scratch dir
	if err != nil {
		return nil, errors.Join(scriptErr, err)
	}
	out, err := scenario.ParseVars(raw)
	if err != nil || scriptErr != nil {
		return out, errors.Join(scriptErr, err)
	}
	if s.Setup.Verify != "" {
		if err := sh.verify(ctx, s, sh.env(s, merge(vars, out), varsFile), log); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (sh *Shell) verify(ctx context.Context, s *scenario.Scenario, env []string, log io.Writer) error {
	timeout := time.Duration(s.Setup.VerifyTimeout)
	if timeout == 0 {
		timeout = 3 * time.Minute
	}
	poll := sh.Poll
	if poll == 0 {
		poll = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		// Each attempt is bounded too: a hung check must not outlive
		// verify_timeout.
		actx, cancel := context.WithDeadline(ctx, deadline)
		err := sh.run(actx, env, log, s.Path(s.Setup.Verify))
		cancel()
		if err == nil && !time.Now().After(deadline) {
			return nil
		}
		wait := min(poll, time.Until(deadline))
		if wait <= 0 {
			return fmt.Errorf("verify did not pass within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Revert implements Target.
func (sh *Shell) Revert(ctx context.Context, s *scenario.Scenario, vars map[string]string, log io.Writer) error {
	env := sh.env(s, vars, filepath.Join(sh.Scratch, s.ID+".vars"))
	var errs []error
	if s.Setup.Revert != "" {
		errs = append(errs, sh.run(ctx, env, log, s.Path(s.Setup.Revert)))
	}
	if s.Namespace != "" {
		errs = append(errs, sh.run(ctx, env, log, "kubectl", "delete", "namespace", s.Namespace, "--ignore-not-found", "--wait", "--timeout=150s"))
	}
	return errors.Join(errs...)
}

func merge(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
