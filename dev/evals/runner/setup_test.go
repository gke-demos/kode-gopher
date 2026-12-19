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
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/scenario"
)

// shellScenario is a namespace-less scenario (no kubectl) whose scripts
// live in a temp dir.
func shellScenario(t *testing.T, scripts map[string]string) *scenario.Scenario {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &scenario.Scenario{ID: "s", Set: scenario.SetGCP, Dir: dir}
}

// TestShellSetupFailureKeepsVars: a setup script that changed state and
// exported what revert needs before failing must not lose the export.
func TestShellSetupFailureKeepsVars(t *testing.T) {
	s := shellScenario(t, map[string]string{"setup.sh": `echo node=worker-1 >> "$KODE_EVAL_VARS"; exit 1`})
	s.Setup.Script = "setup.sh"
	sh := &Shell{Scratch: t.TempDir()}
	vars, err := sh.Setup(context.Background(), s, nil, io.Discard)
	if err == nil || vars["node"] != "worker-1" {
		t.Errorf("Setup = %v, %v; want the error and node=worker-1", vars, err)
	}
}

// TestShellVerifyDeadline: a check that only passes after verify_timeout
// must not count.
func TestShellVerifyDeadline(t *testing.T) {
	// The poll interval is longer than the check: the attempt must still
	// end at the deadline, not a poll later.
	s := shellScenario(t, map[string]string{"verify.sh": "sleep 1; exit 0"})
	s.Setup.Verify, s.Setup.VerifyTimeout = "verify.sh", scenario.Duration(500*time.Millisecond)
	sh := &Shell{Scratch: t.TempDir(), Poll: 3 * time.Second}
	start := time.Now()
	if _, err := sh.Setup(context.Background(), s, nil, io.Discard); err == nil {
		t.Error("a verify that passed after its deadline was accepted")
	}
	if d := time.Since(start); d > 7*time.Second {
		t.Errorf("verify ran %s past a 500ms deadline", d)
	}
	s = shellScenario(t, map[string]string{"verify.sh": "exit 0"})
	s.Setup.Verify = "verify.sh"
	if _, err := sh.Setup(context.Background(), s, nil, io.Discard); err != nil {
		t.Errorf("passing verify: %v", err)
	}
}
