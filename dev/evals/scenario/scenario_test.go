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

package scenario

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestShippedScenarios loads and renders every scenario in the tree, so
// a broken scenario fails presubmit rather than a live run.
func TestShippedScenarios(t *testing.T) {
	all, err := LoadAll("../scenarios")
	if err != nil {
		t.Fatal(err)
	}
	sets := map[string]int{}
	for _, s := range all {
		sets[s.Set]++
		vars := map[string]string{
			"namespace": s.Namespace, "project": "p", "node": "n1", "region": "r",
			"cluster_count": "1", "clusters": "c1 (l1)", "first_cluster": "c1", "first_location": "l1",
			"high_count": "0", "high": "none", "first_high": "", "top": "", "top_container": "",
			"not_running": "", "max": "M 1/10 (10%)", "start": "s", "end": "e", "total": "0", "top_count": "0",
			"top_cluster": "", "top_namespace": "", "third_tie": "", "cluster": "c", "location": "l",
		}
		if _, err := s.Render(vars); err != nil {
			t.Errorf("%s: %v", s.ID, err)
		}
		if s.Set == SetHard {
			// Every hard scenario spans namespaces kode-eval doesn't
			// create, so it needs all three scripts, and is graded by the
			// judge alone (its facts are too subtle for a pattern).
			if s.Setup.Script == "" || s.Setup.Verify == "" || s.Setup.Revert == "" || s.Namespace == "" || s.Source == "" {
				t.Errorf("%s: a hard scenario needs a namespace, a source and setup, verify and revert scripts", s.ID)
			}
			for _, f := range s.Truth.Facts {
				if len(f.Match) > 0 {
					t.Errorf("%s: fact %s has match patterns; hard facts are judge-graded", s.ID, f.ID)
				}
			}
			if len(s.Truth.Wrong) == 0 {
				t.Errorf("%s: a hard scenario needs wrong conclusions", s.ID)
			}
			// An interrupted run leaves its namespaces behind, and their
			// failing pods would be noise in the next scenario. Each setup
			// labels what it creates and first deletes anything labeled.
			if script, err := os.ReadFile(s.Path(s.Setup.Script)); err == nil {
				for _, want := range []string{
					"kubectl delete namespace -l " + hardFixtureLabel,
					`kubectl label namespace "$ns" ` + hardFixtureLabel,
				} {
					if !strings.Contains(string(script), want) {
						t.Errorf("%s: %s lacks %q", s.ID, s.Setup.Script, want)
					}
				}
			}
		}
		for _, p := range []string{s.Setup.Script, s.Setup.Verify, s.Setup.Revert} {
			if p == "" {
				continue
			}
			fi, err := os.Stat(s.Path(p))
			if err == nil && fi.Mode()&0o111 == 0 {
				t.Errorf("%s: %s is not executable", s.ID, p)
			}
		}
	}
	if sets[SetK8s] < 5 || sets[SetHard] < 6 || sets[SetGCP] < 1 || sets[SetGKE] < 1 {
		t.Errorf("sets = %v", sets)
	}
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const valid = `
id: demo
set: k8s
title: demo
namespace: kev-demo
prompt: "Why is {{.namespace}} broken on {{.node}}?"
truth:
  summary: s
  facts:
    - id: a
      text: "mentions {{.node}}"
      critical: true
      match: ['{{re .node}}\b']
`

func TestRender(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, FileName, valid)
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Render(map[string]string{"namespace": "kev-demo", "node": "node.1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Prompt != "Why is kev-demo broken on node.1?" || r.Truth.Facts[0].Match[0] != `node\.1\b` {
		t.Errorf("rendered = %q / %q", r.Prompt, r.Truth.Facts[0].Match[0])
	}
	if s.Prompt == r.Prompt {
		t.Error("Render modified the original")
	}
	if _, err := s.Render(map[string]string{"namespace": "x"}); err == nil {
		t.Error("want an error for a missing variable")
	}
}

func TestValidateRejects(t *testing.T) {
	for name, body := range map[string]string{
		"unknown field":   valid + "\nbogus: 1\n",
		"bad set":         strings.Replace(valid, "set: k8s", "set: aws", 1),
		"no critical":     strings.Replace(valid, "critical: true", "critical: false", 1),
		"escaping path":   valid + "setup:\n  script: ../../etc/passwd\n",
		"missing script":  valid + "setup:\n  script: nope.sh\n",
		"bad template":    strings.Replace(valid, "{{.node}}?", "{{.node?", 1),
		"apply no ns":     strings.Replace(valid, "namespace: kev-demo", "", 1) + "setup:\n  apply: [m.yaml]\n",
		"gcp with ns":     strings.Replace(valid, "set: k8s", "set: gcp", 1),
		"gke, eval ns":    strings.Replace(valid, "set: k8s", "set: gke", 1),
		"gke, no ns":      strings.Replace(strings.Replace(valid, "set: k8s", "set: gke", 1), "namespace: kev-demo", "", 1),
		"gke, script":     strings.Replace(strings.Replace(valid, "set: k8s", "set: gke", 1), "kev-demo", "kev-gke-demo", 1) + "setup:\n  script: m.yaml\n",
		"gke, revert":     strings.Replace(strings.Replace(valid, "set: k8s", "set: gke", 1), "kev-demo", "kev-gke-demo", 1) + "setup:\n  revert: m.yaml\n",
		"bad id":          strings.Replace(valid, "id: demo", "id: Demo_1", 1),
		"bad verify time": valid + "setup:\n  verify_timeout: soon\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, FileName, body)
			write(t, dir, "m.yaml", "")
			if _, err := Load(dir); err == nil {
				t.Error("want a validation error")
			}
		})
	}
}

