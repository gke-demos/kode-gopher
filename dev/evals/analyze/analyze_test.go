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

package analyze

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// Two runs write the same client setup with different local names; one
// also uses gkeutil and a podReady helper both runs share.
const progA = `package snippet

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func run(ctx context.Context) (any, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	pods, err := cs.CoreV1().Pods("kev-a").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	n := 0
	for _, p := range pods.Items {
		if podReady(p) {
			n++
		}
	}
	return n, nil
}
`

const progB = `package main

import (
	"context"

	"github.com/gke-demos/kode-gopher/sdk/gkeutil"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func podReady(pod v1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == v1.PodReady {
			return cond.Status == v1.ConditionTrue
		}
	}
	return false
}

func run(ctx context.Context) (any, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	list, err := clientset.CoreV1().Pods("other").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return gkeutil.ScrubPodList(list, true), nil
}
`

func call(run string, seq int, outcome, kind, src string) corpus.Call {
	c := corpus.Call{RunID: run, Seq: seq, Tool: corpus.ExecTool, Outcome: outcome, ErrorKind: kind,
		Files: map[string]string{"main.go": src}, CodeSHA256: run + string(rune('a'+seq)), Lines: strings.Count(src, "\n")}
	c.Imports = []string{"k8s.io/client-go/rest"}
	return c
}

func corpusFixture() ([]corpus.Run, []corpus.Call) {
	runs := []corpus.Run{
		{RunID: "r1", Scenario: "s1", Status: corpus.StatusOK, CostUSD: 0.1, Grade: corpus.Grade{Method: "judge", Passed: true}},
		{RunID: "r2", Scenario: "s1", Status: corpus.StatusOK, CostUSD: 0.2, Grade: corpus.Grade{Method: "judge"}},
	}
	calls := []corpus.Call{
		call("r1", 1, corpus.OutcomeBuildError, "build:unused_import", "package x\nfunc run( {"),
		call("r1", 2, corpus.OutcomeOK, "", progA),
		call("r2", 1, corpus.OutcomeOK, "", progB),
		{RunID: "r2", Seq: 2, Tool: "lookup_package_docs", Outcome: corpus.OutcomeOK, Arguments: json.RawMessage(`{"package":"github.com/gke-demos/kode-gopher/sdk/gkeutil"}`)},
	}
	calls[0].Attempt, calls[1].Attempt, calls[1].RetryOf, calls[2].Attempt = 1, 2, 1, 1
	return runs, calls
}

