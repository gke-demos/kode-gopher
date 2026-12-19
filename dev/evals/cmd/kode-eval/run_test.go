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

	"k8s.io/client-go/tools/clientcmd"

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

// TestSetTargetGKE: the gke set sets scenarios up only through a
// kubeconfig whose current context is the dedicated cluster's, and then
// through a pinned copy holding that context alone.
func TestSetTargetGKE(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := func(name, current string, others ...string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		body := "apiVersion: v1\nkind: Config\ncurrent-context: " + current + "\n" +
			"clusters:\n- name: c\n  cluster: {server: 'https://example.invalid'}\n" +
			"users:\n- name: u\n  user: {}\ncontexts:\n"
		for _, c := range append([]string{current}, others...) {
			body += "- name: " + c + "\n  context: {cluster: c, user: u}\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sandbox := kubeconfig("sandbox", "gke_p_us-central1-a_kode-eval-gke")
	flags := func(gke string) *runFlags {
		return &runFlags{set: "gke", project: "p", gkeCluster: "kode-eval-gke", gkeLocation: "us-central1-a",
			kubeconfig: sandbox, gkeKubeconfig: gke, out: t.TempDir()}
	}
	// A multi-context file passes, but setup gets only the eval's context.
	good := kubeconfig("good", "gke_p_us-central1-a_kode-eval-gke", "gke_p_us-central1_shipmind-prod")
	f := flags(good)
	got, vars, err := setTarget(f)
	if err != nil || got != filepath.Join(f.out, "gke-kubeconfig") || vars["cluster"] != "kode-eval-gke" ||
		vars["location"] != "us-central1-a" || vars["project"] != "p" {
		t.Fatalf("setTarget(good) = %q, %v, %v", got, vars, err)
	}
	pinned, err := clientcmd.LoadFromFile(got)
	if err != nil || len(pinned.Contexts) != 1 || pinned.Contexts["gke_p_us-central1-a_kode-eval-gke"] == nil {
		t.Errorf("pinned kubeconfig = %v, %v; want the eval's context alone", pinned, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(sandbox, link); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]*runFlags{
		"another cluster":          flags(kubeconfig("other", "gke_p_us-central1_shipmind-prod", "gke_p_us-central1-a_kode-eval-gke")),
		"another project":          flags(kubeconfig("proj", "gke_q_us-central1-a_kode-eval-gke")),
		"no kubeconfig":            flags(filepath.Join(dir, "missing")),
		"sandbox kubeconfig":       flags(sandbox),
		"sandbox kubeconfig, link": flags(link),
	} {
		if _, _, err := setTarget(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Other sets use the sandbox kubeconfig and get no cluster variables.
	f = flags(good)
	f.set = "gcp"
	if got, vars, err := setTarget(f); err != nil || got != f.kubeconfig || vars["cluster"] != "" {
		t.Errorf("setTarget(gcp) = %q, %v, %v", got, vars, err)
	}
}

// TestParseRunFlagsSet: an empty --set would select every set, so gke
// scenarios would be set up in the sandbox cluster.
func TestParseRunFlagsSet(t *testing.T) {
	for _, set := range []string{"", "aws"} {
		if _, err := parseRunFlags([]string{"--set=" + set}); err == nil {
			t.Errorf("--set=%q accepted", set)
		}
	}
	if _, err := parseRunFlags([]string{"--set=gke"}); err == nil {
		t.Error("--set=gke without --project accepted")
	}
	if _, err := parseRunFlags([]string{"--set=gke", "--project=p"}); err != nil {
		t.Errorf("--set=gke --project=p: %v", err)
	}
}