func TestLoadAllAndFilter(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a"), FileName, valid)
	write(t, filepath.Join(root, "b"), FileName, strings.Replace(valid, "id: demo", "id: other", 1))
	all, err := LoadAll(root)
	if err != nil || len(all) != 2 || all[0].ID != "demo" {
		t.Fatalf("LoadAll = %v, %v", all, err)
	}
	got, err := Filter(all, SetK8s, []string{"other"})
	if err != nil || len(got) != 1 || got[0].ID != "other" {
		t.Errorf("Filter = %v, %v", got, err)
	}
	if _, err := Filter(all, SetK8s, []string{"typo"}); err == nil {
		t.Error("want an error for an unknown id")
	}
	write(t, filepath.Join(root, "c"), FileName, valid)
	if _, err := LoadAll(root); err == nil {
		t.Error("want an error for a duplicate id")
	}
	// Loaded from a relative path, script paths are still absolute (a
	// bare "verify.sh" would be looked up on PATH).
	t.Chdir(filepath.Join(root, "a"))
	rel, err := LoadAll(".")
	if err != nil || len(rel) != 1 || !filepath.IsAbs(rel[0].Path("verify.sh")) {
		t.Errorf("relative LoadAll = %v, %v", rel, err)
	}
}

func TestParseVars(t *testing.T) {
	v, err := ParseVars([]byte("# comment\nnode=kind-worker\n\n first = a=b \n"))
	if err != nil || v["node"] != "kind-worker" || v["first"] != "a=b" {
		t.Errorf("ParseVars = %v, %v", v, err)
	}
	if _, err := ParseVars([]byte("no equals sign\n")); err == nil {
		t.Error("want an error")
	}
}

// hardFixtureLabel marks every namespace a hard scenario's setup creates.
const hardFixtureLabel = "kode-eval/fixture=hard"

// TestValidateGKE: a gke scenario's namespace, which the runner deletes
// and recreates in a real cluster, must carry the eval's prefix.
func TestValidateGKE(t *testing.T) {
	dir := t.TempDir()
	body := strings.Replace(strings.Replace(valid, "set: k8s", "set: gke", 1), "kev-demo", "kev-gke-demo", 1)
	write(t, dir, FileName, body)
	if _, err := Load(dir); err != nil {
		t.Errorf("gke scenario in %s: %v", GKENamespacePrefix+"demo", err)
	}
}