func TestAnalyze(t *testing.T) {
	runs, calls := corpusFixture()
	r := Analyze(runs, calls, Options{})
	if r.Overview.Runs != 2 || r.Overview.Passed != 1 || r.Overview.Programs != 2 || r.Overview.RunsWithCode != 2 {
		t.Errorf("overview = %+v", r.Overview)
	}
	if len(r.Failures) != 1 || r.Failures[0].Key != "build:unused_import" {
		t.Errorf("failures = %+v", r.Failures)
	}
	if !hasKey(r.Constructors, "k8s.io/client-go/rest.InClusterConfig", 2) || !hasKey(r.Constructors, "k8s.io/client-go/kubernetes.NewForConfig", 2) {
		t.Errorf("constructors = %+v", r.Constructors)
	}
	if !hasKey(r.Chains, "CoreV1().Pods().List()", 2) {
		t.Errorf("chains = %+v", r.Chains)
	}
	if len(r.Windows) == 0 || r.Windows[0].Runs != 2 || !strings.Contains(r.Windows[0].Example, "rest.InClusterConfig()") {
		t.Fatalf("windows = %+v", r.Windows)
	}
	// The six-statement setup block wins; its sub-windows aren't repeated.
	if r.Windows[0].Statements != 6 || len(r.Windows) != 1 {
		t.Errorf("windows = %+v", r.Windows)
	}
	if len(r.Helpers) != 1 || r.Helpers[0].Name != "podReady" || r.Helpers[0].Runs != 2 {
		t.Errorf("helpers = %+v", r.Helpers)
	}
	if r.Gkeutil.Programs != 1 || r.Gkeutil.DocLookups != 1 || r.Gkeutil.InClusterRC != 2 || !hasKey(r.Gkeutil.Functions, "ScrubPodList", 1) {
		t.Errorf("gkeutil = %+v", r.Gkeutil)
	}
	if r.Retries.RunsFirstCallOK != 1 || r.Retries.MeanCallsToFirstOK != 1.5 || r.Retries.AttemptHistogram[2] != 1 {
		t.Errorf("retries = %+v", r.Retries)
	}
	md := r.Markdown()
	for _, want := range []string{"## Repeated statement blocks", "`podReady`", "rest.InClusterConfig", "## sdk/gkeutil"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if _, err := r.JSON(); err != nil {
		t.Error(err)
	}
}

func hasKey(cs []Count, key string, runs int) bool {
	for _, c := range cs {
		if c.Key == key {
			return c.Runs == runs
		}
	}
	return false
}

func TestCanonRenamesLocals(t *testing.T) {
	imports := map[string]string{"rest": "k8s.io/client-go/rest"}
	a := canon([][]string{tokens("cfg, err := rest.InClusterConfig()", imports)})
	b := canon([][]string{tokens("config, err := rest.InClusterConfig() // comment", imports)})
	if a != b || !strings.Contains(a, "v1 , err := k8s.io/client-go/rest . InClusterConfig ( )") {
		t.Errorf("canon:\n%q\n%q", a, b)
	}
	lit := canon([][]string{tokens(`x := Opts{Namespace: "a", Limit: 5}`, imports)})
	if !strings.Contains(lit, "Namespace : _") || !strings.Contains(lit, "Limit : _") {
		t.Errorf("struct keys and literals: %q", lit)
	}
}

func TestDefaultName(t *testing.T) {
	for path, want := range map[string]string{
		"k8s.io/client-go/kubernetes":             "kubernetes",
		"cloud.google.com/go/container/apiv1":     "container",
		"gopkg.in/yaml.v3":                        "yaml",
		"k8s.io/api/core/v1":                      "v1",
		"google.golang.org/api/compute/v1":        "compute",
		"google.golang.org/api/container/v1beta1": "container",
		"google.golang.org/api/option":            "option",
		"cloud.google.com/go/monitoring/apiv3/v2": "monitoring",
		"k8s.io/klog/v2":                          "klog",
		"github.com/googleapis/gax-go/v2":         "gax",
		"k8s.io/apimachinery/pkg/apis/meta/v1":    "v1",
		"sigs.k8s.io/gateway-api/apis/v1beta1":    "v1beta1",
	} {
		if got := defaultName(path); got != want {
			t.Errorf("defaultName(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestFailuresReclassifyBuild(t *testing.T) {
	calls := []corpus.Call{
		{RunID: "a", ErrorKind: "build:other", ErrorExcerpt: `./main.go:7:2: "k8s.io/api/apps/v1" imported as appsv1 and not used`},
		{RunID: "b", ErrorKind: "run:exit", ErrorExcerpt: "exit status 1"},
	}
	got := failures(calls, 10)
	keys := map[string]bool{}
	for _, c := range got {
		keys[c.Key] = true
	}
	if !keys["build:unused_import"] || !keys["run:exit"] || keys["build:other"] {
		t.Fatalf("failures = %+v", got)
	}
}

// TestQualify: two evals' corpora share run ids; analyzed together they
// are separate runs.
func TestQualify(t *testing.T) {
	r1, c1 := corpusFixture()
	r2, c2 := corpusFixture()
	Qualify("1-a", r1, c1)
	Qualify("2-b", r2, c2)
	r := Analyze(append(r1, r2...), append(c1, c2...), Options{})
	if r.Overview.Runs != 4 || r.Overview.Programs != 4 || r.Overview.RunsWithCode != 4 {
		t.Errorf("overview = %+v", r.Overview)
	}
}

func TestIsConstructor(t *testing.T) {
	for key, want := range map[string]bool{
		"k8s.io/client-go/kubernetes.NewForConfig":                    true,
		"k8s.io/client-go/rest.InClusterConfig":                       true,
		"cloud.google.com/go/container/apiv1.NewClusterManagerClient": true,
		"context.WithTimeout":                                         false,
		"errors.New":                                                  false,
		"text/tabwriter.NewWriter":                                    false,
		"encoding/json.NewEncoder":                                    false,
		"k8s.io/client-go/kubernetes.Interface":                       false,
	} {
		if got := isConstructor(key); got != want {
			t.Errorf("isConstructor(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestChains(t *testing.T) {
	const src = `package main

func run() {
	cs.CoreV1().Pods("a").List(ctx, o)
	client().AppsV1().Deployments("b").Get(ctx, "d", o)
	kubernetes.NewForConfigOrDie(cfg).CoreV1().Nodes().List(ctx, o)
	kubernetes.NewForConfig(cfg)
	x.Single()
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := chains(f, map[string]string{"kubernetes": "k8s.io/client-go/kubernetes"})
	want := []string{"CoreV1().Pods().List()", "AppsV1().Deployments().Get()", "kubernetes.NewForConfigOrDie().CoreV1().Nodes().List()"}
	if !slices.Equal(got, want) {
		t.Errorf("chains = %q, want %q", got, want)
	}
}

// TestFailuresPrograms: Sites counts calls, Programs distinct programs; a
// program resent unchanged is one program.
func TestFailuresPrograms(t *testing.T) {
	calls := []corpus.Call{
		{RunID: "a", Seq: 1, ErrorKind: "run:exit", CodeSHA256: "s1"},
		{RunID: "a", Seq: 2, ErrorKind: "run:exit", CodeSHA256: "s1"},
		{RunID: "a", Seq: 3, ErrorKind: "run:exit", CodeSHA256: "s2"},
		{RunID: "b", Seq: 1, ErrorKind: "run:exit", CodeSHA256: "s1"},
	}
	got := failures(calls, 10)
	if len(got) != 1 || got[0].Sites != 4 || got[0].Programs != 3 || got[0].Runs != 2 {
		t.Errorf("failures = %+v", got)
	}
}

// TestWithholdSecrets: an example holding credential-shaped text never
// reaches the report.
func TestWithholdSecrets(t *testing.T) {
	r := &Report{
		Failures: []Count{{Key: "run:exit", Example: `{"refresh_token": "1//0abcdefghijkl"}`}, {Key: "run:panic", Example: "nil map"}},
		Windows:  []Repeat{{Example: "tok := \"ya29." + strings.Repeat("a", 30) + "\""}},
	}
	if n := r.withholdSecrets(); n != 2 {
		t.Errorf("withheld %d, want 2", n)
	}
	if r.Failures[0].Example != withheldExample || r.Failures[1].Example != "nil map" || r.Windows[0].Example != withheldExample {
		t.Errorf("report = %+v / %+v", r.Failures, r.Windows)
	}
}

func TestArms(t *testing.T) {
	runs := []corpus.Run{
		{RunID: "a", Driver: "claude", Model: "m", Status: corpus.StatusOK, CostUSD: 0.1, Turns: 4, DurationS: 30,
			Usage: corpus.Usage{OutputTokens: 100}, Exec: corpus.ExecStats{Calls: 2, OK: 1, BuildErrors: 1}, Grade: corpus.Grade{Passed: true}},
		{RunID: "b", Driver: "core-agent", Model: "m", Status: corpus.StatusOK, CostUSD: 0.3, Turns: 6, DurationS: 50,
			Usage: corpus.Usage{OutputTokens: 100, ReasoningTokens: 50}, Exec: corpus.ExecStats{Calls: 3, OK: 3}},
		{RunID: "c", Driver: "core-agent", Model: "m", Status: corpus.StatusSetupFailed},
		{RunID: "d", Driver: "claude", Model: "m", Status: corpus.StatusTimeout, CostUSD: 1.5, CostUnknown: true},
	}
	got := arms(runs, false)
	if len(got) != 2 || got[0].Driver != "claude" || got[0].Passed != 1 || got[0].BuildErrors != 1 {
		t.Fatalf("arms = %+v", got)
	}
	// The killed run's cost is unknown: counted apart, not as $1.50.
	if got[0].CostUSD != 0.1 || got[0].CostUnknown != 1 {
		t.Errorf("claude cost = %v, unknown %d", got[0].CostUSD, got[0].CostUnknown)
	}
	if md := (&Report{Arms: got}).Markdown(); !strings.Contains(md, "≥ $0.100 (1 unknown)") {
		t.Errorf("markdown hides the unknown cost:\n%s", md)
	}
	if c := got[1]; c.Runs != 1 || c.NotRun != 1 || c.MeanOutputTokens != 150 || c.MeanExec != 3 || c.MedianDurationS != 50 {
		t.Errorf("core-agent row = %+v", c)
	}
}

// TestArmsByCorpus: two qualified corpora with the same driver and model
// stay apart with ByCorpus, and the table gets a corpus column.
func TestArmsByCorpus(t *testing.T) {
	runs := []corpus.Run{
		{RunID: "1-b1/a", Driver: "claude", Model: "m", Status: corpus.StatusOK, Grade: corpus.Grade{Passed: true}},
		{RunID: "2-b2/a", Driver: "claude", Model: "m", Status: corpus.StatusOK},
	}
	if got := arms(runs, false); len(got) != 1 || got[0].Runs != 2 || got[0].Corpus != "" {
		t.Errorf("merged = %+v", got)
	}
	got := arms(runs, true)
	if len(got) != 2 || got[0].Corpus != "1-b1" || got[0].Passed != 1 || got[1].Corpus != "2-b2" || got[1].Passed != 0 {
		t.Fatalf("by corpus = %+v", got)
	}
	md := (&Report{Arms: got}).Markdown()
	if !strings.Contains(md, "| corpus | driver |") || !strings.Contains(md, "| 1-b1 | claude | m |") {
		t.Errorf("markdown lacks the corpus column:\n%s", md)
	}
}
