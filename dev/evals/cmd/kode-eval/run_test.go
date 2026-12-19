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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// TestRunRefusesUsedOut: a repeated run into a dir that already holds a
// corpus must fail before it builds kode-gopher or writes manifest.json,
// so the existing records keep their own provenance.
func TestRunRefusesUsedOut(t *testing.T) {
	out := t.TempDir()
	files := map[string]string{
		corpus.RunsFile:                     `{"run_id":"old"}` + "\n",
		"manifest.json":                     `{"models":["old"]}`,
		filepath.Join("bin", "kode-gopher"): "old binary",
	}
	for name, body := range files {
		p := filepath.Join(out, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// No --kode-gopher: the default would build into <out>/bin.
	err := cmdRun(context.Background(), []string{"--scenarios", "../../scenarios", "--out", out, "--models", "m"})
	if err == nil || !strings.Contains(err.Error(), "already holds a corpus") {
		t.Fatalf("cmdRun = %v, want a used-dir error", err)
	}
	for name, body := range files {
		got, err := os.ReadFile(filepath.Join(out, name))
		if err != nil || string(got) != body {
			t.Errorf("%s changed: %q, %v", name, got, err)
		}
	}
}

func TestRunHardNeedsJudge(t *testing.T) {
	if _, err := parseRunFlags([]string{"--set", "hard"}); err == nil || !strings.Contains(err.Error(), "--judge-model") {
		t.Errorf("parseRunFlags(--set hard) = %v, want a --judge-model error", err)
	}
	if _, err := parseRunFlags([]string{"--set", "hard", "--judge-model", "j"}); err != nil {
		t.Errorf("with a judge: %v", err)
	}
}
